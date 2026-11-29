// Package store is the platform's store core on Postgres: the schema
// rookery made by numbered, embedded migrations, sealed secrets, settings,
// hosts, the state the hub's document is computed from, the leader lock
// and change notifications. *Store implements api.Platform.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/events"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/signal"
	"github.com/aiviarium/rookery/platform/jobs"
	"github.com/aiviarium/rookery/platform/seal"
)

// Options configure Open.
type Options struct {
	// URL is the database, postgres://…
	URL string
	// Key seals secrets and credentials.
	Key *seal.Key
	// ConnectTimeout bounds connecting and migrating (default 30 s).
	ConnectTimeout time.Duration
	// LeaderPoll is how often a standby tries the leader lock (default 1 s).
	LeaderPoll time.Duration
	// Jobs tune the job runner.
	Jobs   jobs.Options
	Logger *slog.Logger
}

// Store is the platform on one Postgres database.
type Store struct {
	o    Options
	pool *pgxpool.Pool
	log  *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	// listening is closed once the listener first LISTENs.
	listening chan struct{}

	mu   sync.Mutex
	subs map[chan struct{}]struct{}

	sig  *signal.Broker
	jobs *jobs.Jobs
	bus  *events.Bus
}

var (
	_ api.Platform   = (*Store)(nil)
	_ api.Facilities = (*Store)(nil)
)

// Open connects, applies missing migrations and starts listening for
// changes.
func Open(ctx context.Context, o Options) (*Store, error) {
	if o.Key == nil {
		return nil, errors.New("store: a sealing key is required")
	}
	if o.ConnectTimeout <= 0 {
		o.ConnectTimeout = 30 * time.Second
	}
	if o.LeaderPoll <= 0 {
		o.LeaderPoll = time.Second
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	cfg, err := pgxpool.ParseConfig(o.URL)
	if err != nil {
		return nil, fmt.Errorf("store: the database URL: %w", err)
	}
	if cfg.ConnConfig.ConnectTimeout == 0 {
		cfg.ConnConfig.ConnectTimeout = 10 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, o.ConnectTimeout)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(cctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	if err := pool.Ping(cctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("store: cannot reach the database at %s: %w", redact(o.URL), err)
	}
	if _, err := Migrate(cctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	s := &Store{o: o, pool: pool, log: log, subs: map[chan struct{}]struct{}{}, sig: signal.New(), listening: make(chan struct{})}
	if o.Jobs.Log == nil {
		o.Jobs.Log = log
	}
	s.jobs = jobs.New(queue{s}, o.Jobs)
	s.bus = events.New(func() api.Access { return access{s} })
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.wg.Add(1)
	go s.listen()
	// Wait for the listener, so a change made right after Open is heard.
	select {
	case <-s.listening:
	case <-cctx.Done():
		s.Close()
		return nil, fmt.Errorf("store: listening for changes: %w", cctx.Err())
	}
	return s, nil
}

// redact drops the password from a database URL, for messages.
func redact(u string) string {
	cfg, err := pgconn.ParseConfig(u)
	if err != nil {
		return "(unparseable URL)"
	}
	return fmt.Sprintf("%s:%d/%s", cfg.Host, cfg.Port, cfg.Database)
}

// Pool is the connection pool, for the platform's own packages.
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// Close stops the listener and closes the pool.
func (s *Store) Close() {
	s.cancel()
	s.wg.Wait()
	s.pool.Close()
}

func (s *Store) Hosts() api.Hosts       { return hosts{s} }
func (s *Store) Secrets() api.Secrets   { return secrets{s} }
func (s *Store) Settings() api.Settings { return settings{s} }
func (s *Store) HubLinks() api.HubLinks { return hubLinks{s} }
func (s *Store) Grants() api.Grants     { return grants{s} }
func (s *Store) Leader() api.Leader     { return &leader{s: s} }
func (s *Store) Changes() api.Changes   { return s }

// Signal receives a value, coalesced, after a NOTIFY on rookery_signals
// with key as its payload, and once after the listener reconnects, until
// ctx ends.
func (s *Store) Signal(ctx context.Context, key string) <-chan struct{} {
	return s.sig.Subscribe(ctx, key)
}

func isUnique(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

func isForeignKey(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23503"
}

func isCheck(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && (pe.Code == "23514" || pe.Code == "23502" || pe.Code == "22P02")
}

func notFound(err error, what string) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%s: %w", what, api.ErrNotFound)
	}
	return err
}

// ---- secrets

type secrets struct{ s *Store }

func secretContext(scope, name string) string { return "secrets/" + scope + "/" + name }

func (x secrets) Put(ctx context.Context, scope, name string, value []byte) error {
	if scope == "" || name == "" {
		return fmt.Errorf("a secret needs a scope and a name: %w", api.ErrInvalid)
	}
	_, err := dbtx.On(ctx, x.s.pool).Exec(ctx, `INSERT INTO rookery.secrets (scope, name, sealed) VALUES ($1, $2, $3)
		ON CONFLICT (scope, name) DO UPDATE SET sealed = EXCLUDED.sealed, updated_at = now()`,
		scope, name, x.s.o.Key.Seal(value, secretContext(scope, name)))
	return err
}

func (x secrets) Get(ctx context.Context, scope, name string) ([]byte, error) {
	var b []byte
	err := dbtx.On(ctx, x.s.pool).QueryRow(ctx, "SELECT sealed FROM rookery.secrets WHERE scope = $1 AND name = $2", scope, name).Scan(&b)
	if err != nil {
		return nil, notFound(err, "secret "+scope+"/"+name)
	}
	return x.s.o.Key.Open(b, secretContext(scope, name))
}

func (x secrets) Delete(ctx context.Context, scope, name string) error {
	t, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "DELETE FROM rookery.secrets WHERE scope = $1 AND name = $2", scope, name)
	if err == nil && t.RowsAffected() == 0 {
		return fmt.Errorf("secret %s/%s: %w", scope, name, api.ErrNotFound)
	}
	return err
}

func (x secrets) List(ctx context.Context, scope string) ([]string, error) {
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, "SELECT name FROM rookery.secrets WHERE scope = $1 ORDER BY name", scope)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// ---- settings

type settings struct{ s *Store }

func (x settings) Get(ctx context.Context, key string) ([]byte, error) {
	var b []byte
	err := dbtx.On(ctx, x.s.pool).QueryRow(ctx, "SELECT value FROM rookery.settings WHERE key = $1", key).Scan(&b)
	if err != nil {
		return nil, notFound(err, "setting "+key)
	}
	return b, nil
}

func (x settings) Set(ctx context.Context, key string, value []byte) error {
	if key == "" || !json.Valid(value) {
		return fmt.Errorf("a setting is a key and a JSON value: %w", api.ErrInvalid)
	}
	_, err := dbtx.On(ctx, x.s.pool).Exec(ctx, `INSERT INTO rookery.settings (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`, key, value)
	return err
}

func (x settings) Delete(ctx context.Context, key string) error {
	t, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "DELETE FROM rookery.settings WHERE key = $1", key)
	if err == nil && t.RowsAffected() == 0 {
		return fmt.Errorf("setting %s: %w", key, api.ErrNotFound)
	}
	return err
}

