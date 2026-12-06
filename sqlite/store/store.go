// Package store is the platform's store core on SQLite: the schema made by
// numbered, embedded migrations, one writer, a small reader pool, and
// in-process change notifications. *Store implements api.Platform.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ncruces/go-sqlite3"
	sqlite3driver "github.com/ncruces/go-sqlite3/driver" // registers "sqlite3"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/events"
	"github.com/aiviarium/magpie/internal/signal"
	"github.com/aiviarium/magpie/jobs"
	"github.com/aiviarium/magpie/seal"
)

// Options configure Open.
type Options struct {
	// Path is the database file. Its directory exists, and has mode 0700.
	Path string
	// Key seals secrets and credentials.
	Key *seal.Key
	// ConnectTimeout bounds opening and migrating (default 30 s).
	ConnectTimeout time.Duration
	// Jobs tune the job runner.
	Jobs jobs.Options
	// Synchronous is the database's synchronous pragma: "" is normal, and
	// tests pass "off".
	Synchronous string
	Logger      *slog.Logger
}

// Store is the platform in one SQLite file.
type Store struct {
	o    Options
	log  *slog.Logger
	lock *os.File
	w    *sql.DB // the writer: one connection, BEGIN IMMEDIATE
	r    *sql.DB // readers, which never write

	sig  *signal.Broker
	jobs *jobs.Jobs
	bus  *events.Bus

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	closeOnce sync.Once
}

var (
	_ api.Platform   = (*Store)(nil)
	_ api.Facilities = (*Store)(nil)
)

// Open takes the file's lock, makes the file (mode 0600) when it is
// missing, opens it and applies the migrations it does not have yet. A
// database newer than this binary is refused, and so is a second process
// on the same file (storage.backend.one_process,
// storage.backend.single_process_lock).
func Open(ctx context.Context, o Options) (*Store, error) {
	if o.Key == nil {
		return nil, errors.New("store: a sealing key is required")
	}
	if o.Path == "" {
		return nil, errors.New("store: a database path is required")
	}
	switch o.Synchronous {
	case "", "normal", "off", "full":
	default:
		return nil, fmt.Errorf("store: synchronous %q is normal, off or full", o.Synchronous)
	}
	if o.ConnectTimeout <= 0 {
		o.ConnectTimeout = 30 * time.Second
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if err := os.MkdirAll(filepath.Dir(o.Path), 0o700); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	lock, err := lockFile(o.Path + ".lock")
	if err != nil {
		return nil, fmt.Errorf("store: another magpie serve uses %s: %w", o.Path, err)
	}
	cctx, cancel := context.WithTimeout(ctx, o.ConnectTimeout)
	defer cancel()
	s, err := open(cctx, o, log, lock)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	return s, nil
}

func open(ctx context.Context, o Options, log *slog.Logger, lock *os.File) (*Store, error) {
	// The files are made here, so their mode is ours: the driver makes the
	// journal's files with the process's umask alone.
	for _, p := range []string{o.Path, o.Path + "-wal", o.Path + "-shm"} {
		f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("store: %w", err)
		}
		_ = f.Close()
	}
	private := func(*sqlite3.Conn) error {
		for _, suffix := range []string{"-wal", "-shm"} {
			if err := os.Chmod(o.Path+suffix, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		return nil
	}
	w, err := sqlite3driver.Open(dsn(o.Path, false, o.Synchronous), private)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	w.SetMaxOpenConns(1)
	r, err := sqlite3driver.Open(dsn(o.Path, true, o.Synchronous), private)
	if err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("store: %w", err)
	}
	r.SetMaxOpenConns(4)
	fail := func(err error) (*Store, error) {
		_ = r.Close()
		_ = w.Close()
		return nil, err
	}
	if err := w.PingContext(ctx); err != nil {
		return fail(fmt.Errorf("store: opening %s: %w", o.Path, err))
	}
	if _, err := Migrate(ctx, w); err != nil {
		return fail(err)
	}
	if err := r.PingContext(ctx); err != nil {
		return fail(fmt.Errorf("store: opening %s: %w", o.Path, err))
	}
	s := &Store{o: o, log: log, lock: lock, w: w, r: r, sig: signal.New()}
	if o.Jobs.Log == nil {
		o.Jobs.Log = log
	}
	s.jobs = jobs.New(queue{s}, o.Jobs)
	s.bus = events.New(func() api.Access { return access{s} })
	s.ctx, s.cancel = context.WithCancel(context.Background())
	return s, nil
}

// dsn is the connection string of the writer, or of a reader: the same
// pragmas, and no writing.
func dsn(path string, reader bool, synchronous string) string {
	if synchronous == "" {
		synchronous = "normal"
	}
	// Order matters to the driver: the busy timeout comes first.
	q := url.Values{"_pragma": {
		"busy_timeout(5000)", "journal_mode(wal)", "foreign_keys(1)", "synchronous(" + synchronous + ")",
	}}
	if reader {
		q.Add("_pragma", "query_only(1)")
	} else {
		q.Set("_txlock", "immediate")
	}
	return "file:" + dsnPath(path) + "?" + q.Encode()
}

// dsnPath is a file name as a URI's path.
func dsnPath(path string) string { return (&url.URL{Path: path}).EscapedPath() }

// Close folds the journal into the database, closes it and gives up the
// file's lock. It is safe to call more than once.
func (s *Store) Close() {
	s.closeOnce.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		s.wg.Wait()
		_ = s.r.Close()
		if _, err := s.w.ExecContext(context.Background(), "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			s.log.Warn("store: checkpointing the journal failed", "err", err)
		}
		_ = s.w.Close()
		unlockFile(s.lock)
	})
}

