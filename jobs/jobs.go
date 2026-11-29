// Package jobs is the platform's job system on top of a Queue, the
// records a store keeps: enqueueing with the handlers' attempts, retries
// as new jobs, the leader's worker that claims and runs the handlers in
// this process, and the take-and-report protocol of outside workers.
// The store on Postgres and the in-memory fake give it their Queue, so
// both behave alike.
//
// A handler's attempt holds a claim, renewed at a third of its lease. A
// failed attempt runs again after a wait that doubles, while attempts are
// left, unless its error is permanent (codes.Permanent). A kind marked
// Once gets one attempt, and an attempt a stopped leader left running
// fails as interrupted. Cancelling a running job cancels its handler's
// context; the job ends cancelled whatever the handler returns.
package jobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/codes"
)

// Queue is what a store keeps for jobs. Every method that names a fence
// fails with api.ErrConflict once the claim it names is gone.
type Queue interface {
	// Insert adds a queued job; with an idempotency key a job of the same
	// kind and key is returned instead.
	Insert(ctx context.Context, j api.NewJob) (api.Job, error)
	Get(ctx context.Context, id [16]byte) (api.Job, error)
	List(ctx context.Context, q api.JobQuery) (api.JobPage, error)
	// Cancel ends a queued job, and marks a running one cancel-requested.
	Cancel(ctx context.Context, id [16]byte) (api.Job, error)
	Log(ctx context.Context, id [16]byte, after uint64, limit int) ([]api.LogItem, error)
	// Claim takes the oldest ready job of the kinds for a worker.
	Claim(ctx context.Context, kinds []string, worker string, lease time.Duration) (*api.Claimed, error)
	// Heartbeat renews a claim and says whether a cancel was asked for.
	Heartbeat(ctx context.Context, id [16]byte, fence uint64, lease time.Duration) (api.Reported, error)
	Append(ctx context.Context, id [16]byte, fence uint64, lines []api.LogLine) error
	SetProgress(ctx context.Context, id [16]byte, fence uint64, p api.Progress) error
	// Finish ends an attempt: succeeded with result, or failed. A failed
	// one is queued again after retryIn while attempts are left, unless
	// retryIn is negative. A job a cancel was asked for ends cancelled.
	Finish(ctx context.Context, id [16]byte, fence uint64, result api.Value, failure *api.Failure, retryIn time.Duration) (api.Job, error)
	// Recover ends the running attempts of kinds claimed by any worker
	// but those whose name starts with keep: a job of a kind in once, or
	// without attempts left, fails with why; another is queued again.
	Recover(ctx context.Context, kinds, once []string, keep string, why api.Failure) ([]api.Job, error)
	// Reclaim does the same for every running attempt whose claim ran
	// out, but the jobs in except.
	Reclaim(ctx context.Context, once []string, except [][16]byte, why api.Failure) ([]api.Job, error)
	// NextReady is when the next queued job of the kinds may run.
	NextReady(ctx context.Context, kinds []string) (time.Time, bool, error)
	// Changed is told when a job changes; Queued when a job may be ready.
	Changed(ctx context.Context, id [16]byte) <-chan struct{}
	Queued(ctx context.Context) <-chan struct{}
}

// Options tune the worker.
type Options struct {
	Concurrency int           // jobs run at once (default 8)
	Backoff     time.Duration // the first wait before an attempt runs again (default 5 s)
	Lease       time.Duration // how long a claim lasts unrenewed (default 30 s)
	Log         *slog.Logger
}

// Jobs implements api.Jobs on a Queue.
type Jobs struct {
	q Queue
	o Options

	mu       sync.Mutex
	handlers map[string]handler
	wake     chan struct{}
}

type handler struct {
	h api.JobHandler
	o api.HandlerOptions
}

var _ api.Jobs = (*Jobs)(nil)

