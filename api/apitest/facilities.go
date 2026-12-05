package apitest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiviarium/magpie/api"
)

// FacilitiesBacking makes a fresh backend for one test and returns a
// function that opens another handle on it, as a second server process on
// the same database would. Handles' workers should use short leases and
// backoffs (a few hundred milliseconds) so the checks stay fast.
type FacilitiesBacking func(t *testing.T) (open func() api.Facilities)

// RunFacilities runs every check of api.Facilities.
func RunFacilities(t *testing.T, backing FacilitiesBacking) {
	t.Run("Jobs", func(t *testing.T) { t.Parallel(); jobsBasics(t, backing(t)()) })
	t.Run("JobsRun", func(t *testing.T) { t.Parallel(); jobsRun(t, backing(t)()) })
	t.Run("JobsRecover", func(t *testing.T) { t.Parallel(); jobsRecover(t, backing(t)) })
	t.Run("Waiting", func(t *testing.T) { t.Parallel(); waiting(t, backing(t)()) })
	t.Run("Leases", func(t *testing.T) { t.Parallel(); leases(t, backing(t)()) })
	t.Run("Topics", func(t *testing.T) { t.Parallel(); topics(t, backing(t)()) })
	t.Run("DeadLetters", func(t *testing.T) { t.Parallel(); deadLetters(t, backing(t)()) })
	t.Run("Events", func(t *testing.T) { t.Parallel(); eventsCheck(t, backing(t)()) })
	t.Run("Notify", func(t *testing.T) { t.Parallel(); notifyCheck(t, backing(t)()) })
	t.Run("Storage", func(t *testing.T) { t.Parallel(); storage(t, backing(t)()) })
	t.Run("StorageValues", func(t *testing.T) { t.Parallel(); storageValues(t, backing(t)()) })
	t.Run("Secrets", func(t *testing.T) { t.Parallel(); secrets(t, backing(t)()) })
	t.Run("Access", func(t *testing.T) { t.Parallel(); access(t, backing(t)()) })
	t.Run("Audit", func(t *testing.T) { t.Parallel(); audit(t, backing(t)()) })
	t.Run("Users", func(t *testing.T) { t.Parallel(); users(t, backing(t)()) })
}

func is(t *testing.T, err, want error, what string) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: got %v, want %v", what, err, want)
	}
}

// wait polls cond every 10 ms for up to 10 s.
func wait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("not within 10 s: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func jobsBasics(t *testing.T, f api.Facilities) {
	c := ctx(t)
	j := f.Jobs()
	_, err := j.Enqueue(c, api.NewJob{Kind: "bad kind!"})
	is(t, err, api.ErrInvalid, "a bad kind")
	_, err = j.Enqueue(c, api.NewJob{Kind: "x.y", Subject: "nope"})
	is(t, err, api.ErrInvalid, "a bad subject")
	a, err := j.Enqueue(c, api.NewJob{Kind: "x.y", Subject: "host://ab", Params: api.Values{"n": int64(1), "at": time.Unix(5, 0).UTC()}, CreatedBy: "user:a"})
	must(t, err)
	if a.State != api.JobQueued || a.MaxAttempts != 1 || a.Attempt != 0 || a.ID[6]>>4 != 7 || a.CreatedBy != "user:a" {
		t.Fatalf("enqueued: %+v", a)
	}
	got, err := j.Get(c, a.ID)
	must(t, err)
	if got.Params["n"] != int64(1) || !got.Params["at"].(time.Time).Equal(time.Unix(5, 0)) || got.Subject != "host://ab" {
		t.Fatalf("get: %+v", got)
	}
	_, err = j.Get(c, [16]byte{1})
	is(t, err, api.ErrNotFound, "a missing job")
	// The same idempotency key gives the first job.
	k1, err := j.Enqueue(c, api.NewJob{Kind: "x.z", IdempotencyKey: "k"})
	must(t, err)
	k2, err := j.Enqueue(c, api.NewJob{Kind: "x.z", IdempotencyKey: "k"})
	must(t, err)
	if k1.ID != k2.ID {
		t.Fatal("an idempotency key made a second job")
	}
	// Newest first, in pages.
	var seen [][16]byte
	q := api.JobQuery{Limit: 1}
	for {
		p, err := j.List(c, q)
		must(t, err)
		for _, x := range p.Jobs {
			seen = append(seen, x.ID)
		}
		if p.Next == "" {
			break
		}
		q.After = p.Next
	}
	if len(seen) != 2 || seen[0] != k1.ID || seen[1] != a.ID {
		t.Fatalf("pages: %x", seen)
	}
	p, err := j.List(c, api.JobQuery{Subject: "host://ab", CreatedBy: "user:a", States: []api.JobState{api.JobQueued}})
	must(t, err)
	if len(p.Jobs) != 1 || p.Jobs[0].ID != a.ID {
		t.Fatalf("by subject: %+v", p)
	}
	// Cancelling a queued job ends it; retrying it makes a new one.
	_, err = j.Retry(c, a.ID, "user:b")
	is(t, err, api.ErrPrecondition, "retrying a queued job")
	cj, err := j.Cancel(c, a.ID)
	must(t, err)
	if cj.State != api.JobCancelled || !cj.CancelRequested || cj.FinishedAt == nil {
		t.Fatalf("cancelled: %+v", cj)
	}
	r, err := j.Retry(c, a.ID, "user:b")
	must(t, err)
	if r.ID == a.ID || r.State != api.JobQueued || r.Kind != "x.y" || r.Params["n"] != int64(1) || r.CreatedBy != "user:b" {
		t.Fatalf("retried: %+v", r)
	}
	items, err := j.Log(c, a.ID, 0, 0)
	must(t, err)
	if len(items) != 0 {
		t.Fatalf("a log before it ran: %+v", items)
	}
}