// Pool is the writing connection, for the tests that look at the schema
// directly. Code outside the backend never uses it.
func (s *Store) Pool() *sql.DB { return s.r }

// Writer is the one writing connection.
func (s *Store) Writer() *sql.DB { return s.w }

func (s *Store) Jobs() api.Jobs       { return s.jobs }
func (s *Store) Leases() api.Leases   { return leases{s} }
func (s *Store) Topics() api.Topics   { return topics{s} }
func (s *Store) Events() api.Events   { return s.bus }
func (s *Store) Notify() api.Notify   { return notify{s} }
func (s *Store) Storage() api.Storage { return storage{s} }
func (s *Store) Secrets() api.Secrets { return secrets{s} }
func (s *Store) Access() api.Access   { return access{s} }
func (s *Store) Audit() api.Audit     { return audit{s} }
func (s *Store) Users() api.Users     { return users{s} }

// now is the current time in Unix microseconds, the database's unit.
func now() int64 { return time.Now().UTC().UnixMicro() }

// micros is a time in the database's unit.
func micros(t time.Time) int64 { return t.UTC().UnixMicro() }

// at is a time kept in the database.
func at(n int64) time.Time { return time.UnixMicro(n).UTC() }

// atp is an optional time kept in the database.
func atp(n sql.NullInt64) *time.Time {
	if !n.Valid {
		return nil
	}
	t := at(n.Int64)
	return &t
}

// optMicros is an optional time as a database value.
func optMicros(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().UnixMicro()
}

// scanAt reads a time, null when the row has none.
func scanAt(n *sql.NullInt64) *time.Time {
	return atp(*n)
}

// boolValue is a boolean as SQLite keeps it.
func boolValue(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// ids returns a 16-byte id as a database value.
func idArg(id [16]byte) []byte { return id[:] }

// idOf reads a 16-byte id.
func idOf(b []byte) [16]byte {
	var id [16]byte
	copy(id[:], b)
	return id
}

// idsArg returns a list of ids for an IN clause.
func idsArg(ids [][16]byte) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id[:]
	}
	return out
}

// jsonValue is a JSON value or NULL.
func jsonValue(b []byte) any {
	if b == nil {
		return nil
	}
	return string(b)
}

// inClause writes ?, ?, ? for n values.
func inClause(n int) string {
	if n == 0 {
		return "NULL"
	}
	s := "?"
	for i := 1; i < n; i++ {
		s += ", ?"
	}
	return s
}