// New makes the job system on a queue.
func New(q Queue, o Options) *Jobs {
	if o.Concurrency <= 0 {
		o.Concurrency = 8
	}
	if o.Backoff <= 0 {
		o.Backoff = 5 * time.Second
	}
	if o.Lease <= 0 {
		o.Lease = 30 * time.Second
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Jobs{q: q, o: o, handlers: map[string]handler{}, wake: make(chan struct{}, 1)}
}

// MaxAttempts bounds a job's attempts.
const MaxAttempts = 100

// CheckKind checks a job's kind: dotted names of lowercase letters,
// digits, - and _, up to 200 bytes.
func CheckKind(kind string) error {
	if kind == "" || len(kind) > 200 {
		return fmt.Errorf("a job's kind is 1 to 200 bytes: %w", api.ErrInvalid)
	}
	for _, part := range strings.Split(kind, ".") {
		if part == "" {
			return fmt.Errorf("job kind %q has an empty part: %w", kind, api.ErrInvalid)
		}
		for _, r := range part {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r >= 'A' && r <= 'Z') {
				return fmt.Errorf("job kind %q: use letters, digits, -, _ and dots: %w", kind, api.ErrInvalid)
			}
		}
	}
	return nil
}

func (j *Jobs) handler(kind string) (handler, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	h, ok := j.handlers[kind]
	return h, ok
}

// Enqueue implements api.Jobs.
func (j *Jobs) Enqueue(ctx context.Context, n api.NewJob) (api.Job, error) {
	if err := CheckKind(n.Kind); err != nil {
		return api.Job{}, err
	}
	if n.Subject != "" {
		if err := CheckResource(n.Subject); err != nil {
			return api.Job{}, err
		}
	}
	if n.MaxAttempts == 0 {
		n.MaxAttempts = 1
		if h, ok := j.handler(n.Kind); ok {
			n.MaxAttempts = attempts(h.o)
		}
	} else if h, ok := j.handler(n.Kind); ok && h.o.Once {
		n.MaxAttempts = 1
	}
	if n.MaxAttempts < 1 || n.MaxAttempts > MaxAttempts {
		return api.Job{}, fmt.Errorf("a job gets 1 to %d attempts: %w", MaxAttempts, api.ErrInvalid)
	}
	if n.CreatedBy == "" {
		n.CreatedBy = api.System.Principal
	}
	return j.q.Insert(ctx, n)
}

func attempts(o api.HandlerOptions) int {
	switch {
	case o.Once:
		return 1
	case o.MaxAttempts > 0:
		return min(o.MaxAttempts, MaxAttempts)
	}
	return 3
}

// CheckResource checks a resource URI such as host://<hex>.
func CheckResource(r string) error {
	scheme, rest, ok := strings.Cut(r, "://")
	if !ok || scheme == "" || rest == "" || len(r) > 500 {
		return fmt.Errorf("%q is not a resource such as host://<id>: %w", r, api.ErrInvalid)
	}
	for _, c := range scheme {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.') {
			return fmt.Errorf("%q is not a resource such as host://<id>: %w", r, api.ErrInvalid)
		}
	}
	return nil
}

func (j *Jobs) Get(ctx context.Context, id [16]byte) (api.Job, error) { return j.q.Get(ctx, id) }

func (j *Jobs) List(ctx context.Context, q api.JobQuery) (api.JobPage, error) {
	if q.Limit <= 0 {
		q.Limit = 50
	}
	q.Limit = min(q.Limit, 500)
	return j.q.List(ctx, q)
}

func (j *Jobs) Cancel(ctx context.Context, id [16]byte) (api.Job, error) { return j.q.Cancel(ctx, id) }

