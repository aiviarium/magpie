// Package schedules starts jobs on schedules: by a cron expression read
// in a time zone, or every so many seconds. A schedule belongs to a
// namespace and starts jobs of that namespace's kinds (notes.sync for
// the plugin notes) as the principal that made it. Plugins declare
// schedules in their manifests (Declare); others make them through
// rookery.schedules.
//
// Only the leader fires schedules (Run). A firing while the schedule's
// last job is still open starts no second job. Firings missed while no
// leader ran follow the schedule's Missed: skip drops them, once starts
// one job for all of them, all starts one for each, up to 100.
package schedules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/ids"
)

// Limits.
const (
	// MaxPerNamespace is how many schedules a namespace has.
	MaxPerNamespace = 100
	// MaxCatchUp is how many missed firings Missed all starts jobs for.
	MaxCatchUp = 100
	// MinEvery is the shortest interval.
	MinEvery = 1
	// Grace is how late a firing may be and still count as on time.
	Grace = 90 * time.Second
)

// Missed policies.
const (
	MissedSkip = "skip"
	MissedOnce = "once"
	MissedAll  = "all"
)

// When is when a schedule fires: Cron (in Timezone, UTC by default) or
// Every seconds.
type When struct {
	Cron     string
	Timezone string
	Every    uint64
}

// Job is the job a schedule starts.
type Job struct {
	Kind        string
	Params      api.Values
	Subject     string
	MaxAttempts int
}

// Schedule is a schedule.
type Schedule struct {
	ID        [16]byte
	Namespace string
	Name      string
	When      When
	Missed    string
	Job       Job
	Enabled   bool
	// Declared is one from a plugin's manifest, which Declare keeps.
	Declared  bool
	CreatedBy string
	NextAt    *time.Time
	LastAt    *time.Time
	LastJob   *[16]byte
	CreatedAt time.Time
	UpdatedAt time.Time
}

// New is a schedule to make.
type New struct {
	Name    string
	When    When
	Missed  string // "" is skip
	Job     Job
	Enabled *bool // nil is yes
}

// Changes are changes to a schedule; nil fields stay.
type Changes struct {
	When    *When
	Missed  *string
	Job     *Job
	Enabled *bool
}

// Options configure New.
type Options struct {
	Pool     *pgxpool.Pool
	Platform api.Facilities
	Log      *slog.Logger
	// Now is the clock; time.Now by default.
	Now func() time.Time
	// Poll is the longest Run waits between looks; 15 s by default.
	Poll time.Duration
}

// Schedules are the schedules.
type Schedules struct {
	o    Options
	wake chan struct{}
}