// jobsRun: handlers in the process run jobs, log, retry with backoff, and
// stop when cancelled.
func jobsRun(t *testing.T, f api.Facilities) {
	c := ctx(t)
	j := f.Jobs()
	var tries atomic.Int32
	j.Handle("t.flaky", api.JobHandlerFunc(func(ctx context.Context, r api.JobRun) (api.Value, error) {
		must(t, r.Log(ctx, api.LogLine{Text: fmt.Sprintf("try %d", r.Job().Attempt), Fields: api.Values{"a": int64(r.Job().Attempt)}}))
		must(t, r.Progress(ctx, api.Progress{Done: 1, Total: 2, Note: "half"}))
		if tries.Add(1) < 2 {
			return nil, errors.New("not yet")
		}
		return api.Values{"ok": true}, nil
	}), api.HandlerOptions{MaxAttempts: 3})
	j.Handle("t.bad", api.JobHandlerFunc(func(ctx context.Context, r api.JobRun) (api.Value, error) {
		return nil, fmt.Errorf("never: %w", api.ErrInvalid)
	}), api.HandlerOptions{MaxAttempts: 3})
	started := make(chan struct{})
	j.Handle("t.slow", api.JobHandlerFunc(func(ctx context.Context, r api.JobRun) (api.Value, error) {
		close(started)
		<-ctx.Done()
		return "late", nil
	}), api.HandlerOptions{})
	if !j.Handles("t.slow") || j.Handles("t.none") {
		t.Fatal("Handles")
	}
	wctx, stop := context.WithCancel(c)
	done := make(chan struct{})
	go func() { defer close(done); _ = j.Work(wctx) }()
	defer func() { stop(); <-done }()

	flaky, err := j.Enqueue(c, api.NewJob{Kind: "t.flaky"})
	must(t, err)
	if flaky.MaxAttempts != 3 {
		t.Fatalf("the handler's attempts: %d", flaky.MaxAttempts)
	}
	changed := j.Changed(c, flaky.ID)
	var end api.Job
	wait(t, "the flaky job succeeds on its second attempt", func() bool {
		end, err = j.Get(c, flaky.ID)
		return err == nil && end.State.Done()
	})
	select {
	case <-changed:
	default:
		t.Fatal("no change was told")
	}
	if end.State != api.JobSucceeded || end.Attempt != 2 || end.Result.(map[string]any)["ok"] != true || end.Failure != nil ||
		end.LogSize != 2 || end.Progress == nil || end.Progress.Note != "half" || end.FinishedAt == nil {
		t.Fatalf("flaky: %+v", end)
	}
	items, err := j.Log(c, flaky.ID, 1, 0)
	must(t, err)
	if len(items) != 1 || items[0].Seq != 2 || items[0].Text != "try 2" || items[0].Attempt != 2 || items[0].Level != api.LogInfo || items[0].Fields["a"] != int64(2) {
		t.Fatalf("log after 1: %+v", items)
	}

	bad, err := j.Enqueue(c, api.NewJob{Kind: "t.bad"})
	must(t, err)
	wait(t, "the bad job fails at once", func() bool {
		end, err = j.Get(c, bad.ID)
		return err == nil && end.State.Done()
	})
	if end.State != api.JobFailed || end.Attempt != 1 || end.Failure == nil || end.Failure.Code != 3 {
		t.Fatalf("a permanent error is not tried again: %+v", end)
	}

	slow, err := j.Enqueue(c, api.NewJob{Kind: "t.slow"})
	must(t, err)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the slow job did not start")
	}
	if cur, _ := j.Get(c, slow.ID); cur.State != api.JobRunning || cur.StartedAt == nil {
		t.Fatalf("running: %+v", cur)
	}
	_, err = j.Cancel(c, slow.ID)
	must(t, err)
	wait(t, "the slow job ends cancelled", func() bool {
		end, err = j.Get(c, slow.ID)
		return err == nil && end.State.Done()
	})
	if end.State != api.JobCancelled || end.Result != nil {
		t.Fatalf("cancelled: %+v", end)
	}
}

// jobsRecover: an attempt a stopped leader left running is queued again,
// or failed for a kind that runs once.
func jobsRecover(t *testing.T, open func() api.Facilities) {
	c := ctx(t)
	a := open()
	block := api.JobHandlerFunc(func(ctx context.Context, r api.JobRun) (api.Value, error) { <-ctx.Done(); return nil, ctx.Err() })
	a.Jobs().Handle("t.again", block, api.HandlerOptions{MaxAttempts: 2})
	a.Jobs().Handle("t.once", block, api.HandlerOptions{Once: true})
	again, err := a.Jobs().Enqueue(c, api.NewJob{Kind: "t.again"})
	must(t, err)
	once, err := a.Jobs().Enqueue(c, api.NewJob{Kind: "t.once"})
	must(t, err)
	wctx, stop := context.WithCancel(c)
	done := make(chan struct{})
	go func() { defer close(done); _ = a.Jobs().Work(wctx) }()
	wait(t, "both run", func() bool {
		x, _ := a.Jobs().Get(c, again.ID)
		y, _ := a.Jobs().Get(c, once.ID)
		return x.State == api.JobRunning && y.State == api.JobRunning
	})
	stop() // the leader stops: its attempts stay running
	<-done
	if x, _ := a.Jobs().Get(c, again.ID); x.State != api.JobRunning {
		t.Fatalf("a stopped leader ended its attempt: %+v", x)
	}
	b := open()
	ran := make(chan struct{}, 1)
	b.Jobs().Handle("t.again", api.JobHandlerFunc(func(ctx context.Context, r api.JobRun) (api.Value, error) {
		ran <- struct{}{}
		return "done", nil
	}), api.HandlerOptions{MaxAttempts: 2})
	b.Jobs().Handle("t.once", block, api.HandlerOptions{Once: true})
	wctx, stop = context.WithCancel(c)
	done = make(chan struct{})
	go func() { defer close(done); _ = b.Jobs().Work(wctx) }()
	defer func() { stop(); <-done }()
	wait(t, "the new leader recovers both", func() bool {
		x, _ := b.Jobs().Get(c, again.ID)
		y, _ := b.Jobs().Get(c, once.ID)
		return x.State == api.JobSucceeded && y.State == api.JobFailed
	})
	y, _ := b.Jobs().Get(c, once.ID)
	if y.Failure == nil || y.Failure.Reason != "job.interrupted" {
		t.Fatalf("an interrupted once job: %+v", y)
	}
}