// Retry implements api.Jobs.
func (j *Jobs) Retry(ctx context.Context, id [16]byte, by string) (api.Job, error) {
	old, err := j.q.Get(ctx, id)
	if err != nil {
		return api.Job{}, err
	}
	if old.State != api.JobFailed && old.State != api.JobCancelled {
		return api.Job{}, fmt.Errorf("job is %s; only a failed or cancelled one runs again: %w", old.State, api.ErrPrecondition)
	}
	return j.Enqueue(ctx, api.NewJob{Kind: old.Kind, Subject: old.Subject, Params: old.Params,
		MaxAttempts: old.MaxAttempts, CreatedBy: by, Parent: old.Parent})
}

func (j *Jobs) Log(ctx context.Context, id [16]byte, after uint64, limit int) ([]api.LogItem, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	return j.q.Log(ctx, id, after, limit)
}

func (j *Jobs) Changed(ctx context.Context, id [16]byte) <-chan struct{} { return j.q.Changed(ctx, id) }

// Handle implements api.Jobs.
func (j *Jobs) Handle(kind string, h api.JobHandler, o api.HandlerOptions) {
	j.mu.Lock()
	j.handlers[kind] = handler{h: h, o: o}
	j.mu.Unlock()
	select {
	case j.wake <- struct{}{}:
	default:
	}
}

// Handles implements api.Jobs.
func (j *Jobs) Handles(kind string) bool {
	_, ok := j.handler(kind)
	return ok
}

func (j *Jobs) kinds() (kinds, once []string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for k, h := range j.handlers {
		kinds = append(kinds, k)
		if h.o.Once {
			once = append(once, k)
		}
	}
	sort.Strings(kinds)
	return kinds, once
}

func newWorker() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "rookery:" + hex.EncodeToString(b)
}

// Work implements api.Jobs.
func (j *Jobs) Work(ctx context.Context) error {
	worker := newWorker()
	kinds, once := j.kinds()
	if len(kinds) > 0 {
		recovered, err := j.q.Recover(ctx, kinds, once, worker, api.Failure{Code: 14, Reason: "job.interrupted", Message: "the server running it stopped"})
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			j.o.Log.Error("recovering jobs failed", "err", err)
		}
		for _, r := range recovered {
			j.o.Log.Warn("ended or queued again a job a stopped server left running", "job", hex.EncodeToString(r.ID[:]), "kind", r.Kind, "state", r.State)
		}
	}
	queued := j.q.Queued(ctx)
	slots := make(chan struct{}, j.o.Concurrency)
	var wg sync.WaitGroup
	defer wg.Wait()
	running := &runningSet{m: map[[16]byte]struct{}{}}
	nextReclaim := time.Now()
	for ctx.Err() == nil {
		kinds, once = j.kinds()
		if !time.Now().Before(nextReclaim) {
			j.reclaim(ctx, once, running)
			nextReclaim = time.Now().Add(j.o.Lease)
		}
		claimed := false
		if len(kinds) > 0 {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return nil
			}
			c, err := j.q.Claim(ctx, kinds, worker, j.o.Lease)
			switch {
			case err != nil:
				<-slots
				if ctx.Err() != nil {
					return nil
				}
				j.o.Log.Warn("claiming a job failed", "err", err)
			case c == nil:
				<-slots
			default:
				claimed = true
				running.add(c.Job.ID)
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer func() { <-slots }()
					defer running.remove(c.Job.ID)
					j.attempt(ctx, c)
				}()
			}
		}
		if claimed {
			continue
		}
		wait := time.Until(nextReclaim)
		if len(kinds) > 0 {
			if at, ok, err := j.q.NextReady(ctx, kinds); err == nil && ok {
				wait = min(wait, time.Until(at))
			}
		}
		wait = max(min(wait, 30*time.Second), time.Millisecond)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-queued:
		case <-j.wake:
		case <-t.C:
		}
		t.Stop()
	}
	return nil
}

type runningSet struct {
	mu sync.Mutex
	m  map[[16]byte]struct{}
}