func (x settings) List(ctx context.Context, prefix string) (map[string][]byte, error) {
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, "SELECT key, value FROM rookery.settings WHERE starts_with(key, $1)", prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]byte{}
	for rows.Next() {
		var k string
		var v []byte
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// ---- hub links

type hubLinks struct{ s *Store }

func linkContext(node string) string { return "hub_links/" + node }

func (x hubLinks) scan(row pgx.Row) (api.HubLink, error) {
	var l api.HubLink
	var sealed []byte
	if err := row.Scan(&l.Node, &l.SecretName, &sealed, &l.CreatedAt); err != nil {
		return l, err
	}
	v, err := x.s.o.Key.Open(sealed, linkContext(l.Node))
	if err != nil {
		return l, fmt.Errorf("hub link of %s: %w", l.Node, err)
	}
	l.Credential = v
	return l, nil
}

func (x hubLinks) List(ctx context.Context) ([]api.HubLink, error) {
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, "SELECT node, secret_name, credential, created_at FROM rookery.hub_links ORDER BY node")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.HubLink
	for rows.Next() {
		l, err := x.scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (x hubLinks) Get(ctx context.Context, node string) (api.HubLink, error) {
	l, err := x.scan(dbtx.On(ctx, x.s.pool).QueryRow(ctx, "SELECT node, secret_name, credential, created_at FROM rookery.hub_links WHERE node = $1", node))
	return l, notFound(err, "hub link of "+node)
}

func (x hubLinks) Put(ctx context.Context, l api.HubLink) error {
	if l.Node == "" || l.SecretName == "" || len(l.Credential) == 0 {
		return fmt.Errorf("a hub link needs a node, a secret name and a credential: %w", api.ErrInvalid)
	}
	_, err := dbtx.On(ctx, x.s.pool).Exec(ctx, `INSERT INTO rookery.hub_links (node, secret_name, credential) VALUES ($1, $2, $3)
		ON CONFLICT (node) DO UPDATE SET secret_name = EXCLUDED.secret_name, credential = EXCLUDED.credential, created_at = now()`,
		l.Node, l.SecretName, x.s.o.Key.Seal(l.Credential, linkContext(l.Node)))
	if isUnique(err) {
		return fmt.Errorf("secret name %s is taken: %w", l.SecretName, api.ErrExists)
	}
	return err
}

func (x hubLinks) Remove(ctx context.Context, node string) error {
	t, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "DELETE FROM rookery.hub_links WHERE node = $1", node)
	if err == nil && t.RowsAffected() == 0 {
		return fmt.Errorf("hub link of %s: %w", node, api.ErrNotFound)
	}
	return err
}

// ---- grants

type grants struct{ s *Store }

func (x grants) List(ctx context.Context) ([]api.Grant, error) {
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, "SELECT principal, facet, level FROM rookery.hub_grants ORDER BY principal, facet")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.Grant, error) {
		var g api.Grant
		err := r.Scan(&g.Principal, &g.Facet, &g.Level)
		return g, err
	})
}

