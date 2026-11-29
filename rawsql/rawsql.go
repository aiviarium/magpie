// Package rawsql is raw SQL for plugins: a plugin whose manifest asks for
// "database": {"sql": true} gets a Postgres role, a schema of its own
// (x_<plugin>) and read views over its collections (v_<plugin>), and runs
// its statements and transactions through rookery.data's Sql service.
//
// Statements run on connections that log in as the plugin's role with its
// sealed password, never under SET ROLE: whoever can SET ROLE can RESET
// it. The role is a member of nothing, holds CONNECT on the database,
// USAGE on its view schema and SELECT on its views, owns its raw schema,
// and cannot take the platform's advisory locks. Pooled connections are
// reset with DISCARD ALL when they come back.
package rawsql

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/sparrow/go/status"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/seal"
)

// Limits are raw SQL's time and size limits. The defaults are the
// specification's; tests shorten them.
type Limits struct {
	// Statement is how long one statement may run (the role's
	// statement_timeout; the platform's own clock allows a second more).
	Statement time.Duration
	// TxTotal is how long a transaction lives.
	TxTotal time.Duration
	// TxIdle is how long a transaction may wait between steps.
	TxIdle time.Duration
	// Migration is how long a plugin's SQL migration may run.
	Migration time.Duration
}

func (l *Limits) fill() {
	if l.Statement <= 0 {
		l.Statement = 30 * time.Second
	}
	if l.TxTotal <= 0 {
		l.TxTotal = 30 * time.Second
	}
	if l.TxIdle <= 0 {
		l.TxIdle = 10 * time.Second
	}
	if l.Migration <= 0 {
		l.Migration = 5 * time.Minute
	}
}

// Constants of the role and of the API.
const (
	// MaxRows is how many rows Query answers at most.
	MaxRows = 10_000
	// MaxTx is how many transactions a plugin has open at once.
	MaxTx = 4
	// ConnectionLimit is how many connections a role may hold at once.
	ConnectionLimit = 10
	poolSize        = 5
	// MaxPublishes is how many messages one transaction may publish.
	MaxPublishes = 1000
)

// Options configure New.
type Options struct {
	// Pool is the platform's own pool (store.Store.Pool()).
	Pool *pgxpool.Pool
	// Platform gives leases and topics to transactions.
	Platform api.Facilities
	// Key seals the roles' passwords.
	Key *seal.Key
	// RoleTag puts this deployment's roles in a namespace of their own:
	// 2 to 12 lower case letters and digits. Tests set one per database.
	RoleTag string
	// ServiceURL, if set, is the host and port direct connections are
	// given instead of the platform's own (postgres://host:port).
	ServiceURL string
	Limits     Limits
	Log        *slog.Logger
}

// SQL is raw SQL of every plugin.
type SQL struct {
	o   Options
	log *slog.Logger

	mu    sync.Mutex
	pools map[string]*pgxpool.Pool
	open  map[string]int // open transactions per plugin
}

// New makes the raw SQL part. It connects nothing until a plugin runs a
// statement.
func New(o Options) (*SQL, error) {
	if o.Pool == nil || o.Key == nil {
		return nil, errors.New("rawsql: a pool and a sealing key are required")
	}
	if o.RoleTag != "" {
		if err := CheckTag(o.RoleTag); err != nil {
			return nil, err
		}
	}
	o.Limits.fill()
	log := o.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &SQL{o: o, log: log, pools: map[string]*pgxpool.Pool{}, open: map[string]int{}}, nil
}

// Names returns a plugin's names on this deployment.
func (s *SQL) Names(plugin string) (Names, error) { return NamesOf(plugin, s.o.RoleTag) }

// Close closes the plugins' pools.
func (s *SQL) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, p := range s.pools {
		p.Close()
		delete(s.pools, k)
	}
}

// forget closes a plugin's pool: its credential changed or it lost raw SQL.
func (s *SQL) forget(plugin string) {
	s.mu.Lock()
	p := s.pools[plugin]
	delete(s.pools, plugin)
	s.mu.Unlock()
	if p != nil {
		p.Close()
	}
}

// ---- the manifest

// Database is the manifest's "database" section.
type Database struct {
	SQL    bool `json:"sql"`
	Direct bool `json:"direct"`
}