// Open makes the schedules.
func Open(o Options) (*Schedules, error) {
	if o.Pool == nil || o.Platform == nil {
		return nil, errors.New("schedules: a pool and the platform are required")
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Poll <= 0 {
		o.Poll = 15 * time.Second
	}
	return &Schedules{o: o, wake: make(chan struct{}, 1)}, nil
}

func (s *Schedules) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// KindOf reports whether a namespace's schedules may start a kind: its
// own, namespace.*; the namespace "" (an administrator's) any.
func KindOf(namespace, kind string) bool {
	return namespace == "" || strings.HasPrefix(kind, namespace+".")
}

// next is when a schedule fires next after t.
func (w When) next(t time.Time) (time.Time, error) {
	if w.Every > 0 {
		return t.Add(time.Duration(w.Every) * time.Second), nil
	}
	c, err := ParseCron(w.Cron)
	if err != nil {
		return time.Time{}, err
	}
	loc, err := w.location()
	if err != nil {
		return time.Time{}, err
	}
	n := c.Next(t, loc)
	if n.IsZero() {
		return n, fmt.Errorf("the cron expression %q never matches", w.Cron)
	}
	return n, nil
}

func (w When) location() (*time.Location, error) {
	if w.Timezone == "" || w.Timezone == "UTC" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(w.Timezone)
	if err != nil {
		return nil, fmt.Errorf("%q is not an IANA time zone", w.Timezone)
	}
	return loc, nil
}

// check validates a schedule's when, missed and job for a namespace.
func check(namespace string, w When, missed string, j Job) error {
	switch {
	case w.Every > 0 && w.Cron != "":
		return fmt.Errorf("%w: a schedule fires by a cron expression or every so many seconds, not both", api.ErrInvalid)
	case w.Every == 0 && strings.TrimSpace(w.Cron) == "":
		return fmt.Errorf("%w: a schedule needs a cron expression or an interval", api.ErrInvalid)
	case w.Every > 0 && w.Timezone != "":
		return fmt.Errorf("%w: an interval has no time zone", api.ErrInvalid)
	case w.Every > 366*24*3600:
		return fmt.Errorf("%w: an interval is at most a year", api.ErrInvalid)
	}
	if _, err := w.next(time.Now()); err != nil {
		return fmt.Errorf("%w: %v", api.ErrInvalid, err)
	}
	switch missed {
	case MissedSkip, MissedOnce, MissedAll:
	default:
		return fmt.Errorf("%w: missed is skip, once or all, not %q", api.ErrInvalid, missed)
	}
	if j.Kind == "" {
		return fmt.Errorf("%w: a schedule's job has a kind", api.ErrInvalid)
	}
	if !KindOf(namespace, j.Kind) {
		return fmt.Errorf("%w: %s's schedules start jobs of its own kinds, %s.*, not %s", api.ErrDenied, namespace, namespace, j.Kind)
	}
	if j.MaxAttempts < 0 || j.MaxAttempts > 100 {
		return fmt.Errorf("%w: a job has from 1 to 100 attempts", api.ErrInvalid)
	}
	return nil
}

func checkName(name string) error {
	if name == "" || len(name) > 128 || strings.TrimSpace(name) != name {
		return fmt.Errorf("%w: a schedule's name is 1 to 128 characters without spaces around", api.ErrInvalid)
	}
	return nil
}

const cols = `id, namespace, name, kind, params, coalesce(subject, ''), coalesce(max_attempts, 0), coalesce(cron, ''), coalesce(interval_secs, 0),
	timezone, missed, enabled, declared, created_by, next_run_at, last_run_at, last_job_id, created_at, updated_at`

func scan(row pgx.Row) (Schedule, error) {
	var x Schedule
	var params []byte
	var every int64
	var tz string
	var max int32
	err := row.Scan(&x.ID, &x.Namespace, &x.Name, &x.Job.Kind, &params, &x.Job.Subject, &max, &x.When.Cron, &every,
		&tz, &x.Missed, &x.Enabled, &x.Declared, &x.CreatedBy, &x.NextAt, &x.LastAt, &x.LastJob, &x.CreatedAt, &x.UpdatedAt)
	if err != nil {
		return x, err
	}
	x.When.Every = uint64(every)
	x.Job.MaxAttempts = int(max)
	if x.When.Cron != "" && tz != "UTC" {
		x.When.Timezone = tz
	}
	x.Job.Params = api.Values{}
	if len(params) > 0 {
		if err := json.Unmarshal(params, &x.Job.Params); err != nil {
			return x, err
		}
		x.Job.Params = jsonValues(x.Job.Params)
	}
	return x, nil
}

// jsonValues turns JSON's numbers into int64 where they are whole.
func jsonValues(m api.Values) api.Values {
	for k, v := range m {
		m[k] = jsonValue(v)
	}
	return m
}

func jsonValue(v any) any {
	switch x := v.(type) {
	case float64:
		if x == float64(int64(x)) && x > -1<<53 && x < 1<<53 {
			return int64(x)
		}
	case []any:
		for i := range x {
			x[i] = jsonValue(x[i])
		}
	case map[string]any:
		return map[string]any(jsonValues(x))
	}
	return v
}

func paramsJSON(p api.Values) ([]byte, error) {
	if p == nil {
		p = api.Values{}
	}
	b, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("%w: a schedule's params are plain values: %v", api.ErrInvalid, err)
	}
	if len(b) > 64<<10 {
		return nil, fmt.Errorf("%w: a schedule's params are at most 64 KiB", api.ErrInvalid)
	}
	return b, nil
}