// waiting: a job of a kind nobody handles waits, also once its handler
// is gone, and FailQueued fails the queued jobs of a kind prefix only.
func waiting(t *testing.T, f api.Facilities) {
	c := ctx(t)
	j := f.Jobs()
	j.Handle("t.waiting.run", api.JobHandlerFunc(func(context.Context, api.JobRun) (api.Value, error) { return nil, nil }), api.HandlerOptions{})
	j.Unhandle("t.waiting.run")
	if j.Handles("t.waiting.run") {
		t.Fatal("a kind is still handled after Unhandle")
	}
	a, err := j.Enqueue(c, api.NewJob{Kind: "t.waiting.run"})
	must(t, err)
	b, err := j.Enqueue(c, api.NewJob{Kind: "t.waiting.other"})
	must(t, err)
	keep, err := j.Enqueue(c, api.NewJob{Kind: "t.waitingkeep"})
	must(t, err)
	_, err = j.FailQueued(c, "", api.Failure{Code: 9, Message: "x"})
	is(t, err, api.ErrInvalid, "an empty prefix")
	n, err := j.FailQueued(c, "t.waiting.", api.Failure{Code: 9, Message: "the app was removed", Reason: "apps.removed"})
	must(t, err)
	if n != 2 {
		t.Fatalf("failed %d jobs, want 2", n)
	}
	for _, id := range [][16]byte{a.ID, b.ID} {
		x, err := j.Get(c, id)
		must(t, err)
		if x.State != api.JobFailed || x.Failure == nil || x.Failure.Reason != "apps.removed" || x.FinishedAt == nil {
			t.Fatalf("a failed waiting job: %+v", x)
		}
	}
	if x, _ := j.Get(c, keep.ID); x.State != api.JobQueued {
		t.Fatalf("a job of another kind: %+v", x)
	}
}

func leases(t *testing.T, f api.Facilities) {
	c := ctx(t)
	l := f.Leases()
	if got, err := l.Inspect(c, "a"); err != nil || got != nil {
		t.Fatalf("a free lease: %+v %v", got, err)
	}
	_, err := l.Acquire(c, "a", "w1", 0)
	is(t, err, api.ErrInvalid, "no ttl")
	a, err := l.Acquire(c, "a", "w1", time.Minute)
	must(t, err)
	if a.Fence != 1 || a.Holder != "w1" {
		t.Fatalf("acquired: %+v", a)
	}
	again, err := l.Acquire(c, "a", "w1", time.Minute)
	must(t, err)
	if again.Fence != 1 {
		t.Fatalf("the holder acquiring again changes the fence: %+v", again)
	}
	_, err = l.Acquire(c, "a", "w2", time.Minute)
	is(t, err, api.ErrConflict, "a held lease")
	_, err = l.Renew(c, "a", "w1", 2, time.Minute)
	is(t, err, api.ErrConflict, "renewing at another fence")
	_, err = l.Renew(c, "a", "w1", 1, 200*time.Millisecond)
	must(t, err)
	in, err := l.Inspect(c, "a")
	must(t, err)
	if in == nil || in.Holder != "w1" {
		t.Fatalf("inspect: %+v", in)
	}
	wait(t, "the lease lapses", func() bool { x, _ := l.Inspect(c, "a"); return x == nil })
	b, err := l.Acquire(c, "a", "w2", time.Minute)
	must(t, err)
	if b.Fence != 2 {
		t.Fatalf("a lapsed lease taken over keeps its fence: %+v", b)
	}
	_, err = l.Renew(c, "a", "w1", 1, time.Minute)
	is(t, err, api.ErrConflict, "renewing a lease that changed hands")
	must(t, l.Release(c, "a", "w1", 1)) // not held: no error, no effect
	if x, _ := l.Inspect(c, "a"); x == nil {
		t.Fatal("a release by another freed the lease")
	}
	must(t, l.Release(c, "a", "w2", 2))
	if x, _ := l.Inspect(c, "a"); x != nil {
		t.Fatalf("released: %+v", x)
	}
	n, err := l.Acquire(c, "a", "w3", time.Minute)
	must(t, err)
	if n.Fence != 3 {
		t.Fatalf("after a release: %+v", n)
	}
}