// DatabaseOf reads the "database" section of a plugin.json.
func DatabaseOf(manifest []byte) (Database, error) {
	var m struct {
		Database Database `json:"database"`
	}
	if len(manifest) == 0 {
		return Database{}, nil
	}
	if err := json.Unmarshal(manifest, &m); err != nil {
		return Database{}, fmt.Errorf("%w: the manifest is not JSON: %v", api.ErrInvalid, err)
	}
	return m.Database, nil
}

// Provision brings a plugin's raw SQL to what its manifest asks for: its
// role, schemas, views and grants when it has database.sql, none of them
// when it has not. Safe to repeat: every install and load calls it. The
// plugin's SQL migrations are applied with Migrate, after it.
func (s *SQL) Provision(ctx context.Context, plugin string, manifest []byte) error {
	d, err := DatabaseOf(manifest)
	if err != nil {
		return err
	}
	if !d.SQL {
		_, err := s.Disable(ctx, plugin)
		return err
	}
	return s.Enable(ctx, plugin, d.Direct)
}

// Deprovision takes a plugin's raw SQL away. Its raw schema and the role
// that owns it stay, without login, so its data is kept.
func (s *SQL) Deprovision(ctx context.Context, plugin string) error {
	_, err := s.Disable(ctx, plugin)
	return err
}

// Enabled reports whether a plugin has raw SQL.
func (s *SQL) Enabled(ctx context.Context, plugin string) (bool, error) {
	var ok bool
	err := dbtx.On(ctx, s.o.Pool).QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM rookery.plugin_sql WHERE plugin = $1)", plugin).Scan(&ok)
	return ok, err
}

// Plugins lists the plugins that have raw SQL.
func (s *SQL) Plugins(ctx context.Context) ([]string, error) {
	rows, err := dbtx.On(ctx, s.o.Pool).Query(ctx, "SELECT plugin FROM rookery.plugin_sql ORDER BY plugin")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// ---- locks

func lockPlugin(ctx context.Context, tx pgx.Tx, plugin string) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('rookery.plugin:' || $1))", plugin)
	return err
}

// lockCatalog keeps role changes in this database one at a time:
// privileges on the database and on public are one catalog row each.
func lockCatalog(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('rookery.sql.catalog'))")
	return err
}

// advisory selects the advisory lock functions from pg_proc p.
const advisory = "p.pronamespace = 'pg_catalog'::regnamespace AND p.proname LIKE '%advisory%'"

// sealSQL revokes EXECUTE on every advisory lock function from PUBLIC and
// grants it to the current user, so no plugin role can take the
// platform's locks.
const sealSQL = `DO $seal$
DECLARE f record;
BEGIN
  FOR f IN SELECT format('%I.%I(%s)', n.nspname, p.proname, pg_get_function_identity_arguments(p.oid)) AS sig
           FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
           WHERE n.nspname = 'pg_catalog' AND p.proname LIKE '%advisory%'
  LOOP
    EXECUTE format('REVOKE EXECUTE ON FUNCTION %s FROM PUBLIC', f.sig);
    EXECUTE format('GRANT EXECUTE ON FUNCTION %s TO %I', f.sig, current_user);
  END LOOP;
END
$seal$`

