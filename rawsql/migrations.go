package rawsql

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/sparrow/go/status"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
)

// Migration is one file of a plugin's migrations/sql/.
type Migration struct {
	Version int64
	File    string // 0001_init.sql
	SQL     string
}

func (m Migration) checksum() string {
	h := sha256.Sum256([]byte(m.SQL))
	return hex.EncodeToString(h[:])
}

// MigrationsOf reads the .sql files at the root of files (a plugin's
// migrations/sql), in order. A file is named <digits>_<name>.sql with a
// version of at least 1; two files of one version are refused. A nil
// files is no migrations.
func MigrationsOf(files fs.FS) ([]Migration, error) {
	if files == nil {
		return nil, nil
	}
	ents, err := fs.ReadDir(files, ".")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Migration
	seen := map[int64]string{}
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".sql") {
			continue
		}
		num, rest, ok := strings.Cut(strings.TrimSuffix(name, ".sql"), "_")
		v, err := strconv.ParseInt(num, 10, 64)
		if !ok || err != nil || v < 1 || rest == "" {
			return nil, fmt.Errorf("%w: the SQL migration %s is not named <version>_<name>.sql", api.ErrInvalid, name)
		}
		if prev, dup := seen[v]; dup {
			return nil, fmt.Errorf("%w: the SQL migrations %s and %s share version %d", api.ErrInvalid, prev, name, v)
		}
		seen[v] = name
		b, err := fs.ReadFile(files, name)
		if err != nil {
			return nil, err
		}
		out = append(out, Migration{Version: v, File: name, SQL: string(b)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}

// Migrate applies a plugin's pending SQL migrations, each once, in its own
// transaction, as the plugin's role, and answers the versions it applied.
// An applied file that has changed is an error naming it, and so is a
// failing one, whose changes roll back.
//
// The role cannot write rookery, so the record cannot be in the
// migration's own transaction. A marker row in the plugin's raw schema
// (x_<plugin>._rookery_migrations) is: the file and its marker commit
// together, and after a crash before the platform's record the next run
// reads the marker (as the role) and records the migration then.
func (s *SQL) Migrate(ctx context.Context, plugin string, files []Migration) ([]int64, error) {
	if len(files) == 0 {
		return nil, nil
	}
	n, err := s.Names(plugin)
	if err != nil {
		return nil, err
	}
	pw, _, err := s.credential(ctx, plugin)
	if err != nil {
		return nil, err
	}
	// Two servers on one database run a file once.
	lock, err := dbtx.On(ctx, s.o.Pool).Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := lock.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('rookery.sql.migrate:' || $1))", plugin); err != nil {
		return nil, err
	}
	applied := map[int64]string{}
	rows, err := lock.Query(ctx, "SELECT version, checksum FROM rookery.plugin_sql_migrations WHERE plugin = $1", plugin)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var v int64
		var sum string
		if err := rows.Scan(&v, &sum); err != nil {
			rows.Close()
			return nil, err
		}
		applied[v] = sum
	}
	rows.Close()
	cc := s.o.Pool.Config().ConnConfig.Copy()
	cc.User, cc.Password = n.Role, pw
	cc.RuntimeParams = map[string]string{"application_name": "rookery-sql-migration"}
	cc.ConnectTimeout = 10 * time.Second
	conn, err := pgx.ConnectConfig(ctx, cc)
	if err != nil {
		return nil, mapError(err)
	}
	defer conn.Close(context.WithoutCancel(ctx))
	if _, err := conn.Exec(ctx, fmt.Sprintf("SET statement_timeout = '%dms'", s.o.Limits.Migration.Milliseconds())); err != nil {
		return nil, mapError(err)
	}
	marker := Qualified(n.RawSchema, "_rookery_migrations")
	if _, err := conn.Exec(ctx, "CREATE TABLE IF NOT EXISTS "+marker+" (version bigint PRIMARY KEY, checksum text NOT NULL)"); err != nil {
		return nil, mapError(err)
	}
	marked := map[int64]string{}
	mrows, err := conn.Query(ctx, "SELECT version, checksum FROM "+marker)
	if err != nil {
		return nil, mapError(err)
	}
	for mrows.Next() {
		var v int64
		var sum string
		if err := mrows.Scan(&v, &sum); err != nil {
			mrows.Close()
			return nil, err
		}
		marked[v] = sum
	}
	mrows.Close()
	var done []int64
	for _, m := range files {
		sum := m.checksum()
		if have, ok := applied[m.Version]; ok {
			if have != sum {
				return done, api.Fail(uint64(status.FailedPrecondition), "rookery.sql.migration_changed",
					fmt.Sprintf("the SQL migration %s of %s was applied and has changed since; add a new one instead", m.File, plugin))
			}
			continue
		}
		if have, ok := marked[m.Version]; !ok || have != sum {
			mctx, cancel := context.WithTimeout(ctx, s.o.Limits.Migration+5*time.Second)
			err := pgx.BeginFunc(mctx, conn, func(tx pgx.Tx) error {
				if _, err := tx.Exec(mctx, m.SQL); err != nil {
					return err
				}
				_, err := tx.Exec(mctx, "INSERT INTO "+marker+" (version, checksum) VALUES ($1, $2) ON CONFLICT (version) DO UPDATE SET checksum = $2", m.Version, sum)
				return err
			})
			cancel()
			if err != nil {
				return done, fmt.Errorf("the SQL migration %s of %s failed: %w", m.File, plugin, mapError(err))
			}
		}
		if _, err := lock.Exec(ctx, "INSERT INTO rookery.plugin_sql_migrations (plugin, version, name, checksum) VALUES ($1, $2, $3, $4)",
			plugin, m.Version, m.File, sum); err != nil {
			return done, err
		}
		done = append(done, m.Version)
	}
	return done, lock.Commit(ctx)
}