func topics(t *testing.T, f api.Facilities) {
	c := ctx(t)
	tp := f.Topics()
	_, _, err := tp.Publish(c, "t", "node:x", nil)
	is(t, err, api.ErrInvalid, "nothing to publish")
	first, last, err := tp.Publish(c, "t", "node:x", []api.Value{"one", int64(2)})
	must(t, err)
	if last != first+1 {
		t.Fatalf("seqs %d %d", first, last)
	}
	must(t, tp.Subscribe(c, "t", "late", false))
	must(t, tp.Subscribe(c, "t", "all", true))
	must(t, tp.Subscribe(c, "t", "all", false)) // exists: unchanged
	if m, _, err := tp.Next(c, "t", "late"); err != nil || m != nil {
		t.Fatalf("a new subscription at the end sees old messages: %+v %v", m, err)
	}
	_, _, err = tp.Next(c, "t", "nobody")
	is(t, err, api.ErrNotFound, "a missing subscription")
	changed := tp.Changed(c, "t")
	_, three, err := tp.Publish(c, "t", "node:x", []api.Value{"three"})
	must(t, err)
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("publishing tells no one")
	}
	m, _, err := tp.Next(c, "t", "all")
	must(t, err)
	if m == nil || m.Seq != first || m.Payload != "one" || m.Attempt != 1 || m.PublishedBy != "node:x" {
		t.Fatalf("first: %+v", m)
	}
	is(t, tp.Ack(c, "t", "all", last), api.ErrNotFound, "acking out of order")
	must(t, tp.Ack(c, "t", "all", first))
	m, _, _ = tp.Next(c, "t", "all")
	if m == nil || m.Seq != last || m.Payload != int64(2) {
		t.Fatalf("second: %+v", m)
	}
	dead, err := tp.Nack(c, "t", "all", last, api.Failure{Code: 14, Message: "busy"}, time.Second) // long enough that the next read comes before it, even on a slow runner
	must(t, err)
	if dead {
		t.Fatal("dead after one nack")
	}
	m, retryAt, err := tp.Next(c, "t", "all")
	must(t, err)
	if m != nil || retryAt.IsZero() {
		t.Fatalf("a nacked message comes again at once: %+v", m)
	}
	wait(t, "the nacked message comes again", func() bool {
		m, _, err = tp.Next(c, "t", "all")
		return err == nil && m != nil
	})
	if m.Seq != last || m.Attempt != 2 {
		t.Fatalf("again: %+v", m)
	}
	must(t, tp.Ack(c, "t", "all", last))
	info, err := tp.Inspect(c, "t")
	must(t, err)
	if info.Head != three || len(info.Subscriptions) != 2 || info.Subscriptions[0].Name != "all" || info.Subscriptions[0].Lag != 1 ||
		info.Subscriptions[1].Lag != 1 || info.Subscriptions[0].Acked != last {
		t.Fatalf("inspect: %+v", info)
	}
	_, err = tp.Inspect(c, "none")
	is(t, err, api.ErrNotFound, "a missing topic")
}

func deadLetters(t *testing.T, f api.Facilities) {
	c := ctx(t)
	tp := f.Topics()
	must(t, tp.Subscribe(c, "d", "s", true))
	first, _, err := tp.Publish(c, "d", "node:x", []api.Value{"poison", "fine"})
	must(t, err)
	for i := 1; i <= api.MaxDeliveries; i++ {
		var m *api.TopicMessage
		wait(t, "a delivery", func() bool { m, _, err = tp.Next(c, "d", "s"); return err == nil && m != nil })
		if m.Seq != first || m.Attempt != i {
			t.Fatalf("delivery %d: %+v", i, m)
		}
		dead, err := tp.Nack(c, "d", "s", first, api.Failure{Code: 3, Message: "bad"}, time.Millisecond)
		must(t, err)
		if dead != (i == api.MaxDeliveries) {
			t.Fatalf("dead after %d: %v", i, dead)
		}
	}
	m, _, _ := tp.Next(c, "d", "s")
	if m == nil || m.Payload != "fine" {
		t.Fatalf("after the dead letter: %+v", m)
	}
	dl, err := tp.DeadLetters(c, api.DeadLetterQuery{Topic: "d"})
	must(t, err)
	if len(dl) != 1 || dl[0].Seq != first || dl[0].Payload != "poison" || dl[0].Attempts != api.MaxDeliveries || dl[0].Failure.Message != "bad" {
		t.Fatalf("dead letters: %+v", dl)
	}
	info, _ := tp.Inspect(c, "d")
	if info.Subscriptions[0].DeadLetters != 1 {
		t.Fatalf("inspect: %+v", info)
	}
	// Retried, it comes before newer messages.
	must(t, tp.Retry(c, "d", "s", first))
	m, _, _ = tp.Next(c, "d", "s")
	if m == nil || m.Seq != first || m.Attempt != api.MaxDeliveries+1 {
		t.Fatalf("a retried dead letter: %+v", m)
	}
	must(t, tp.Ack(c, "d", "s", first))
	if dl, _ := tp.DeadLetters(c, api.DeadLetterQuery{Topic: "d"}); len(dl) != 0 {
		t.Fatalf("an acked retry stays dead: %+v", dl)
	}
	is(t, tp.Retry(c, "d", "s", first), api.ErrNotFound, "retrying a gone dead letter")
	must(t, tp.Discard(c, "d", "s", first))
}