// OpenAdvisoryFunctions lists the advisory lock functions PUBLIC or a
// plugin's role can execute; empty once the database is sealed.
func (s *SQL) OpenAdvisoryFunctions(ctx context.Context) ([]string, error) {
	rows, err := dbtx.On(ctx, s.o.Pool).Query(ctx, "SELECT p.proname::text || '(' || pg_get_function_identity_arguments(p.oid) || ')' FROM pg_proc p "+
		"WHERE "+advisory+" AND (has_function_privilege('public', p.oid, 'EXECUTE') "+
		"OR EXISTS (SELECT 1 FROM rookery.plugin_sql s JOIN pg_roles r ON r.rolname = s.role_name "+
		"WHERE has_function_privilege(r.oid, p.oid, 'EXECUTE'))) ORDER BY 1")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// SealAdvisoryLocks makes sure no plugin role can take the platform's
// advisory locks: it checks, revokes them from PUBLIC itself when it may
// (a superuser), and fails with unavailable when they stay open, naming
// what an operator runs.
func (s *SQL) SealAdvisoryLocks(ctx context.Context) error {
	open, err := s.OpenAdvisoryFunctions(ctx)
	if err != nil || len(open) == 0 {
		return err
	}
	tx, err := dbtx.On(ctx, s.o.Pool).Begin(ctx)
	if err != nil {
		return err
	}
	if err := lockCatalog(ctx, tx); err == nil {
		if _, err := tx.Exec(ctx, sealSQL); err == nil {
			_ = tx.Commit(ctx)
		} else {
			s.log.Debug("revoking the advisory lock functions from PUBLIC failed", "err", err)
		}
	}
	_ = tx.Rollback(ctx)
	if open, err = s.OpenAdvisoryFunctions(ctx); err != nil || len(open) == 0 {
		return err
	}
	var db string
	_ = dbtx.On(ctx, s.o.Pool).QueryRow(ctx, "SELECT current_database()").Scan(&db)
	return api.Fail(uint64(status.Unavailable), "rookery.sql.unsealed", fmt.Sprintf("raw SQL is unavailable until a database superuser seals the advisory locks of database %s: "+
		"%d advisory lock function(s) such as %s can be executed by PUBLIC. Connected to it as a superuser, revoke EXECUTE on the pg_catalog "+
		"pg_advisory_* and pg_try_advisory_* functions from PUBLIC and grant it to Rookery's database user", QuoteIdent(db), len(open), open[0]))
}

// ---- enabling, disabling, rotating

// marker is the comment on a role that says which deployment's plugin it
// belongs to.
func marker(database, plugin string) string { return "rookery-sql:" + database + ":" + plugin }

func sealContext(plugin string) string { return "plugin_sql:" + plugin }

// Enable brings the plugin's role, schemas, views and grants to what raw
// SQL needs, and records them. A new credential is made on first use and
// whenever direct changes, so what services held stops working.
func (s *SQL) Enable(ctx context.Context, plugin string, direct bool) error {
	n, err := s.Names(plugin)
	if err != nil {
		return err
	}
	if err := s.SealAdvisoryLocks(ctx); err != nil {
		_, _ = s.Disable(ctx, plugin)
		return err
	}
	tx, err := dbtx.On(ctx, s.o.Pool).Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockPlugin(ctx, tx, plugin); err != nil {
		return err
	}
	if err := lockCatalog(ctx, tx); err != nil {
		return err
	}
	var database string
	if err := tx.QueryRow(ctx, "SELECT current_database()").Scan(&database); err != nil {
		return err
	}
	var hadDirect *bool
	var version int
	err = tx.QueryRow(ctx, "SELECT direct, password_version FROM rookery.plugin_sql WHERE plugin = $1", plugin).Scan(&hadDirect, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		hadDirect, err = nil, nil
	}
	if err != nil {
		return err
	}
	rotate := hadDirect == nil || *hadDirect != direct
	password := ""
	if rotate {
		password = newPassword()
		version++
	}
	role := QuoteIdent(n.Role)
	var comment *string
	err = tx.QueryRow(ctx, "SELECT shobj_description(oid, 'pg_authid') FROM pg_roles WHERE rolname = $1", n.Role).Scan(&comment)
	exists := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	owned := marker(database, plugin)
	switch {
	case !exists:
		pw := password
		if pw == "" {
			// The row says a credential exists but the role is gone:
			// make a new one.
			pw, rotate, version = newPassword(), true, version+1
			password = pw
		}
		v, err := quoteLiteral(scramVerifier(pw, nil))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf("CREATE ROLE %s LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS CONNECTION LIMIT %d PASSWORD %s",
			role, ConnectionLimit, v)); err != nil {
			return err
		}
		c, _ := quoteLiteral(owned)
		if _, err := tx.Exec(ctx, fmt.Sprintf("COMMENT ON ROLE %s IS %s", role, c)); err != nil {
			return err
		}
	case comment != nil && *comment == owned:
		attrs := fmt.Sprintf("LOGIN NOCREATEROLE NOINHERIT CONNECTION LIMIT %d", ConnectionLimit)
		var su, cdb, repl, bypass bool
		if err := tx.QueryRow(ctx, "SELECT rolsuper, rolcreatedb, rolreplication, rolbypassrls FROM pg_roles WHERE rolname = $1", n.Role).
			Scan(&su, &cdb, &repl, &bypass); err != nil {
			return err
		}
		for _, p := range []struct {
			has bool
			no  string
		}{{su, "NOSUPERUSER"}, {cdb, "NOCREATEDB"}, {repl, "NOREPLICATION"}, {bypass, "NOBYPASSRLS"}} {
			if p.has {
				attrs += " " + p.no
			}
		}
		if password != "" {
			v, err := quoteLiteral(scramVerifier(password, nil))
			if err != nil {
				return err
			}
			attrs += " PASSWORD " + v
		}
		if _, err := tx.Exec(ctx, "ALTER ROLE "+role+" "+attrs); err != nil {
			return err
		}
	default:
		return fmt.Errorf("%w: the Postgres role %s exists and belongs to another deployment or to something else; "+
			"give this deployment a role tag so its roles have names of their own", api.ErrConflict, n.Role)
	}
	// The platform's user is a member of the role, so it can hand it its
	// schema and end its sessions.
	var vnum int
	if err := tx.QueryRow(ctx, "SELECT current_setting('server_version_num')::int").Scan(&vnum); err != nil {
		return err
	}
	member := "GRANT " + role + " TO CURRENT_USER"
	if vnum >= 160000 {
		member += " WITH INHERIT TRUE, SET TRUE"
	}
	if _, err := tx.Exec(ctx, member); err != nil {
		return err
	}
	db := QuoteIdent(database)
	for _, q := range []string{
		"ALTER ROLE " + role + " RESET ALL",
		"ALTER ROLE " + role + " IN DATABASE " + db + " RESET ALL",
		fmt.Sprintf("ALTER ROLE %s IN DATABASE %s SET search_path = %s, %s", role, db, QuoteIdent(n.RawSchema), QuoteIdent(n.ViewSchema)),
		fmt.Sprintf("ALTER ROLE %s IN DATABASE %s SET statement_timeout = '%dms'", role, db, s.o.Limits.Statement.Milliseconds()),
		fmt.Sprintf("ALTER ROLE %s IN DATABASE %s SET idle_in_transaction_session_timeout = '%dms'", role, db, (s.o.Limits.TxIdle + 5*time.Second).Milliseconds()),
		fmt.Sprintf("ALTER ROLE %s IN DATABASE %s SET lock_timeout = '10s'", role, db),
		fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s AUTHORIZATION %s", QuoteIdent(n.RawSchema), role),
		fmt.Sprintf("ALTER SCHEMA %s OWNER TO %s", QuoteIdent(n.RawSchema), role),
		fmt.Sprintf("REVOKE ALL ON SCHEMA %s FROM PUBLIC", QuoteIdent(n.RawSchema)),
		fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s", QuoteIdent(n.ViewSchema)),
		fmt.Sprintf("REVOKE ALL ON SCHEMA %s FROM PUBLIC", QuoteIdent(n.ViewSchema)),
		// Nothing may create objects in public through PUBLIC.
		"REVOKE CREATE ON SCHEMA public FROM PUBLIC",
	} {
		if _, err := tx.Exec(ctx, q); err != nil {
			return fmt.Errorf("rawsql: %s: %w", strings.SplitN(q, " IN ", 2)[0], err)
		}
	}
	if password != "" {
		_, err = tx.Exec(ctx, `INSERT INTO rookery.plugin_sql (plugin, role_name, direct, password_sealed, password_version)
			VALUES ($1, $2, $3, $4, $5) ON CONFLICT (plugin) DO UPDATE SET role_name = $2, direct = $3,
			password_sealed = $4, password_version = $5, updated_at = now()`,
			plugin, n.Role, direct, s.o.Key.Seal([]byte(password), sealContext(plugin)), version)
	} else {
		_, err = tx.Exec(ctx, "UPDATE rookery.plugin_sql SET role_name = $2, updated_at = now() WHERE plugin = $1", plugin, n.Role)
	}
	if err != nil {
		return err
	}
	views, err := syncViews(ctx, tx, n)
	if err != nil {
		return err
	}
	if err := syncGrants(ctx, tx, n, database, views); err != nil {
		return err
	}
	// The role is a member of nothing.
	rows, err := tx.Query(ctx, "SELECT pg_get_userbyid(m.roleid)::text FROM pg_auth_members m WHERE m.member = (SELECT oid FROM pg_roles WHERE rolname = $1)", n.Role)
	if err != nil {
		return err
	}
	groups, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, g := range groups {
		if _, err := tx.Exec(ctx, "REVOKE "+QuoteIdent(g)+" FROM "+role); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if rotate {
		s.forget(plugin)
		s.terminate(ctx, n.Role)
	}
	return nil
}

// Disable takes everything the plugin's role could reach away: no login,
// no password, no views, no grants, no sessions. The role and its raw
// schema stay, so its data is kept. It reports whether the plugin had raw
// SQL.
func (s *SQL) Disable(ctx context.Context, plugin string) (bool, error) {
	n, err := s.Names(plugin)
	if err != nil {
		return false, err
	}
	if ok, err := s.Enabled(ctx, plugin); err != nil || !ok {
		return false, err
	}
	ours, err := s.ownsRole(ctx, plugin, n.Role)
	if err != nil {
		return false, err
	}
	role := QuoteIdent(n.Role)
	if ours {
		if _, err := dbtx.On(ctx, s.o.Pool).Exec(ctx, "ALTER ROLE "+role+" NOLOGIN"); err != nil {
			return false, err
		}
	}
	s.forget(plugin)
	if ours {
		s.terminate(ctx, n.Role)
	}
	tx, err := dbtx.On(ctx, s.o.Pool).Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockPlugin(ctx, tx, plugin); err != nil {
		return false, err
	}
	if err := lockCatalog(ctx, tx); err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, "DELETE FROM rookery.plugin_sql WHERE plugin = $1", plugin)
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, "DROP SCHEMA IF EXISTS "+QuoteIdent(n.ViewSchema)+" CASCADE"); err != nil {
		return false, err
	}
	if ours {
		if _, err := tx.Exec(ctx, "ALTER ROLE "+role+" NOLOGIN PASSWORD NULL CONNECTION LIMIT 0"); err != nil {
			return false, err
		}
		cur, err := currentGrants(ctx, tx, n.Role)
		if err != nil {
			return false, err
		}
		for _, g := range cur {
			if _, err := tx.Exec(ctx, g.revokeSQL(n.Role)); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	if ours {
		s.terminate(ctx, n.Role)
	}
	return tag.RowsAffected() > 0, nil
}

func (s *SQL) ownsRole(ctx context.Context, plugin, role string) (bool, error) {
	var comment *string
	var db string
	err := dbtx.On(ctx, s.o.Pool).QueryRow(ctx, "SELECT shobj_description(oid, 'pg_authid'), current_database() FROM pg_roles WHERE rolname = $1", role).Scan(&comment, &db)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return comment != nil && *comment == marker(db, plugin), nil
}

// terminate ends the role's sessions in this database.
func (s *SQL) terminate(ctx context.Context, role string) {
	_, _ = dbtx.On(ctx, s.o.Pool).Exec(ctx, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1 AND datname = current_database() AND pid <> pg_backend_pid()", role)
}

// Rotate replaces a plugin's credential. What held the old one (a
// service's connections) stops working.
func (s *SQL) Rotate(ctx context.Context, plugin string) error {
	n, err := s.Names(plugin)
	if err != nil {
		return err
	}
	tx, err := dbtx.On(ctx, s.o.Pool).Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockPlugin(ctx, tx, plugin); err != nil {
		return err
	}
	if err := lockCatalog(ctx, tx); err != nil {
		return err
	}
	var version int
	err = tx.QueryRow(ctx, "SELECT password_version FROM rookery.plugin_sql WHERE plugin = $1 FOR UPDATE", plugin).Scan(&version)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: plugin %s has no raw SQL", api.ErrNotFound, plugin)
	}
	if err != nil {
		return err
	}
	pw := newPassword()
	v, err := quoteLiteral(scramVerifier(pw, nil))
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "ALTER ROLE "+QuoteIdent(n.Role)+" PASSWORD "+v); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE rookery.plugin_sql SET password_sealed = $2, password_version = $3, updated_at = now() WHERE plugin = $1",
		plugin, s.o.Key.Seal([]byte(pw), sealContext(plugin)), version+1); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	s.forget(plugin)
	s.terminate(ctx, n.Role)
	return nil
}