func nullable[T comparable](v T) any {
	var zero T
	if v == zero {
		return nil
	}
	return v
}

// Create makes a schedule in a namespace ("" is rookery's, which may start
// any kind), made by a principal.
func (s *Schedules) Create(ctx context.Context, namespace, by string, n New) (Schedule, error) {
	return s.create(ctx, namespace, by, n, false)
}

func (s *Schedules) create(ctx context.Context, namespace, by string, n New, declared bool) (Schedule, error) {
	if n.Missed == "" {
		n.Missed = MissedSkip
	}
	if err := checkName(n.Name); err != nil {
		return Schedule{}, err
	}
	if err := check(namespace, n.When, n.Missed, n.Job); err != nil {
		return Schedule{}, err
	}
	ns := namespace
	if ns == "" {
		ns = "rookery"
	}
	params, err := paramsJSON(n.Job.Params)
	if err != nil {
		return Schedule{}, err
	}
	enabled := n.Enabled == nil || *n.Enabled
	now := s.o.Now()
	next, _ := n.When.next(now)
	var count int
	if err := dbtx.On(ctx, s.o.Pool).QueryRow(ctx, "SELECT count(*) FROM rookery.schedules WHERE namespace = $1", ns).Scan(&count); err != nil {
		return Schedule{}, err
	}
	if count >= MaxPerNamespace {
		return Schedule{}, fmt.Errorf("%w: a namespace has at most %d schedules", api.ErrInvalid, MaxPerNamespace)
	}
	tz := n.When.Timezone
	if tz == "" {
		tz = "UTC"
	}
	x, err := scan(dbtx.On(ctx, s.o.Pool).QueryRow(ctx, `INSERT INTO rookery.schedules (id, namespace, name, kind, params, subject, max_attempts, cron,
		interval_secs, timezone, missed, enabled, declared, created_by, next_run_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15) RETURNING `+cols,
		ids.New(), ns, n.Name, n.Job.Kind, params, nullable(n.Job.Subject), nullable(n.Job.MaxAttempts), nullable(n.When.Cron),
		nullable(int64(n.When.Every)), tz, n.Missed, enabled, declared, by, next))
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return Schedule{}, fmt.Errorf("%w: %s has a schedule %s", api.ErrExists, ns, n.Name)
	}
	if err != nil {
		return Schedule{}, err
	}
	s.poke()
	return x, nil
}

// Get is a schedule of a namespace ("" any).
func (s *Schedules) Get(ctx context.Context, namespace string, id [16]byte) (Schedule, error) {
	x, err := scan(dbtx.On(ctx, s.o.Pool).QueryRow(ctx, "SELECT "+cols+" FROM rookery.schedules WHERE id = $1", id))
	if errors.Is(err, pgx.ErrNoRows) || err == nil && namespace != "" && x.Namespace != namespace {
		return Schedule{}, fmt.Errorf("%w: no schedule %x", api.ErrNotFound, id)
	}
	return x, err
}

