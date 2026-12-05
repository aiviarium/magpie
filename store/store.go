// Package store is the platform's store core on Postgres: the schema made by
// numbered, embedded migrations, and change notifications. *Store
// implements api.Platform.
package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"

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

func checkSecret(k api.SecretKey) error {
	if k.Namespace == "" {
		return fmt.Errorf("a secret has a namespace: %w", api.ErrInvalid)
	}
	return checkSecretName(k.Name)
}

func checkSecretName(name string) error {
	if name == "" || len(name) > 200 || strings.ContainsFunc(name, unicode.IsControl) {
		return fmt.Errorf("a secret's name is 1 to 200 characters, without control characters: %w", api.ErrInvalid)
	}
	return nil
}

// A sealed value is bound to its row: a copy in another row does not open.
func secretContext(k api.SecretKey) string {
	return "secrets/" + k.Namespace + "/" + k.Owner + "/" + k.Name
}

func (x secrets) Set(ctx context.Context, k api.SecretKey, value []byte, by string) error {
	if err := checkSecret(k); err != nil {
		return err
	}
	if len(value) > api.MaxSecret {
		return fmt.Errorf("a secret is at most 64 KiB: %w", api.ErrInvalid)
	}
	_, err := dbtx.On(ctx, x.s.pool).Exec(ctx, `INSERT INTO rookery.secrets (namespace, owner, name, sealed, updated_by) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (namespace, owner, name) DO UPDATE SET sealed = EXCLUDED.sealed, updated_by = EXCLUDED.updated_by, updated_at = now()`,
		k.Namespace, k.Owner, k.Name, x.s.o.Key.Seal(value, secretContext(k)), by)
	return err
}

func (x secrets) Get(ctx context.Context, k api.SecretKey) ([]byte, error) {
	var sealed []byte
	err := dbtx.On(ctx, x.s.pool).QueryRow(ctx, "SELECT sealed FROM rookery.secrets WHERE namespace = $1 AND owner = $2 AND name = $3",
		k.Namespace, k.Owner, k.Name).Scan(&sealed)
	if err != nil {
		return nil, notFound(err, "secret "+k.Namespace+"/"+k.Name)
	}
	v, err := x.s.o.Key.Open(sealed, secretContext(k))
	if err != nil {
		return nil, fmt.Errorf("opening secret %s/%s: %w", k.Namespace, k.Name, err)
	}
	return v, nil
}

func (x secrets) List(ctx context.Context, q api.SecretQuery) ([]api.SecretInfo, error) {
	var ns *string
	if q.Namespace != "" {
		ns = &q.Namespace
	}
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, `SELECT namespace, owner, name, updated_at, updated_by FROM rookery.secrets
		WHERE ($1::text IS NULL OR namespace = $1) AND ($2::text[] IS NULL OR owner = ANY ($2))
		ORDER BY namespace, name, owner`, ns, q.Owners)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.SecretInfo, error) {
		var i api.SecretInfo
		err := r.Scan(&i.Key.Namespace, &i.Key.Owner, &i.Key.Name, &i.UpdatedAt, &i.UpdatedBy)
		return i, err
	})
}

func (x secrets) Delete(ctx context.Context, k api.SecretKey) (bool, error) {
	t, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "DELETE FROM rookery.secrets WHERE namespace = $1 AND owner = $2 AND name = $3", k.Namespace, k.Owner, k.Name)
	return err == nil && t.RowsAffected() > 0, err
}

// Rename opens the value and seals it again under its new name.
func (x secrets) Rename(ctx context.Context, k api.SecretKey, name, by string) error {
	if err := checkSecretName(name); err != nil {
		return err
	}
	return dbtx.Begin(ctx, x.s.pool, func(ctx context.Context, tx pgx.Tx) error {
		v, err := x.Get(ctx, k)
		if err != nil {
			return err
		}
		to := k
		to.Name = name
		_, err = tx.Exec(ctx, `UPDATE rookery.secrets SET name = $4, sealed = $5, updated_by = $6, updated_at = now()
			WHERE namespace = $1 AND owner = $2 AND name = $3`, k.Namespace, k.Owner, k.Name, name, x.s.o.Key.Seal(v, secretContext(to)), by)
		if isUnique(err) {
			return fmt.Errorf("there is a secret %s already: %w", name, api.ErrExists)
		}
		return err
	})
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