// credential is the role's password and whether services may use it.
func (s *SQL) credential(ctx context.Context, plugin string) (password string, direct bool, err error) {
	var sealed []byte
	err = dbtx.On(ctx, s.o.Pool).QueryRow(ctx, "SELECT password_sealed, direct FROM rookery.plugin_sql WHERE plugin = $1", plugin).Scan(&sealed, &direct)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, fmt.Errorf("%w: plugin %s has no raw SQL (database.sql in its manifest)", api.ErrNotFound, plugin)
	}
	if err != nil {
		return "", false, err
	}
	plain, err := s.o.Key.Open(sealed, sealContext(plugin))
	if err != nil {
		return "", false, fmt.Errorf("rawsql: the credential of %s: %w", plugin, err)
	}
	return string(plain), direct, nil
}

// Credential is the connection string a plugin's services get for direct
// connections, and its role. ErrPrecondition when the plugin has no
// direct connections.
func (s *SQL) Credential(ctx context.Context, plugin string) (url, role string, err error) {
	pw, direct, err := s.credential(ctx, plugin)
	if err != nil {
		return "", "", err
	}
	if !direct {
		return "", "", api.Fail(uint64(status.FailedPrecondition), "rookery.sql.not_direct", fmt.Sprintf("plugin %s has no direct connections (database.direct in its manifest)", plugin))
	}
	n, err := s.Names(plugin)
	if err != nil {
		return "", "", err
	}
	cc := s.o.Pool.Config().ConnConfig
	host, port := cc.Host, cc.Port
	if s.o.ServiceURL != "" {
		if c, err := pgx.ParseConfig(s.o.ServiceURL); err == nil {
			host, port = c.Host, c.Port
		}
	}
	u := fmt.Sprintf("postgres://%s:%s@%s/%s", n.Role, pw, joinHostPort(host, port), cc.Database)
	return u, n.Role, nil
}