// List is the schedules of a namespace, or all of them for "", by name.
func (s *Schedules) List(ctx context.Context, namespace string) ([]Schedule, error) {
	rows, err := dbtx.On(ctx, s.o.Pool).Query(ctx, "SELECT "+cols+" FROM rookery.schedules WHERE $1 = '' OR namespace = $1 ORDER BY namespace, name", namespace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Schedule{}
	for rows.Next() {
		x, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// Update changes a schedule of a namespace ("" any). A schedule enabled
// again, or given a new when, fires next from now.
func (s *Schedules) Update(ctx context.Context, namespace string, id [16]byte, c Changes) (Schedule, error) {
	x, err := s.Get(ctx, namespace, id)
	if err != nil {
		return Schedule{}, err
	}
	resched := false
	if c.When != nil {
		x.When, resched = *c.When, true
	}
	if c.Missed != nil {
		x.Missed = *c.Missed
	}
	if c.Job != nil {
		x.Job = *c.Job
	}
	if c.Enabled != nil {
		if *c.Enabled && !x.Enabled {
			resched = true
		}
		x.Enabled = *c.Enabled
	}
	if err := check(namespace, x.When, x.Missed, x.Job); err != nil {
		return Schedule{}, err
	}
	params, err := paramsJSON(x.Job.Params)
	if err != nil {
		return Schedule{}, err
	}
	next := x.NextAt
	if resched || next == nil {
		n, _ := x.When.next(s.o.Now())
		next = &n
	}
	tz := x.When.Timezone
	if tz == "" {
		tz = "UTC"
	}
	x, err = scan(dbtx.On(ctx, s.o.Pool).QueryRow(ctx, `UPDATE rookery.schedules SET kind = $2, params = $3, subject = $4, max_attempts = $5, cron = $6,
		interval_secs = $7, timezone = $8, missed = $9, enabled = $10, next_run_at = $11, updated_at = now() WHERE id = $1 RETURNING `+cols,
		id, x.Job.Kind, params, nullable(x.Job.Subject), nullable(x.Job.MaxAttempts), nullable(x.When.Cron), nullable(int64(x.When.Every)), tz,
		x.Missed, x.Enabled, *next))
	if errors.Is(err, pgx.ErrNoRows) {
		return Schedule{}, fmt.Errorf("%w: no schedule %x", api.ErrNotFound, id)
	}
	s.poke()
	return x, err
}

// Remove removes a schedule of a namespace ("" any); jobs it started go
// on. Removing one that is not there is no error.
func (s *Schedules) Remove(ctx context.Context, namespace string, id [16]byte) error {
	_, err := dbtx.On(ctx, s.o.Pool).Exec(ctx, "DELETE FROM rookery.schedules WHERE id = $1 AND ($2 = '' OR namespace = $2)", id, namespace)
	return err
}

// Fire starts a schedule's job now, out of turn, whether or not it is
// enabled or its last job is open.
func (s *Schedules) Fire(ctx context.Context, namespace string, id [16]byte) (api.Job, error) {
	x, err := s.Get(ctx, namespace, id)
	if err != nil {
		return api.Job{}, err
	}
	j, err := s.enqueue(ctx, x, "")
	if err != nil {
		return api.Job{}, err
	}
	_, err = dbtx.On(ctx, s.o.Pool).Exec(ctx, "UPDATE rookery.schedules SET last_run_at = now(), last_job_id = $2 WHERE id = $1", id, j.ID)
	return j, err
}

// enqueue starts a schedule's job; a key makes enqueueing the same firing
// again (a leader that changed mid-way) start no second job.
func (s *Schedules) enqueue(ctx context.Context, x Schedule, key string) (api.Job, error) {
	p := api.Values{}
	for k, v := range x.Job.Params {
		p[k] = v
	}
	nj := api.NewJob{Kind: x.Job.Kind, Subject: x.Job.Subject, Params: p, MaxAttempts: x.Job.MaxAttempts, CreatedBy: x.CreatedBy}
	if key != "" {
		nj.IdempotencyKey = key
	}
	return s.o.Platform.Jobs().Enqueue(ctx, nj)
}

// Run fires schedules until ctx ends. Only the leader runs it.
func (s *Schedules) Run(ctx context.Context) error {
	for {
		wait, err := s.Tick(ctx)
		if err != nil && ctx.Err() == nil {
			s.o.Log.Warn("cannot fire schedules", "err", err)
			wait = time.Second
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-s.wake:
			t.Stop()
		case <-t.C:
		}
	}
}

// Tick fires the schedules that are due and answers how long until the
// next is.
func (s *Schedules) Tick(ctx context.Context) (time.Duration, error) {
	for {
		n, err := s.tickOnce(ctx)
		if err != nil {
			return 0, err
		}
		if n < 50 {
			break
		}
	}
	var next *time.Time
	if err := dbtx.On(ctx, s.o.Pool).QueryRow(ctx, "SELECT min(next_run_at) FROM rookery.schedules WHERE enabled").Scan(&next); err != nil {
		return 0, err
	}
	wait := s.o.Poll
	if next != nil {
		wait = min(wait, max(time.Until(*next), 10*time.Millisecond))
	}
	return wait, nil
}

// tickOnce fires up to 50 due schedules, each in a transaction that holds
// its row.
func (s *Schedules) tickOnce(ctx context.Context) (int, error) {
	now := s.o.Now()
	rows, err := dbtx.On(ctx, s.o.Pool).Query(ctx, "SELECT id FROM rookery.schedules WHERE enabled AND next_run_at <= $1 ORDER BY next_run_at LIMIT 50", now)
	if err != nil {
		return 0, err
	}
	due, err := pgx.CollectRows(rows, pgx.RowTo[[16]byte])
	if err != nil {
		return 0, err
	}
	for _, id := range due {
		if err := s.fireDue(ctx, id, now); err != nil {
			s.o.Log.Warn("cannot fire a schedule", "id", fmt.Sprintf("%x", id), "err", err)
		}
	}
	return len(due), nil
}

// slots are the firings of a schedule from its next run up to now, the
// oldest first, at most MaxCatchUp+1; and the next one after now.
func slots(x Schedule, now time.Time) ([]time.Time, time.Time, error) {
	var out []time.Time
	t := *x.NextAt
	for !t.After(now) {
		out = append(out, t)
		if len(out) > MaxCatchUp {
			// Too far behind to count: go on from now.
			n, err := x.When.next(now)
			return out, n, err
		}
		n, err := x.When.next(t)
		if err != nil {
			return nil, time.Time{}, err
		}
		t = n
	}
	return out, t, nil
}

func (s *Schedules) fireDue(ctx context.Context, id [16]byte, now time.Time) error {
	return dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		x, err := scan(tx.QueryRow(ctx, "SELECT "+cols+" FROM rookery.schedules WHERE id = $1 AND enabled AND next_run_at <= $2 FOR UPDATE SKIP LOCKED", id, now))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // another took it, or it changed
		}
		if err != nil {
			return err
		}
		due, next, err := slots(x, now)
		if err != nil {
			// A schedule that no longer parses (a time zone gone) stops.
			_, uerr := tx.Exec(ctx, "UPDATE rookery.schedules SET enabled = false, updated_at = now() WHERE id = $1", id)
			return errors.Join(err, uerr)
		}
		var late, onTime []time.Time
		for _, t := range due {
			if now.Sub(t) > Grace {
				late = append(late, t)
			} else {
				onTime = append(onTime, t)
			}
		}
		// The latest firing on time starts a job; all starts one for each
		// before it too, once one for those that were late, skip none.
		var fire []time.Time
		switch x.Missed {
		case MissedAll:
			fire = due
		case MissedOnce:
			if len(late) > 0 {
				fire = append(fire, late[len(late)-1])
			}
		}
		if x.Missed != MissedAll && len(onTime) > 0 {
			fire = append(fire, onTime[len(onTime)-1])
		}
		if len(fire) > MaxCatchUp {
			fire = fire[len(fire)-MaxCatchUp:]
		}
		// A schedule whose last job is open starts none.
		if x.LastJob != nil && len(fire) > 0 {
			j, err := s.o.Platform.Jobs().Get(ctx, *x.LastJob)
			if err == nil && !j.State.Done() {
				s.o.Log.Debug("a schedule's last job is still open", "schedule", x.Name, "namespace", x.Namespace)
				fire = nil
			}
		}
		last := x.LastJob
		var lastAt *time.Time
		for _, t := range fire {
			key := "schedule:" + fmt.Sprintf("%x", x.ID) + ":" + strconv.FormatInt(t.Unix(), 10)
			j, err := s.enqueue(ctx, x, key)
			if err != nil {
				s.o.Log.Warn("a schedule cannot start its job", "schedule", x.Name, "namespace", x.Namespace, "kind", x.Job.Kind, "err", err)
				break
			}
			id := j.ID
			last, lastAt = &id, &now
		}
		if lastAt == nil {
			lastAt = x.LastAt
		}
		_, err = tx.Exec(ctx, "UPDATE rookery.schedules SET next_run_at = $2, last_run_at = $3, last_job_id = $4 WHERE id = $1", id, next, lastAt, last)
		return err
	})
}