func (r *runningSet) add(id [16]byte)    { r.mu.Lock(); r.m[id] = struct{}{}; r.mu.Unlock() }
func (r *runningSet) remove(id [16]byte) { r.mu.Lock(); delete(r.m, id); r.mu.Unlock() }
func (r *runningSet) list() [][16]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][16]byte, 0, len(r.m))
	for id := range r.m {
		out = append(out, id)
	}
	return out
}

func (j *Jobs) reclaim(ctx context.Context, once []string, running *runningSet) {
	got, err := j.q.Reclaim(ctx, once, running.list(), api.Failure{Code: 14, Reason: "job.interrupted", Message: "the attempt was interrupted: its claim ran out"})
	if err != nil {
		if ctx.Err() == nil {
			j.o.Log.Warn("reclaiming jobs whose claim ran out failed", "err", err)
		}
		return
	}
	for _, r := range got {
		j.o.Log.Warn("a job's claim ran out; it was ended or queued again", "job", hex.EncodeToString(r.ID[:]), "kind", r.Kind, "state", r.State)
	}
}

// run is a JobRun.
type run struct {
	j     *Jobs
	job   api.Job
	fence uint64
}

func (r *run) Job() api.Job { return r.job }

func (r *run) Log(ctx context.Context, lines ...api.LogLine) error {
	for i := range lines {
		if lines[i].Level == "" {
			lines[i].Level = api.LogInfo
		}
	}
	return r.j.q.Append(ctx, r.job.ID, r.fence, lines)
}

func (r *run) Progress(ctx context.Context, p api.Progress) error {
	return r.j.q.SetProgress(ctx, r.job.ID, r.fence, p)
}

// attempt runs one claimed job to its end, or until this process stops
// leading (ctx), which leaves it for the next leader to recover.
func (j *Jobs) attempt(ctx context.Context, c *api.Claimed) {
	h, ok := j.handler(c.Job.Kind)
	if !ok {
		return
	}
	id := c.Job.ID
	hctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var cancelled, lost bool
	var mu sync.Mutex
	stop := func(c bool) {
		mu.Lock()
		if c {
			cancelled = true
		} else {
			lost = true
		}
		mu.Unlock()
		cancel()
	}
	if c.Job.CancelRequested {
		stop(true)
	}
	beat := make(chan struct{})
	go func() {
		defer close(beat)
		changed := j.q.Changed(hctx, id)
		t := time.NewTicker(j.o.Lease / 3)
		defer t.Stop()
		for {
			select {
			case <-hctx.Done():
				return
			case <-t.C:
				rep, err := j.q.Heartbeat(hctx, id, c.Fence, j.o.Lease)
				switch {
				case errors.Is(err, api.ErrConflict):
					j.o.Log.Warn("a job's claim was lost; its attempt stops", "job", hex.EncodeToString(id[:]))
					stop(false)
					return
				case err != nil:
					// Nothing takes a claim over while it is renewed in
					// time, so the next beat tries again.
					if hctx.Err() == nil {
						j.o.Log.Warn("renewing a job's claim failed", "job", hex.EncodeToString(id[:]), "err", err)
					}
				case rep.CancelRequested:
					stop(true)
					return
				}
			case <-changed:
				if cur, err := j.q.Get(hctx, id); err == nil && cur.CancelRequested {
					stop(true)
					return
				}
			}
		}
	}()
	result, err := safeRun(hctx, h.h, &run{j: j, job: c.Job, fence: c.Fence})
	cancel()
	<-beat
	mu.Lock()
	wasCancelled, wasLost := cancelled, lost
	mu.Unlock()
	if wasLost || (ctx.Err() != nil && !wasCancelled) {
		return
	}
	fctx, fcancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer fcancel()
	var failure *api.Failure
	retryIn := time.Duration(-1)
	switch {
	case wasCancelled:
		failure = &api.Failure{Code: 1, Reason: "job.cancelled", Message: "cancelled"}
		result = nil
	case err != nil:
		failure = codes.Failure(err)
		if !h.o.Once && !codes.Permanent(err) {
			retryIn = j.o.Backoff << min(max(c.Job.Attempt-1, 0), 16)
		}
		result = nil
	}
	if _, err := j.q.Finish(fctx, id, c.Fence, result, failure, retryIn); err != nil && !errors.Is(err, api.ErrConflict) {
		j.o.Log.Warn("recording a job's outcome failed", "job", hex.EncodeToString(id[:]), "err", err)
	}
}