func eventsCheck(t *testing.T, f api.Facilities) {
	c := ctx(t)
	ev := f.Events()
	must(t, func() error { _, err := f.Users().Seen(c, "user:ada"); return err }())
	sctx, cancel := context.WithCancel(c)
	ada := ev.Subscribe(sctx, api.Actor{Principal: "user:ada"}, []string{"notes.*"})
	bob := ev.Subscribe(sctx, api.Actor{Principal: "user:bob"}, []string{"notes.changed"})
	d, _ := ev.Publish(c, api.Event{Name: "notes.changed", Source: "node:x", Payload: "p"})
	if d != 2 {
		t.Fatalf("delivered to %d", d)
	}
	for _, ch := range []<-chan api.Event{ada, bob} {
		select {
		case e := <-ch:
			if e.Name != "notes.changed" || e.Payload != "p" || e.At.IsZero() {
				t.Fatalf("event: %+v", e)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no event")
		}
	}
	d, _ = ev.Publish(c, api.Event{Name: "notes.other", Audience: api.Audience{Principals: []string{"user:bob"}}})
	if d != 0 {
		t.Fatalf("an audience of bob reached %d", d)
	}
	must(t, func() error {
		_, err := f.Access().Grant(c, api.ResourceGrant{Resource: "space://s1", Principal: "user:ada", Level: api.LevelView})
		return err
	}())
	if d, _ = ev.Publish(c, api.Event{Name: "notes.changed", Audience: api.Audience{Space: "space://s1"}}); d != 1 {
		t.Fatalf("a space's audience reached %d", d)
	}
	cancel()
	wait(t, "subscriptions end", func() bool { d, _ := ev.Publish(c, api.Event{Name: "notes.changed"}); return d == 0 })
}

func notifyCheck(t *testing.T, f api.Facilities) {
	c := ctx(t)
	n := f.Notify()
	_, err := n.Send(c, api.Notification{To: "user:ada", Kind: "k", Title: "hi"})
	is(t, err, api.ErrNotFound, "an unknown person")
	_, err = f.Users().Seen(c, "user:ada")
	must(t, err)
	_, err = n.Send(c, api.Notification{To: "user:ada", Kind: "k", Title: " "})
	is(t, err, api.ErrInvalid, "no title")
	wctx, cancel := context.WithCancel(c)
	defer cancel()
	watch := n.Watch(wctx, "user:ada")
	time.Sleep(20 * time.Millisecond)
	a, err := n.Send(c, api.Notification{To: "user:ada", Kind: "k", Title: "one", From: "node:x", Data: api.Values{"x": int64(1)},
		Actions: []api.NotifyAction{{ID: "yes", Label: "Yes"}, {ID: "no", Label: "No"}}})
	must(t, err)
	if a == nil || a.ReadAt != nil || a.Data["x"] != int64(1) {
		t.Fatalf("sent: %+v", a)
	}
	select {
	case w := <-watch:
		if w.ID != a.ID {
			t.Fatalf("watched: %+v", w)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch saw nothing")
	}
	b, err := n.Send(c, api.Notification{To: "user:ada", Kind: "k2", Title: "two"})
	must(t, err)
	page, err := n.List(c, "user:ada", api.NotifyQuery{Limit: 1})
	must(t, err)
	if len(page.Notifications) != 1 || page.Notifications[0].ID != b.ID || page.Unread != 2 || page.Next == "" {
		t.Fatalf("page: %+v", page)
	}
	page, _ = n.List(c, "user:ada", api.NotifyQuery{After: page.Next})
	if len(page.Notifications) != 1 || page.Notifications[0].ID != a.ID || page.Next != "" {
		t.Fatalf("second page: %+v", page)
	}
	_, err = n.Answer(c, "user:ada", a.ID, "maybe")
	is(t, err, api.ErrInvalid, "an answer not offered")
	_, err = n.Answer(c, "user:bob", a.ID, "yes")
	is(t, err, api.ErrNotFound, "another's notification")
	ans, err := n.Answer(c, "user:ada", a.ID, "yes")
	must(t, err)
	if ans.Answer != "yes" || ans.ReadAt == nil {
		t.Fatalf("answered: %+v", ans)
	}
	_, err = n.Answer(c, "user:ada", a.ID, "no")
	is(t, err, api.ErrPrecondition, "answering twice")
	if k, err := n.MarkRead(c, "user:ada", nil); err != nil || k != 1 {
		t.Fatalf("mark all read: %d %v", k, err)
	}
	page, _ = n.List(c, "user:ada", api.NotifyQuery{UnreadOnly: true})
	if len(page.Notifications) != 0 || page.Unread != 0 {
		t.Fatalf("unread: %+v", page)
	}
	must(t, n.SetPreference(c, "user:ada", api.NotifyPreference{Kind: "k", Muted: true, Native: true}))
	muted, err := n.Send(c, api.Notification{To: "user:ada", Kind: "k", Title: "muted"})
	must(t, err)
	if muted != nil {
		t.Fatalf("a muted kind was sent: %+v", muted)
	}
	prefs, err := n.Preferences(c, "user:ada")
	must(t, err)
	if len(prefs) != 1 || !prefs[0].Muted || !prefs[0].Native {
		t.Fatalf("prefs: %+v", prefs)
	}
}

func storage(t *testing.T, f api.Facilities) {
	c := ctx(t)
	s := f.Storage()
	k := api.StorageKey{Namespace: "ns", Scope: api.StorageUser, Owner: "user:ada", Key: "a/1"}
	if e, err := s.Get(c, k); err != nil || e != nil {
		t.Fatalf("missing: %+v %v", e, err)
	}
	_, err := s.Get(c, api.StorageKey{Namespace: "ns", Scope: api.StorageUser, Key: "x"})
	is(t, err, api.ErrInvalid, "a user key with no owner")
	one := uint64(1)
	zero := uint64(0)
	_, err = s.Set(c, k, "x", &one)
	is(t, err, api.ErrConflict, "a revision for a new key")
	r, err := s.Set(c, k, api.Values{"v": int64(1)}, &zero)
	must(t, err)
	if r != 1 {
		t.Fatalf("revision %d", r)
	}
	r, err = s.Set(c, k, api.Values{"v": int64(2)}, nil)
	must(t, err)
	if r != 2 {
		t.Fatalf("revision %d", r)
	}
	e, err := s.Get(c, k)
	must(t, err)
	if e == nil || e.Revision != 2 || e.Value.(map[string]any)["v"] != int64(2) || e.UpdatedAt.IsZero() {
		t.Fatalf("entry: %+v", e)
	}
	other := k
	other.Owner = "user:bob"
	if e, _ := s.Get(c, other); e != nil {
		t.Fatal("another owner's value is the same")
	}
	for _, key := range []string{"a/2", "a/3", "b/1"} {
		kk := k
		kk.Key = key
		_, err := s.Set(c, kk, key, nil)
		must(t, err)
	}
	var keys []string
	l := api.StorageList{Namespace: "ns", Scope: api.StorageUser, Owner: "user:ada", Prefix: "a/", Limit: 2}
	for {
		es, next, err := s.List(c, l)
		must(t, err)
		for _, e := range es {
			keys = append(keys, e.Key)
		}
		if next == "" {
			break
		}
		l.After = next
	}
	if fmt.Sprint(keys) != "[a/1 a/2 a/3]" {
		t.Fatalf("list: %v", keys)
	}
	_, err = s.Delete(c, k, &one)
	is(t, err, api.ErrConflict, "deleting at an old revision")
	ok, err := s.Delete(c, k, nil)
	must(t, err)
	if !ok {
		t.Fatal("delete found nothing")
	}
	if ok, _ := s.Delete(c, k, nil); ok {
		t.Fatal("deleting twice")
	}
	g := api.StorageKey{Namespace: "ns", Scope: api.StorageGlobal, Key: "a/1"}
	if _, err := s.Set(c, g, nil, nil); err != nil {
		t.Fatal(err)
	}
}

// A stored value comes back with its types: whole numbers stay integers,
// bytes, times and UUIDs stay themselves, however deep.
func storageValues(t *testing.T, f api.Facilities) {
	c := ctx(t)
	s := f.Storage()
	k := api.StorageKey{Namespace: "ns", Scope: api.StorageGlobal, Key: "v"}
	at := time.Date(2026, 1, 2, 3, 4, 5, 6000000, time.UTC)
	v := api.Values{"int": int64(3), "float": 2.5, "whole": 4.0, "text": "x", "bytes": []byte{0, 1}, "at": at,
		"id": api.UUID{1}, "none": nil, "list": []any{int64(1), "a", api.Values{"deep": int64(-2)}}, "map": api.Values{"$x": true}}
	_, err := s.Set(c, k, v, nil)
	must(t, err)
	e, err := s.Get(c, k)
	must(t, err)
	got, _ := e.Value.(map[string]any)
	if got["int"] != int64(3) || got["float"] != 2.5 || got["whole"] != 4.0 || got["text"] != "x" || got["id"] != (api.UUID{1}) || got["none"] != nil {
		t.Fatalf("scalars: %#v", got)
	}
	if b, _ := got["bytes"].([]byte); !bytes.Equal(b, []byte{0, 1}) {
		t.Fatalf("bytes: %#v", got["bytes"])
	}
	if tm, _ := got["at"].(time.Time); !tm.Equal(at) {
		t.Fatalf("time: %#v", got["at"])
	}
	l, _ := got["list"].([]any)
	if len(l) != 3 || l[0] != int64(1) || l[2].(map[string]any)["deep"] != int64(-2) {
		t.Fatalf("list: %#v", got["list"])
	}
	if m, _ := got["map"].(map[string]any); m["$x"] != true {
		t.Fatalf("map: %#v", got["map"])
	}
}

func secrets(t *testing.T, f api.Facilities) {
	c := ctx(t)
	s := f.Secrets()
	g := api.SecretKey{Namespace: "notes", Name: "token"}
	ada := api.SecretKey{Namespace: "notes", Name: "token", Owner: "user:ada"}
	_, err := s.Get(c, g)
	is(t, err, api.ErrNotFound, "a missing secret")
	must(t, s.Set(c, g, []byte("global-1"), "node:notes"))
	must(t, s.Set(c, ada, []byte("ada-1"), "user:ada"))
	must(t, s.Set(c, g, []byte("global-2"), "node:notes"))
	must(t, s.Set(c, api.SecretKey{Namespace: "magpie", Name: "token"}, []byte("other"), "node:magpie"))
	for k, want := range map[api.SecretKey]string{g: "global-2", ada: "ada-1"} {
		if v, err := s.Get(c, k); err != nil || string(v) != want {
			t.Fatalf("%+v: %q %v", k, v, err)
		}
	}
	list, err := s.List(c, api.SecretQuery{Namespace: "notes", Owners: []string{"", "user:bo"}})
	must(t, err)
	if len(list) != 1 || !list[0].Key.Global() || list[0].UpdatedBy != "node:notes" || list[0].UpdatedAt.IsZero() {
		t.Fatalf("list: %+v", list)
	}
	if all, _ := s.List(c, api.SecretQuery{}); len(all) != 3 || all[0].Key.Namespace != "magpie" || all[1].Key != g || all[2].Key != ada {
		t.Fatalf("list all: %+v", all)
	}
	must(t, s.Rename(c, ada, "token2", "user:ada"))
	ada2 := api.SecretKey{Namespace: "notes", Name: "token2", Owner: "user:ada"}
	if v, err := s.Get(c, ada2); err != nil || string(v) != "ada-1" {
		t.Fatalf("after a rename: %q %v", v, err)
	}
	is(t, s.Rename(c, ada, "x", "user:ada"), api.ErrNotFound, "renaming a missing one")
	must(t, s.Set(c, ada, []byte("again"), "user:ada"))
	is(t, s.Rename(c, ada, "token2", "user:ada"), api.ErrExists, "renaming onto another")
	is(t, s.Set(c, g, make([]byte, api.MaxSecret+1), "x"), api.ErrInvalid, "too big")
	is(t, s.Set(c, api.SecretKey{Namespace: "notes", Name: "a\nb"}, nil, "x"), api.ErrInvalid, "a bad name")
	is(t, s.Set(c, api.SecretKey{Name: "x"}, nil, "x"), api.ErrInvalid, "no namespace")
	if ok, err := s.Delete(c, g); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, _ := s.Delete(c, g); ok {
		t.Fatal("deleting twice")
	}
	_, err = s.Get(c, g)
	is(t, err, api.ErrNotFound, "after delete")
}

func access(t *testing.T, f api.Facilities) {
	c := ctx(t)
	a := f.Access()
	u := f.Users()
	_, err := u.Seen(c, "user:root") // the first person: an administrator
	must(t, err)
	ada, err := u.Seen(c, "user:ada")
	must(t, err)
	ops, err := u.CreateGroup(c, "ops", "")
	must(t, err)
	must(t, u.AddMember(c, ops.ID, ada.ID))
	_, err = a.Grant(c, api.ResourceGrant{Resource: "host", Principal: "user:ada", Level: api.LevelUse})
	is(t, err, api.ErrInvalid, "a bad resource")
	_, err = a.Grant(c, api.ResourceGrant{Resource: "host://h1", Principal: "ada", Level: api.LevelUse})
	is(t, err, api.ErrInvalid, "a bad principal")
	_, err = a.Grant(c, api.ResourceGrant{Resource: "host://h1", Principal: "user:ada", Level: api.LevelNone})
	is(t, err, api.ErrInvalid, "no level")
	g, err := a.Grant(c, api.ResourceGrant{Resource: "space://s", Principal: "group:ops", Level: api.LevelUse, CreatedBy: "user:root"})
	must(t, err)
	if g.CreatedAt.IsZero() || g.CreatedBy != "user:root" {
		t.Fatalf("grant: %+v", g)
	}
	_, err = a.Grant(c, api.ResourceGrant{Resource: "host://h1", Principal: "*", Level: api.LevelView})
	must(t, err)
	must(t, a.SetParent(c, "host://h1", "space://s"))
	is(t, a.SetParent(c, "space://s", "host://h1"), api.ErrInvalid, "a cycle")
	level := func(p, r string) api.Level {
		l, err := a.Level(c, p, r)
		must(t, err)
		return l
	}
	if level("user:ada", "host://h1") != api.LevelUse || level("user:bob", "host://h1") != api.LevelView ||
		level("user:root", "host://h1") != api.LevelManage || level("node:magpie", "x://y") != api.LevelManage ||
		level("user:ada", "host://h2") != api.LevelNone {
		t.Fatal("levels")
	}
	must(t, a.SetOwner(c, "host://h2", "user:bob"))
	if level("user:bob", "host://h2") != api.LevelManage {
		t.Fatal("the owner manages")
	}
	got, err := a.Filter(c, "user:ada", []string{"host://h2", "host://h1", "space://s"}, api.LevelUse)
	must(t, err)
	if fmt.Sprint(got) != "[host://h1 space://s]" {
		t.Fatalf("filter: %v", got)
	}
	gs, err := a.Grants(c, "host://h1")
	must(t, err)
	if len(gs.Grants) != 1 || gs.Grants[0].Principal != "*" || len(gs.Inherited) != 1 || gs.Inherited[0].Principal != "group:ops" {
		t.Fatalf("grants: %+v", gs)
	}
	if gs, _ := a.Grants(c, "host://h2"); gs.Owner != "user:bob" {
		t.Fatalf("owner: %+v", gs)
	}
	// A node is granted like a person; plugin principals are no more.
	for _, bad := range []string{"plugin:lint", "node:"} {
		_, err = a.Grant(c, api.ResourceGrant{Resource: "host://h1", Principal: bad, Level: api.LevelUse})
		is(t, err, api.ErrInvalid, bad)
	}
	_, err = a.Grant(c, api.ResourceGrant{Resource: "space://s", Principal: "node:lint", Level: api.LevelUse, CreatedBy: "user:root"})
	must(t, err)
	if level("node:lint", "host://h1") != api.LevelUse {
		t.Fatal("a node's grant on a space doesn't reach what is in it")
	}
	if gs, _ := a.Grants(c, "space://s"); len(gs.Grants) != 2 || gs.Grants[1].Principal != "node:lint" {
		t.Fatalf("the space's grants: %+v", gs)
	}
	must(t, a.Revoke(c, "space://s", "node:lint"))
	must(t, a.Revoke(c, "host://h1", "*"))
	is(t, a.Revoke(c, "host://h1", "*"), api.ErrNotFound, "revoking twice")
	// Deleting a group takes its grants away.
	must(t, u.DeleteGroup(c, ops.ID))
	if level("user:ada", "host://h1") != api.LevelNone {
		t.Fatal("a deleted group's grant stays")
	}
	must(t, a.Forget(c, "host://h2"))
	if level("user:bob", "host://h2") != api.LevelNone {
		t.Fatal("a forgotten resource keeps its owner")
	}
}

func audit(t *testing.T, f api.Facilities) {
	c := ctx(t)
	a := f.Audit()
	_, err := a.Record(c, api.AuditEntry{Action: "x"})
	is(t, err, api.ErrInvalid, "no actor")
	changed := a.Changed(c)
	var seqs []uint64
	for i, act := range []string{"hosts.add", "hosts.remove", "jobs.cancel"} {
		e := api.AuditEntry{Actor: "user:ada", Action: act, Subject: fmt.Sprintf("host://%d", i), Details: api.Values{"i": int64(i)}}
		if i == 1 {
			e.Outcome = &api.Failure{Code: 7, Message: "no"}
			e.Via = "node:magpie"
		}
		s, err := a.Record(c, e)
		must(t, err)
		seqs = append(seqs, s)
	}
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("recording tells no one")
	}
	if seqs[1] <= seqs[0] || seqs[2] <= seqs[1] {
		t.Fatalf("seqs %v", seqs)
	}
	h, err := a.Head(c)
	must(t, err)
	if h != seqs[2] {
		t.Fatalf("head %d", h)
	}
	p, err := a.List(c, api.AuditQuery{Actions: []string{"hosts.*"}, Limit: 1})
	must(t, err)
	if len(p.Entries) != 1 || p.Entries[0].Action != "hosts.remove" || p.Next == "" || p.Entries[0].Via != "node:magpie" || p.Entries[0].Outcome == nil {
		t.Fatalf("page: %+v", p)
	}
	p, _ = a.List(c, api.AuditQuery{Actions: []string{"hosts.*"}, After: p.Next})
	if len(p.Entries) != 1 || p.Entries[0].Action != "hosts.add" || p.Entries[0].Details["i"] != int64(0) || p.Next != "" {
		t.Fatalf("second page: %+v", p)
	}
	if p, _ := a.List(c, api.AuditQuery{FailedOnly: true}); len(p.Entries) != 1 {
		t.Fatalf("failed: %+v", p)
	}
	if p, _ := a.List(c, api.AuditQuery{Subject: "host://2"}); len(p.Entries) != 1 || p.Entries[0].Action != "jobs.cancel" {
		t.Fatalf("by subject: %+v", p)
	}
	s, err := a.Since(c, seqs[0], nil, 0)
	must(t, err)
	if len(s) != 2 || s[0].Seq != seqs[1] {
		t.Fatalf("since: %+v", s)
	}
}

func users(t *testing.T, f api.Facilities) {
	c := ctx(t)
	u := f.Users()
	_, err := u.Seen(c, "node:x")
	is(t, err, api.ErrInvalid, "a node is not a person")
	first, err := u.Seen(c, "user:first")
	must(t, err)
	if first.Name != "first" || first.LastSeenAt == nil || len(first.Groups) != 1 {
		t.Fatalf("the first person: %+v", first)
	}
	if ok, _ := u.IsAdmin(c, "user:first"); !ok {
		t.Fatal("the first person is not an administrator")
	}
	second, err := u.Seen(c, "user:second")
	must(t, err)
	if ok, _ := u.IsAdmin(c, "user:second"); ok || len(second.Groups) != 0 {
		t.Fatal("the second person is an administrator")
	}
	again, err := u.Seen(c, "user:first")
	must(t, err)
	if again.ID != first.ID {
		t.Fatal("seen twice makes two people")
	}
	got, err := u.GetByPrincipal(c, "user:second")
	must(t, err)
	if got.ID != second.ID {
		t.Fatal("by principal")
	}
	_, err = u.Get(c, [16]byte{9})
	is(t, err, api.ErrNotFound, "a missing person")
	// The identity provider's profile: on a person seen before, and on
	// one invited who has not signed in.
	named, err := u.Record(c, "user:second", api.Profile{Name: "Second Person", Login: "second@example.com", Email: "second@example.com"})
	must(t, err)
	if named.ID != second.ID || named.Name != "Second Person" || named.Login != "second@example.com" || named.Email != "second@example.com" {
		t.Fatalf("recorded: %+v", named)
	}
	if kept, _ := u.Record(c, "user:second", api.Profile{Name: "Second"}); kept.Name != "Second" || kept.Email != "second@example.com" {
		t.Fatalf("an empty field changed what was there: %+v", kept)
	}
	invited, err := u.Record(c, "user:invited", api.Profile{Name: "Invited", Email: "inv@example.com"})
	must(t, err)
	if invited.LastSeenAt != nil || len(invited.Groups) != 0 {
		t.Fatalf("invited: %+v", invited)
	}
	if seen, _ := u.Seen(c, "user:invited"); seen.ID != invited.ID || seen.Name != "Invited" || seen.LastSeenAt == nil {
		t.Fatalf("the invited person signs in: %+v", seen)
	}
	_, err = u.Record(c, "group:x", api.Profile{})
	is(t, err, api.ErrInvalid, "a group is not a person")
	if r, _ := u.Search(c, "SEC", 0); len(r) != 1 || r[0].ID != second.ID {
		t.Fatalf("search: %+v", r)
	}
	gs, err := u.Groups(c)
	must(t, err)
	if len(gs) != 1 || gs[0].Name != api.AdminsGroup || !gs[0].Builtin || gs[0].Members != 1 || gs[0].Principal != "group:admins" {
		t.Fatalf("groups: %+v", gs)
	}
	admins := gs[0].ID
	is(t, u.DeleteGroup(c, admins), api.ErrPrecondition, "deleting admins")
	is(t, u.RemoveMember(c, admins, first.ID), api.ErrPrecondition, "removing the last administrator")
	_, err = u.SetDisabled(c, first.ID, true)
	is(t, err, api.ErrPrecondition, "disabling the last administrator")
	_, err = u.CreateGroup(c, "Bad Name", "")
	is(t, err, api.ErrInvalid, "a bad group name")
	ops, err := u.CreateGroup(c, "ops", "operators")
	must(t, err)
	_, err = u.CreateGroup(c, "ops", "")
	is(t, err, api.ErrExists, "a second ops")
	must(t, u.AddMember(c, ops.ID, second.ID))
	must(t, u.AddMember(c, ops.ID, second.ID))
	is(t, u.AddMember(c, ops.ID, [16]byte{9}), api.ErrNotFound, "a missing member")
	ps, err := u.PrincipalsOf(c, "user:second")
	must(t, err)
	if fmt.Sprint(ps) != "[user:second * group:ops]" {
		t.Fatalf("principals: %v", ps)
	}
	ms, err := u.Members(c, ops.ID)
	must(t, err)
	if len(ms) != 1 || ms[0].ID != second.ID {
		t.Fatalf("members: %+v", ms)
	}
	must(t, u.AddMember(c, admins, second.ID))
	d, err := u.SetDisabled(c, first.ID, true)
	must(t, err)
	if !d.Disabled {
		t.Fatal("not disabled")
	}
	if ok, _ := u.IsAdmin(c, "user:first"); ok {
		t.Fatal("a disabled administrator is an administrator")
	}
	page, err := u.List(c, api.UserQuery{})
	must(t, err)
	if len(page.Users) != 2 { // second and invited
		t.Fatalf("disabled people are listed: %+v", page)
	}
	page, _ = u.List(c, api.UserQuery{IncludeDisabled: true, Limit: 1})
	if len(page.Users) != 1 || page.Next == "" {
		t.Fatalf("page: %+v", page)
	}
	must(t, u.RemoveMember(c, ops.ID, second.ID))
	must(t, u.DeleteGroup(c, ops.ID))
	// Someone recorded before they sign in keeps their record: asking
	// again changes nothing, and their first sign-in finds it.
	_, err = u.Ensure(c, "group:ops", api.Profile{})
	is(t, err, api.ErrInvalid, "a group is not a person")
	pat, err := u.Ensure(c, "user:pat@idp.example", api.Profile{Name: "Pat Example", Email: "pat@example.test"})
	must(t, err)
	if pat.Name != "Pat Example" || pat.Email != "pat@example.test" || pat.LastSeenAt != nil {
		t.Fatalf("ensured: %+v", pat)
	}
	if again, err := u.Ensure(c, "user:pat@idp.example", api.Profile{Name: "Someone Else"}); err != nil || again.ID != pat.ID || again.Name != "Pat Example" {
		t.Fatalf("ensured again: %+v %v", again, err)
	}
	if seen, err := u.Seen(c, "user:pat@idp.example"); err != nil || seen.ID != pat.ID {
		t.Fatalf("first sign-in: %+v %v", seen, err)
	}
}