// ---- declared schedules

// Declared is a schedule in a plugin's manifest, under
// contributes.schedules.
type Declared struct {
	ID        string     `json:"id"`
	Job       string     `json:"job"`
	Title     string     `json:"title"`
	Cron      string     `json:"cron"`
	EverySecs uint64     `json:"everySecs"`
	Timezone  string     `json:"timezone"`
	Missed    string     `json:"missed"`
	Params    api.Values `json:"params"`
	Enabled   *bool      `json:"enabled"`
}

// DeclaredOf reads the schedules of a manifest.
func DeclaredOf(manifest []byte) ([]Declared, error) {
	var m struct {
		Contributes struct {
			Schedules []Declared `json:"schedules"`
		} `json:"contributes"`
	}
	if len(manifest) == 0 {
		return nil, nil
	}
	if err := json.Unmarshal(manifest, &m); err != nil {
		return nil, fmt.Errorf("%w: the manifest: %v", api.ErrInvalid, err)
	}
	return m.Contributes.Schedules, nil
}

// kindOf is a plugin's kind of job from a declared job name, with or
// without the plugin's prefix.
func kindOf(plugin, job string) string {
	if strings.HasPrefix(job, plugin+".") {
		return job
	}
	return plugin + "." + strings.TrimPrefix(job, plugin+"/")
}