func (x grants) Put(ctx context.Context, g api.Grant) error {
	if g.Principal == "" || g.Facet == "" {
		return fmt.Errorf("a grant needs a principal and a facet: %w", api.ErrInvalid)
	}
	_, err := dbtx.On(ctx, x.s.pool).Exec(ctx, `INSERT INTO rookery.hub_grants (principal, facet, level) VALUES ($1, $2, $3)
		ON CONFLICT (principal, facet) DO UPDATE SET level = EXCLUDED.level`, g.Principal, g.Facet, g.Level)
	if isCheck(err) {
		return fmt.Errorf("level %q is not view, use or manage: %w", g.Level, api.ErrInvalid)
	}
	return err
}

func (x grants) Remove(ctx context.Context, g api.Grant) error {
	t, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "DELETE FROM rookery.hub_grants WHERE principal = $1 AND facet = $2", g.Principal, g.Facet)
	if err == nil && t.RowsAffected() == 0 {
		return fmt.Errorf("grant of %s on %s: %w", g.Principal, g.Facet, api.ErrNotFound)
	}
	return err
}

// ---- changes

// Subscribe implements api.Changes.
func (s *Store) Subscribe(ctx context.Context) <-chan struct{} {
	ch := make(chan struct{}, 1)
	s.mu.Lock()
	s.subs[ch] = struct{}{}
	s.mu.Unlock()
	go func() {
		select {
		case <-ctx.Done():
		case <-s.ctx.Done():
		}
		s.mu.Lock()
		delete(s.subs, ch)
		s.mu.Unlock()
	}()
	return ch
}

func (s *Store) notify() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// listen holds a connection that LISTENs for rookery_changes and
// rookery_signals. After it reconnects, subscribers are told once, since a
// change may have been missed meanwhile.
func (s *Store) listen() {
	defer s.wg.Done()
	backoff := 200 * time.Millisecond
	first := true
	for s.ctx.Err() == nil {
		err := s.listenOnce(&first)
		if s.ctx.Err() != nil {
			return
		}
		s.log.Warn("the change listener lost its connection; reconnecting", "err", err)
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > 5*time.Second {
			backoff = 5 * time.Second
		}
	}
}

func (s *Store) listenOnce(first *bool) error {
	cctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	conn, err := s.pool.Acquire(cctx)
	cancel()
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(s.ctx, "LISTEN rookery_changes; LISTEN rookery_signals"); err != nil {
		conn.Conn().Close(context.Background())
		return err
	}
	if !*first {
		s.notify()
		s.sig.NotifyAll()
	} else {
		close(s.listening)
	}
	*first = false
	for {
		n, err := conn.Conn().WaitForNotification(s.ctx)
		if err != nil {
			// The connection's state is unknown now: do not return it to
			// the pool.
			conn.Conn().Close(context.Background())
			return err
		}
		if n.Channel == "rookery_signals" {
			s.sig.Notify(n.Payload)
			continue
		}
		s.notify()
	}
}
