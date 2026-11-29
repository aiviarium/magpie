package schedules_test

import (
	"context"
	"crypto/rand"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/pgtest"
	"github.com/aiviarium/rookery/platform/schedules"
	"github.com/aiviarium/rookery/platform/seal"
	"github.com/aiviarium/rookery/platform/store"
)

func TestCron(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("no time zone data")
	}
	kolkata, _ := time.LoadLocation("Asia/Kolkata")
	at := func(s string, loc *time.Location) time.Time {
		x, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	for _, c := range []struct {
		expr, from, want string
		loc              *time.Location
	}{
		{"*/15 * * * *", "2026-03-01 10:07", "2026-03-01 10:15", time.UTC},
		{"0 9 * * mon-fri", "2026-11-27 09:00", "2026-11-30 09:00", time.UTC}, // Friday to Monday
		{"30 2 * * *", "2026-03-08 01:00", "2026-03-09 02:30", ny},            // 2:30 does not exist on the 8th
		{"0 0 1 * *", "2026-01-31 12:00", "2026-02-01 00:00", time.UTC},
		{"0 12 13 * 5", "2026-11-01 00:00", "2026-11-06 12:00", time.UTC}, // the 13th or a Friday
		{"@yearly", "2026-06-01 00:00", "2027-01-01 00:00", time.UTC},
		{"0 0 29 2 *", "2026-03-01 00:00", "2028-02-29 00:00", time.UTC},
		{"5 * * * 7", "2026-11-28 23:59", "2026-11-29 00:05", time.UTC}, // 7 is Sunday
		{"0 10 * jan,jul *", "2026-02-01 00:00", "2026-07-01 10:00", time.UTC},
		{"0 * * * *", "2026-11-29 10:40", "2026-11-29 11:00", kolkata},
		{"1-10/3 * * * *", "2026-11-29 10:05", "2026-11-29 10:07", time.UTC},
	} {
		cr, err := schedules.ParseCron(c.expr)
		if err != nil {
			t.Fatalf("%s: %v", c.expr, err)
		}
		got := cr.Next(at(c.from, c.loc), c.loc)
		if want := at(c.want, c.loc); !got.Equal(want) {
			t.Errorf("%s after %s: %s, want %s", c.expr, c.from, got.In(c.loc), want)
		}
	}
	if cr, _ := schedules.ParseCron("0 0 30 2 *"); !cr.Next(time.Now(), time.UTC).IsZero() {
		t.Error("30 February matched")
	}
	for _, bad := range []string{"", "* * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *", "* * * * 8", "5-1 * * * *", "*/0 * * * *", "x * * * *"} {
		if _, err := schedules.ParseCron(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.now = c.now.Add(d); c.mu.Unlock() }

func open(t *testing.T) (context.Context, *store.Store, *schedules.Schedules, *clock) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	kb := make([]byte, 32)
	_, _ = rand.Read(kb)
	key, _ := seal.NewKey(kb)
	st, err := store.Open(ctx, store.Options{URL: pgtest.URL(t), Key: key})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	c := &clock{now: time.Date(2026, 11, 29, 10, 0, 30, 0, time.UTC)}
	s, err := schedules.Open(schedules.Options{Pool: st.Pool(), Platform: st, Now: c.Now})
	if err != nil {
		t.Fatal(err)
	}
	return ctx, st, s, c
}

func jobs(t *testing.T, ctx context.Context, st *store.Store, kind string) []api.Job {
	t.Helper()
	p, err := st.Jobs().List(ctx, api.JobQuery{Kinds: []string{kind}, Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	return p.Jobs
}

func finish(t *testing.T, ctx context.Context, st *store.Store, kind string) {
	t.Helper()
	for _, j := range jobs(t, ctx, st, kind) {
		if !j.State.Done() {
			if _, err := st.Jobs().Cancel(ctx, j.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestSchedules(t *testing.T) {
	ctx, st, s, c := open(t)
	if _, err := s.Create(ctx, "notes", "plugin:notes", schedules.New{Name: "x", When: schedules.When{Every: 60}, Job: schedules.Job{Kind: "tasks.run"}}); !errors.Is(err, api.ErrDenied) {
		t.Fatalf("another's kind: %v", err)
	}
	for _, w := range []schedules.When{{}, {Cron: "* * * *"}, {Cron: "* * * * *", Every: 5}, {Cron: "0 * * * *", Timezone: "Mars/Olympus"}} {
		if _, err := s.Create(ctx, "notes", "plugin:notes", schedules.New{Name: "x", When: w, Job: schedules.Job{Kind: "notes.sync"}}); !errors.Is(err, api.ErrInvalid) {
			t.Fatalf("%+v: %v", w, err)
		}
	}
	minute, err := s.Create(ctx, "notes", "user:ann", schedules.New{Name: "minutely", When: schedules.When{Cron: "* * * * *", Timezone: "Europe/Berlin"},
		Job: schedules.Job{Kind: "notes.sync", Params: api.Values{"n": int64(3)}, Subject: "notes://all"}})
	if err != nil {
		t.Fatal(err)
	}
	if minute.NextAt == nil || !minute.NextAt.Equal(time.Date(2026, 11, 29, 10, 1, 0, 0, time.UTC)) || minute.Missed != "skip" || !minute.Enabled {
		t.Fatalf("made %+v", minute)
	}
	if _, err := s.Create(ctx, "notes", "user:ann", schedules.New{Name: "minutely", When: schedules.When{Every: 5}, Job: schedules.Job{Kind: "notes.sync"}}); !errors.Is(err, api.ErrExists) {
		t.Fatalf("twice: %v", err)
	}
	if _, err := s.Get(ctx, "tasks", minute.ID); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("another's: %v", err)
	}

	// Nothing is due yet.
	if _, err := s.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(jobs(t, ctx, st, "notes.sync")); n != 0 {
		t.Fatalf("%d jobs early", n)
	}
	// On time: one job, as ann, with the params.
	c.add(time.Minute)
	if _, err := s.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	js := jobs(t, ctx, st, "notes.sync")
	if len(js) != 1 || js[0].CreatedBy != "user:ann" || js[0].Subject != "notes://all" || js[0].Params["n"] != int64(3) {
		t.Fatalf("jobs %+v", js)
	}
	// While that job is open the next firing starts none.
	c.add(time.Minute)
	_, _ = s.Tick(ctx)
	if n := len(jobs(t, ctx, st, "notes.sync")); n != 1 {
		t.Fatalf("%d jobs while one is open", n)
	}
	finish(t, ctx, st, "notes.sync")

	// Down for ten minutes: skip drops the missed firings.
	c.add(10 * time.Minute)
	_, _ = s.Tick(ctx)
	if n := len(jobs(t, ctx, st, "notes.sync")); n != 2 {
		t.Fatalf("skip: %d jobs", n)
	}
	finish(t, ctx, st, "notes.sync")
	once := "once"
	if _, err := s.Update(ctx, "notes", minute.ID, schedules.Changes{Missed: &once}); err != nil {
		t.Fatal(err)
	}
	c.add(10 * time.Minute)
	_, _ = s.Tick(ctx)
	// once: one for the missed, and one for the latest on time.
	if n := len(jobs(t, ctx, st, "notes.sync")); n != 4 {
		t.Fatalf("once: %d jobs", n)
	}
	finish(t, ctx, st, "notes.sync")
	before := len(jobs(t, ctx, st, "notes.sync"))
	all := "all"
	if _, err := s.Update(ctx, "notes", minute.ID, schedules.Changes{Missed: &all}); err != nil {
		t.Fatal(err)
	}
	c.add(5 * time.Minute)
	_, _ = s.Tick(ctx)
	if n := len(jobs(t, ctx, st, "notes.sync")) - before; n != 5 {
		t.Fatalf("all: %d jobs", n)
	}
	finish(t, ctx, st, "notes.sync")
	// Ticking twice for the same firing starts no second job.
	_, _ = s.Tick(ctx)
	_, _ = s.Tick(ctx)
	if n := len(jobs(t, ctx, st, "notes.sync")) - before; n != 5 {
		t.Fatalf("again: %d jobs", n)
	}

	// Disabled schedules do not fire; enabling one fires next from now.
	off := false
	if _, err := s.Update(ctx, "notes", minute.ID, schedules.Changes{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	c.add(time.Hour)
	_, _ = s.Tick(ctx)
	if n := len(jobs(t, ctx, st, "notes.sync")) - before; n != 5 {
		t.Fatalf("disabled: %d jobs", n)
	}
	on := true
	x, err := s.Update(ctx, "notes", minute.ID, schedules.Changes{Enabled: &on})
	if err != nil || x.NextAt == nil || !x.NextAt.After(c.Now()) || x.NextAt.Sub(c.Now()) > time.Minute {
		t.Fatalf("enabled: %+v %v", x, err)
	}

	// Fire now, whatever its state.
	j, err := s.Fire(ctx, "notes", minute.ID)
	if err != nil || j.Kind != "notes.sync" {
		t.Fatalf("fire: %+v %v", j, err)
	}
	if _, err := s.Fire(ctx, "tasks", minute.ID); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("fire another's: %v", err)
	}

	// Every N seconds.
	every, err := s.Create(ctx, "", "user:ada", schedules.New{Name: "tick", When: schedules.When{Every: 30}, Job: schedules.Job{Kind: "apply"}})
	if err != nil || every.Namespace != "rookery" {
		t.Fatalf("every: %+v %v", every, err)
	}
	c.add(31 * time.Second)
	_, _ = s.Tick(ctx)
	if n := len(jobs(t, ctx, st, "apply")); n != 1 {
		t.Fatalf("every: %d jobs", n)
	}
	l, _ := s.List(ctx, "")
	if len(l) != 2 {
		t.Fatalf("list: %d", len(l))
	}
	l, _ = s.List(ctx, "notes")
	if len(l) != 1 {
		t.Fatalf("list notes: %d", len(l))
	}
	if err := s.Remove(ctx, "notes", every.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, "", every.ID); err != nil {
		t.Fatal("another namespace removed it")
	}
	if err := s.Remove(ctx, "", every.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, "", every.ID); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("removed: %v", err)
	}
}

func TestDeclare(t *testing.T) {
	ctx, _, s, _ := open(t)
	m := []byte(`{"contributes":{"schedules":[
		{"id":"nightly","job":"sync","cron":"0 3 * * *","timezone":"Europe/Paris","missed":"once","params":{"full":true}},
		{"id":"often","job":"notes.poll","everySecs":60,"enabled":false}]}}`)
	if err := s.Declare(ctx, "notes", m); err != nil {
		t.Fatal(err)
	}
	l, _ := s.List(ctx, "notes")
	if len(l) != 2 || l[0].Name != "nightly" || l[0].Job.Kind != "notes.sync" || l[0].When.Timezone != "Europe/Paris" || l[0].Missed != "once" ||
		l[0].Job.Params["full"] != true || !l[0].Declared || l[0].CreatedBy != "plugin:notes" || l[1].Enabled {
		t.Fatalf("declared %+v", l)
	}
	user, err := s.Create(ctx, "notes", "user:ann", schedules.New{Name: "mine", When: schedules.When{Every: 600}, Job: schedules.Job{Kind: "notes.sync"}})
	if err != nil {
		t.Fatal(err)
	}
	// Declared again with one gone and one changed: the made one stays.
	if err := s.Declare(ctx, "notes", []byte(`{"contributes":{"schedules":[{"id":"nightly","job":"sync","cron":"0 4 * * *"}]}}`)); err != nil {
		t.Fatal(err)
	}
	l, _ = s.List(ctx, "notes")
	if len(l) != 2 || l[0].Name != "mine" || l[1].Name != "nightly" || l[1].When.Cron != "0 4 * * *" || l[1].When.Timezone != "" || l[1].Missed != "skip" {
		t.Fatalf("declared again %+v", l)
	}
	if err := s.Declare(ctx, "notes", []byte(`{"contributes":{"schedules":[{"id":"bad","job":"sync","cron":"nope"}]}}`)); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("a bad one: %v", err)
	}
	if err := s.Forget(ctx, "notes"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, "", user.ID); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("forgotten: %v", err)
	}
}

func TestRun(t *testing.T) {
	ctx, st, _, _ := open(t)
	s, err := schedules.Open(schedules.Options{Pool: st.Pool(), Platform: st, Poll: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	run, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- s.Run(run) }()
	if _, err := s.Create(ctx, "notes", "plugin:notes", schedules.New{Name: "fast", When: schedules.When{Every: 1}, Job: schedules.Job{Kind: "notes.fast"}}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(jobs(t, ctx, st, "notes.fast")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("Run fired nothing")
		}
		time.Sleep(50 * time.Millisecond)
	}
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}