// Declare makes the schedules a plugin's manifest declares, updates those
// it declared before, and removes those it no longer declares. A
// declared schedule's enabled is left as its owner set it after it was
// made.
func (s *Schedules) Declare(ctx context.Context, plugin string, manifest []byte) error {
	ds, err := DeclaredOf(manifest)
	if err != nil {
		return err
	}
	if len(ds) > MaxPerNamespace {
		return fmt.Errorf("%w: a plugin declares at most %d schedules", api.ErrInvalid, MaxPerNamespace)
	}
	have, err := s.List(ctx, plugin)
	if err != nil {
		return err
	}
	byName := map[string]Schedule{}
	for _, x := range have {
		byName[x.Name] = x
	}
	keep := map[string]bool{}
	for _, d := range ds {
		if d.ID == "" {
			return fmt.Errorf("%w: a declared schedule has an id", api.ErrInvalid)
		}
		keep[d.ID] = true
		w := When{Cron: d.Cron, Timezone: d.Timezone, Every: d.EverySecs}
		j := Job{Kind: kindOf(plugin, d.Job), Params: d.Params}
		missed := d.Missed
		if missed == "" {
			missed = MissedSkip
		}
		x, ok := byName[d.ID]
		if !ok {
			if _, err := s.create(ctx, plugin, "plugin:"+plugin, New{Name: d.ID, When: w, Missed: missed, Job: j, Enabled: d.Enabled}, true); err != nil {
				return fmt.Errorf("the schedule %s: %w", d.ID, err)
			}
			continue
		}
		c := Changes{Missed: &missed, Job: &j}
		if x.When != w {
			c.When = &w
		}
		if _, err := s.Update(ctx, plugin, x.ID, c); err != nil {
			return fmt.Errorf("the schedule %s: %w", d.ID, err)
		}
	}
	for _, x := range have {
		if x.Declared && !keep[x.Name] {
			if err := s.Remove(ctx, plugin, x.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// Forget removes a plugin's schedules, declared or not, as when it is
// removed.
func (s *Schedules) Forget(ctx context.Context, plugin string) error {
	_, err := dbtx.On(ctx, s.o.Pool).Exec(ctx, "DELETE FROM rookery.schedules WHERE namespace = $1", plugin)
	return err
}