func joinHostPort(h string, p uint16) string {
	if strings.Contains(h, ":") {
		h = "[" + h + "]"
	}
	return fmt.Sprintf("%s:%d", h, p)
}

// ---- views and grants

type viewDef struct {
	name, create string
}

// SyncViews makes a plugin's read views match its collection tables as
// they are now. Data calls it after it changed a plugin's tables; a
// plugin without raw SQL has no views and nothing happens.
func (s *SQL) SyncViews(ctx context.Context, plugin string) error {
	ok, err := s.Enabled(ctx, plugin)
	if err != nil || !ok {
		return err
	}
	n, err := s.Names(plugin)
	if err != nil {
		return err
	}
	tx, err := dbtx.On(ctx, s.o.Pool).Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockPlugin(ctx, tx, plugin); err != nil {
		return err
	}
	if err := lockCatalog(ctx, tx); err != nil {
		return err
	}
	var database string
	if err := tx.QueryRow(ctx, "SELECT current_database()").Scan(&database); err != nil {
		return err
	}
	views, err := syncViews(ctx, tx, n)
	if err != nil {
		return err
	}
	if err := syncGrants(ctx, tx, n, database, views); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// DropViews drops a plugin's views, in the caller's transaction, before a
// change to its tables that the views would block (dropping or retyping
// a column). SyncViews makes them again.
func DropViews(ctx context.Context, tx pgx.Tx, n Names) error {
	_, err := tx.Exec(ctx, "DO $d$ DECLARE v record; BEGIN FOR v IN SELECT c.relname FROM pg_class c JOIN pg_namespace ns ON ns.oid = c.relnamespace "+
		"WHERE ns.nspname = "+mustLiteral(n.ViewSchema)+" AND c.relkind = 'v' LOOP EXECUTE format('DROP VIEW IF EXISTS %I.%I', "+
		mustLiteral(n.ViewSchema)+", v.relname); END LOOP; END $d$")
	return err
}

func mustLiteral(s string) string {
	l, err := quoteLiteral(s)
	if err != nil {
		panic(err)
	}
	return l
}

// viewsOf derives the views from the collection tables in p_<plugin>, as
// the catalog has them: each table with a deleted_at column gets a live
// view (<name>, without trashed rows) and <name>__all (with them and
// deleted_at); a table without one (a log) gets <name> of every row.
// Columns whose name starts with _ (such as _search) are left out.
func viewsOf(ctx context.Context, tx pgx.Tx, n Names) ([]viewDef, error) {
	rows, err := tx.Query(ctx, `SELECT c.relname::text, a.attname::text FROM pg_class c
		JOIN pg_namespace ns ON ns.oid = c.relnamespace
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		WHERE ns.nspname = $1 AND c.relkind IN ('r', 'p') ORDER BY c.relname, a.attnum`, n.DataSchema)
	if err != nil {
		return nil, err
	}
	type table struct {
		cols    []string
		trashed bool
	}
	tables := map[string]*table{}
	var order []string
	for rows.Next() {
		var t, c string
		if err := rows.Scan(&t, &c); err != nil {
			rows.Close()
			return nil, err
		}
		tb := tables[t]
		if tb == nil {
			tb = &table{}
			tables[t] = tb
			order = append(order, t)
		}
		switch {
		case c == "deleted_at":
			tb.trashed = true
		case strings.HasPrefix(c, "_"):
		default:
			tb.cols = append(tb.cols, QuoteIdent(c))
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []viewDef
	seen := map[string]bool{}
	add := func(name, create string) error {
		if seen[name] {
			return fmt.Errorf("%w: the view %s has the name of another collection's view", api.ErrInvalid, name)
		}
		seen[name] = true
		out = append(out, viewDef{name, create})
		return nil
	}
	for _, t := range order {
		tb := tables[t]
		if strings.HasPrefix(t, "_") {
			continue
		}
		src := Qualified(n.DataSchema, t)
		cols := strings.Join(tb.cols, ", ")
		if !tb.trashed {
			if err := add(t, fmt.Sprintf("CREATE VIEW %s AS SELECT %s FROM %s", Qualified(n.ViewSchema, t), cols, src)); err != nil {
				return nil, err
			}
			continue
		}
		if err := add(t, fmt.Sprintf("CREATE VIEW %s AS SELECT %s FROM %s WHERE deleted_at IS NULL", Qualified(n.ViewSchema, t), cols, src)); err != nil {
			return nil, err
		}
		all := t + "__all"
		if err := add(all, fmt.Sprintf("CREATE VIEW %s AS SELECT %s, \"deleted_at\" FROM %s", Qualified(n.ViewSchema, all), cols, src)); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func definitionHash(create string) string {
	h := sha256.Sum256([]byte(create))
	return hex.EncodeToString(h[:8])
}

// syncViews drops the views no table implies, makes the missing and
// changed ones, and lets the role select from them.
func syncViews(ctx context.Context, tx pgx.Tx, n Names) ([]viewDef, error) {
	want, err := viewsOf(ctx, tx, n)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT c.relname::text, coalesce(obj_description(c.oid, 'pg_class'), '') FROM pg_class c
		JOIN pg_namespace ns ON ns.oid = c.relnamespace WHERE ns.nspname = $1 AND c.relkind = 'v'`, n.ViewSchema)
	if err != nil {
		return nil, err
	}
	have := map[string]string{}
	for rows.Next() {
		var name, hash string
		if err := rows.Scan(&name, &hash); err != nil {
			rows.Close()
			return nil, err
		}
		have[name] = hash
	}
	rows.Close()
	wanted := map[string]bool{}
	for _, v := range want {
		wanted[v.name] = true
	}
	for name := range have {
		if !wanted[name] {
			if _, err := tx.Exec(ctx, "DROP VIEW IF EXISTS "+Qualified(n.ViewSchema, name)); err != nil {
				return nil, err
			}
		}
	}
	for _, v := range want {
		hash := definitionHash(v.create)
		q := Qualified(n.ViewSchema, v.name)
		if h, ok := have[v.name]; ok {
			if h == hash {
				continue
			}
			if _, err := tx.Exec(ctx, "DROP VIEW "+q); err != nil {
				return nil, err
			}
		}
		for _, stmt := range []string{v.create, "COMMENT ON VIEW " + q + " IS " + mustLiteral(hash)} {
			if _, err := tx.Exec(ctx, stmt); err != nil {
				return nil, fmt.Errorf("rawsql: view %s: %w", v.name, err)
			}
		}
	}
	return want, nil
}

// grant is one privilege on one object, as GRANT names the object.
type grant struct {
	target    string // DATABASE "x", SCHEMA "x", TABLE "s"."t", …
	privilege string // SELECT, USAGE, CONNECT, or SELECT ("col") for a column
}

func (g grant) grantSQL(role string) string {
	return "GRANT " + g.privilege + " ON " + g.target + " TO " + QuoteIdent(role)
}

func (g grant) revokeSQL(role string) string {
	return "REVOKE " + g.privilege + " ON " + g.target + " FROM " + QuoteIdent(role)
}

// currentGrants are the privileges role holds itself (not through
// PUBLIC) on objects it does not own.
func currentGrants(ctx context.Context, tx pgx.Tx, role string) ([]grant, error) {
	rows, err := tx.Query(ctx, `WITH r AS (SELECT oid FROM pg_roles WHERE rolname = $1)
		SELECT 'DATABASE ' || quote_ident(d.datname), a.privilege_type::text
		  FROM pg_database d, aclexplode(d.datacl) a, r WHERE a.grantee = r.oid
		UNION ALL SELECT 'SCHEMA ' || quote_ident(n.nspname), a.privilege_type::text
		  FROM pg_namespace n, aclexplode(n.nspacl) a, r WHERE a.grantee = r.oid AND n.nspowner <> r.oid
		UNION ALL SELECT CASE WHEN c.relkind = 'S' THEN 'SEQUENCE ' ELSE 'TABLE ' END || '"' || replace(n.nspname, '"', '""') || '"."' || replace(c.relname, '"', '""') || '"',
		  a.privilege_type::text
		  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace, aclexplode(c.relacl) a, r
		  WHERE a.grantee = r.oid AND c.relowner <> r.oid
		UNION ALL SELECT 'TABLE "' || replace(n.nspname, '"', '""') || '"."' || replace(c.relname, '"', '""') || '"',
		  a.privilege_type::text || ' (' || quote_ident(at.attname) || ')'
		  FROM pg_attribute at JOIN pg_class c ON c.oid = at.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace,
		  aclexplode(at.attacl) a, r WHERE a.grantee = r.oid AND c.relowner <> r.oid
		UNION ALL SELECT 'FUNCTION ' || p.oid::regprocedure::text, a.privilege_type::text
		  FROM pg_proc p, aclexplode(p.proacl) a, r WHERE a.grantee = r.oid AND p.proowner <> r.oid
		UNION ALL SELECT 'LANGUAGE ' || quote_ident(l.lanname), a.privilege_type::text
		  FROM pg_language l, aclexplode(l.lanacl) a, r WHERE a.grantee = r.oid
		UNION ALL SELECT 'TYPE ' || format_type(t.oid, NULL), a.privilege_type::text
		  FROM pg_type t, aclexplode(t.typacl) a, r WHERE a.grantee = r.oid AND t.typowner <> r.oid
		UNION ALL SELECT 'TABLESPACE ' || quote_ident(s.spcname), a.privilege_type::text
		  FROM pg_tablespace s, aclexplode(s.spcacl) a, r WHERE a.grantee = r.oid
		UNION ALL SELECT 'FOREIGN DATA WRAPPER ' || quote_ident(w.fdwname), a.privilege_type::text
		  FROM pg_foreign_data_wrapper w, aclexplode(w.fdwacl) a, r WHERE a.grantee = r.oid
		UNION ALL SELECT 'FOREIGN SERVER ' || quote_ident(s.srvname), a.privilege_type::text
		  FROM pg_foreign_server s, aclexplode(s.srvacl) a, r WHERE a.grantee = r.oid`, role)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []grant
	for rows.Next() {
		var g grant
		if err := rows.Scan(&g.target, &g.privilege); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// syncGrants gives the role exactly what it is due: CONNECT on the
// database, USAGE on its view schema and SELECT on each view, and takes
// away whatever else it holds itself.
func syncGrants(ctx context.Context, tx pgx.Tx, n Names, database string, views []viewDef) error {
	due := map[grant]bool{
		{target: "DATABASE " + QuoteIdent(database), privilege: "CONNECT"}: true,
		{target: "SCHEMA " + QuoteIdent(n.ViewSchema), privilege: "USAGE"}: true,
	}
	for _, v := range views {
		due[grant{target: "TABLE " + Qualified(n.ViewSchema, v.name), privilege: "SELECT"}] = true
	}
	cur, err := currentGrants(ctx, tx, n.Role)
	if err != nil {
		return err
	}
	have := map[grant]bool{}
	for _, g := range cur {
		// quote_ident leaves a plain name bare; GRANT accepts it either way,
		// so compare in the quoted form.
		g = normalize(g)
		have[g] = true
		if !due[g] {
			if _, err := tx.Exec(ctx, g.revokeSQL(n.Role)); err != nil {
				return err
			}
		}
	}
	var add []grant
	for g := range due {
		if !have[g] {
			add = append(add, g)
		}
	}
	sort.Slice(add, func(i, j int) bool { return add[i].target < add[j].target })
	for _, g := range add {
		if _, err := tx.Exec(ctx, g.grantSQL(n.Role)); err != nil {
			return err
		}
	}
	return nil
}

func normalize(g grant) grant {
	for _, kind := range []string{"DATABASE ", "SCHEMA "} {
		if name, ok := strings.CutPrefix(g.target, kind); ok && !strings.HasPrefix(name, `"`) {
			g.target = kind + QuoteIdent(name)
		}
	}
	return g
}