func safeRun(ctx context.Context, h api.JobHandler, r api.JobRun) (v api.Value, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("the handler panicked: %v", p)
		}
	}()
	return h.Run(ctx, r)
}

// Take implements api.Jobs: it claims a job of kinds no handler in this
// process runs, waiting up to r.Wait for one.
func (j *Jobs) Take(ctx context.Context, r api.TakeRequest) (*api.Claimed, error) {
	if len(r.Kinds) == 0 {
		return nil, fmt.Errorf("a worker names the kinds it runs: %w", api.ErrInvalid)
	}
	for _, k := range r.Kinds {
		if err := CheckKind(k); err != nil {
			return nil, err
		}
		if j.Handles(k) {
			return nil, fmt.Errorf("jobs of kind %s run inside Rookery: %w", k, api.ErrInvalid)
		}
	}
	if r.Lease <= 0 || r.Lease > 24*time.Hour {
		return nil, fmt.Errorf("a worker's lease lasts from a millisecond to a day: %w", api.ErrInvalid)
	}
	r.Wait = min(r.Wait, time.Minute)
	worker := "worker:" + r.Worker
	deadline := time.Now().Add(r.Wait)
	queued := j.q.Queued(ctx)
	for {
		c, err := j.q.Claim(ctx, r.Kinds, worker, r.Lease)
		if err != nil || c != nil {
			return c, err
		}
		left := time.Until(deadline)
		if left <= 0 {
			return nil, nil
		}
		if at, ok, err := j.q.NextReady(ctx, r.Kinds); err == nil && ok {
			left = min(left, max(time.Until(at), time.Millisecond))
		}
		t := time.NewTimer(left)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-queued:
		case <-t.C:
		}
		t.Stop()
	}
}

// Report implements api.Jobs.
func (j *Jobs) Report(ctx context.Context, r api.JobReport) (api.Reported, error) {
	for _, l := range r.Log {
		if !validLevel(l.Level) {
			return api.Reported{}, fmt.Errorf("a log level is debug, info, warn or error: %w", api.ErrInvalid)
		}
	}
	if len(r.Log) > 0 {
		if err := j.q.Append(ctx, r.ID, r.Fence, r.Log); err != nil {
			return api.Reported{}, err
		}
	}
	if r.Progress != nil {
		if err := j.q.SetProgress(ctx, r.ID, r.Fence, *r.Progress); err != nil {
			return api.Reported{}, err
		}
	}
	if !r.Done {
		lease := r.Lease
		if lease <= 0 {
			lease = j.o.Lease
		}
		return j.q.Heartbeat(ctx, r.ID, r.Fence, lease)
	}
	retryIn := time.Duration(-1)
	if r.Failure != nil {
		cur, err := j.q.Get(ctx, r.ID)
		if err != nil {
			return api.Reported{}, err
		}
		retryIn = j.o.Backoff << min(max(cur.Attempt-1, 0), 16)
	}
	done, err := j.q.Finish(ctx, r.ID, r.Fence, r.Result, r.Failure, retryIn)
	if err != nil {
		return api.Reported{}, err
	}
	return api.Reported{CancelRequested: done.CancelRequested}, nil
}

func validLevel(l string) bool {
	switch l {
	case api.LogDebug, api.LogInfo, api.LogWarn, api.LogError:
		return true
	}
	return false
}

// ValidLevel reports whether a log level is known.
func ValidLevel(l string) bool { return validLevel(l) }
