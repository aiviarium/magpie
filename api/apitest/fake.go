package apitest

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/events"
	"github.com/aiviarium/magpie/internal/dyn"
	"github.com/aiviarium/magpie/internal/ids"
	"github.com/aiviarium/magpie/internal/names"
	"github.com/aiviarium/magpie/internal/signal"
	"github.com/aiviarium/magpie/jobs"
)

// FakeBackend is api.Facilities in memory, for the domain's tests: one
// shared state, like one database, that handles from Open use as server
// processes do. It passes the same checks as the store on Postgres
// (RunFacilities), so the two behave alike.
type FakeBackend struct {
	mu  sync.Mutex
	sig *signal.Broker

	jobs     map[[16]byte]*fakeJob
	leases   map[string]*api.FencedLease
	messages []fakeMessage
	subs     map[[2]string]*fakeSub
	dead     map[fakeDeadKey]*fakeDead
	inbox    map[[16]byte]*api.Notification
	prefs    map[[2]string]api.NotifyPreference
	stored   map[string]*api.Entry
	secrets  map[api.SecretKey]fakeSecret
	grants   map[[2]string]api.ResourceGrant
	owners   map[string]string
	parents  map[string]string
	audit    []api.AuditEntry
	users    map[[16]byte]*api.User
	groups   map[[16]byte]*api.Group
	members  map[[2][16]byte]bool
	adminsID [16]byte

	// JobOptions tune the worker of each handle (tests shorten them).
	JobOptions jobs.Options
}

// NewFake returns an empty backend with the built-in group admins.
func NewFake() *FakeBackend {
	b := &FakeBackend{sig: signal.New(), jobs: map[[16]byte]*fakeJob{}, leases: map[string]*api.FencedLease{},
		subs: map[[2]string]*fakeSub{}, dead: map[fakeDeadKey]*fakeDead{}, inbox: map[[16]byte]*api.Notification{},
		prefs: map[[2]string]api.NotifyPreference{}, stored: map[string]*api.Entry{}, secrets: map[api.SecretKey]fakeSecret{}, grants: map[[2]string]api.ResourceGrant{},
		owners: map[string]string{}, parents: map[string]string{}, users: map[[16]byte]*api.User{},
		groups: map[[16]byte]*api.Group{}, members: map[[2][16]byte]bool{}}
	b.adminsID = ids.New()
	b.groups[b.adminsID] = &api.Group{ID: b.adminsID, Principal: "group:" + api.AdminsGroup, Name: api.AdminsGroup,
		Description: "People who manage the installation.", Builtin: true}
	return b
}

// Fake is one handle: its own job handlers and events, like one server
// process, on the shared backend.
type Fake struct {
	b    *FakeBackend
	jobs *jobs.Jobs
	bus  *events.Bus
}

var _ api.Facilities = (*Fake)(nil)

// Open returns a handle.
func (b *FakeBackend) Open() *Fake {
	f := &Fake{b: b}
	f.jobs = jobs.New(fakeQueue{b}, b.JobOptions)
	f.bus = events.New(func() api.Access { return fakeAccess{b} })
	return f
}

func (f *Fake) Jobs() api.Jobs       { return f.jobs }
func (f *Fake) Leases() api.Leases   { return fakeLeases{f.b} }
func (f *Fake) Topics() api.Topics   { return fakeTopics{f.b} }
func (f *Fake) Events() api.Events   { return f.bus }
func (f *Fake) Notify() api.Notify   { return fakeNotify{f.b} }
func (f *Fake) Storage() api.Storage { return fakeStorage{f.b} }
func (f *Fake) Secrets() api.Secrets { return fakeSecrets{f.b} }
func (f *Fake) Access() api.Access   { return fakeAccess{f.b} }
func (f *Fake) Audit() api.Audit     { return fakeAudit{f.b} }
func (f *Fake) Users() api.Users     { return fakeUsers{f.b} }

func cloneV(v api.Value) api.Value {
	c, err := dyn.Clone(v)
	if err != nil {
		return nil
	}
	return c
}

func cloneM(m api.Values) api.Values {
	c, _ := dyn.CloneValues(m)
	return c
}

func checkValue(v api.Value) error {
	_, err := dyn.Marshal(v)
	return err
}

func timep(t time.Time) *time.Time { return &t }

// ---- jobs

type fakeJob struct {
	job          api.Job
	fence        uint64
	worker       string
	claimedUntil time.Time
	runAfter     time.Time
	key          string
	log          []api.LogItem
}

func (j *fakeJob) view() api.Job {
	out := j.job
	out.Params = cloneM(j.job.Params)
	out.Result = cloneV(j.job.Result)
	if j.job.Failure != nil {
		f := *j.job.Failure
		out.Failure = &f
	}
	if j.job.Progress != nil {
		p := *j.job.Progress
		out.Progress = &p
	}
	if !j.runAfter.IsZero() && j.job.State == api.JobQueued {
		out.RunAt = timep(j.runAfter)
	}
	return out
}

type fakeQueue struct{ b *FakeBackend }

func (q fakeQueue) changed(id [16]byte, queued bool) {
	q.b.sig.Notify(signal.Job(id))
	if queued {
		q.b.sig.Notify(signal.Queued)
	}
}

func (q fakeQueue) Insert(_ context.Context, n api.NewJob) (api.Job, error) {
	if err := checkValue(n.Params); err != nil {
		return api.Job{}, err
	}
	q.b.mu.Lock()
	defer q.b.mu.Unlock()
	if n.IdempotencyKey != "" {
		for _, j := range q.b.jobs {
			if j.key == n.IdempotencyKey && j.job.Kind == n.Kind {
				return j.view(), nil
			}
		}
	}
	now := time.Now()
	j := &fakeJob{key: n.IdempotencyKey, runAfter: now, job: api.Job{ID: ids.New(), Kind: n.Kind, Subject: n.Subject,
		State: api.JobQueued, Params: cloneM(n.Params), MaxAttempts: n.MaxAttempts, CreatedAt: now, CreatedBy: n.CreatedBy, Parent: n.Parent}}
	if j.job.Params == nil {
		j.job.Params = api.Values{}
	}
	if !n.RunAt.IsZero() {
		j.runAfter = n.RunAt
	}
	q.b.jobs[j.job.ID] = j
	q.changed(j.job.ID, true)
	return j.view(), nil
}

func (q fakeQueue) get(id [16]byte) (*fakeJob, error) {
	j := q.b.jobs[id]
	if j == nil {
		return nil, fmt.Errorf("job %s: %w", ids.Hex(id), api.ErrNotFound)
	}
	return j, nil
}

func (q fakeQueue) Get(_ context.Context, id [16]byte) (api.Job, error) {
	q.b.mu.Lock()
	defer q.b.mu.Unlock()
	j, err := q.get(id)
	if err != nil {
		return api.Job{}, err
	}
	return j.view(), nil
}

func (q fakeQueue) List(_ context.Context, jq api.JobQuery) (api.JobPage, error) {
	var after [16]byte
	if jq.After != "" {
		a, ok := ids.Parse(jq.After)
		if !ok {
			return api.JobPage{}, fmt.Errorf("a bad cursor: %w", api.ErrInvalid)
		}
		after = a
	}
	q.b.mu.Lock()
	defer q.b.mu.Unlock()
	var all []api.Job
	for _, j := range q.b.jobs {
		x := j.job
		if jq.After != "" && string(x.ID[:]) >= string(after[:]) {
			continue
		}
		if len(jq.Kinds) > 0 && !has(jq.Kinds, x.Kind) || jq.Subject != "" && x.Subject != jq.Subject ||
			len(jq.States) > 0 && !hasState(jq.States, x.State) || jq.CreatedBy != "" && x.CreatedBy != jq.CreatedBy ||
			jq.Parent != nil && (x.Parent == nil || *x.Parent != *jq.Parent) {
			continue
		}
		all = append(all, j.view())
	}
	sort.Slice(all, func(a, b int) bool { return string(all[a].ID[:]) > string(all[b].ID[:]) })
	page := api.JobPage{}
	if len(all) > jq.Limit {
		all = all[:jq.Limit]
		page.Next = ids.Hex(all[len(all)-1].ID)
	}
	page.Jobs = all
	return page, nil
}

func has(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func hasState(l []api.JobState, s api.JobState) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func (q fakeQueue) Cancel(_ context.Context, id [16]byte) (api.Job, error) {
	q.b.mu.Lock()
	defer q.b.mu.Unlock()
	j, err := q.get(id)
	if err != nil {
		return api.Job{}, err
	}
	switch j.job.State {
	case api.JobQueued:
		j.job.State, j.job.CancelRequested, j.job.FinishedAt = api.JobCancelled, true, timep(time.Now())
	case api.JobRunning:
		j.job.CancelRequested = true
	}
	q.changed(id, false)
	return j.view(), nil
}

func (q fakeQueue) Log(_ context.Context, id [16]byte, after uint64, limit int) ([]api.LogItem, error) {
	q.b.mu.Lock()
	defer q.b.mu.Unlock()
	j, err := q.get(id)
	if err != nil {
		return nil, err
	}
	var out []api.LogItem
	for _, l := range j.log {
		if l.Seq > after && len(out) < limit {
			l.Fields = cloneM(l.Fields)
			out = append(out, l)
		}
	}
	return out, nil
}

func (q fakeQueue) Claim(_ context.Context, kinds []string, worker string, lease time.Duration) (*api.Claimed, error) {
	q.b.mu.Lock()
	defer q.b.mu.Unlock()
	now := time.Now()
	var best *fakeJob
	for _, j := range q.b.jobs {
		if j.job.State != api.JobQueued || !has(kinds, j.job.Kind) || j.runAfter.After(now) {
			continue
		}
		if best == nil || j.runAfter.Before(best.runAfter) || j.runAfter.Equal(best.runAfter) && string(j.job.ID[:]) < string(best.job.ID[:]) {
			best = j
		}
	}
	if best == nil {
		return nil, nil
	}
	best.fence++
	best.worker, best.claimedUntil = worker, now.Add(lease)
	best.job.State, best.job.Attempt = api.JobRunning, best.job.Attempt+1
	if best.job.StartedAt == nil {
		best.job.StartedAt = timep(now)
	}
	q.changed(best.job.ID, false)
	return &api.Claimed{Job: best.view(), Fence: best.fence, LeaseUntil: best.claimedUntil}, nil
}

func (q fakeQueue) held(id [16]byte, fence uint64) (*fakeJob, error) {
	j, err := q.get(id)
	if err != nil {
		return nil, err
	}
	if j.job.State != api.JobRunning || j.fence != fence {
		return nil, fmt.Errorf("the claim of job %s at fence %d is gone: %w", ids.Hex(id), fence, api.ErrConflict)
	}
	return j, nil
}

func (q fakeQueue) Heartbeat(_ context.Context, id [16]byte, fence uint64, lease time.Duration) (api.Reported, error) {
	q.b.mu.Lock()
	defer q.b.mu.Unlock()
	j, err := q.held(id, fence)
	if err != nil {
		return api.Reported{}, err
	}
	j.claimedUntil = time.Now().Add(lease)
	return api.Reported{LeaseUntil: j.claimedUntil, CancelRequested: j.job.CancelRequested}, nil
}

func (q fakeQueue) Append(_ context.Context, id [16]byte, fence uint64, lines []api.LogLine) error {
	for _, l := range lines {
		if err := checkValue(l.Fields); err != nil {
			return err
		}
	}
	q.b.mu.Lock()
	defer q.b.mu.Unlock()
	j, err := q.held(id, fence)
	if err != nil {
		return err
	}
	for _, l := range lines {
		j.job.LogSize++
		l.Fields = cloneM(l.Fields)
		j.log = append(j.log, api.LogItem{Seq: j.job.LogSize, At: time.Now(), Attempt: j.job.Attempt, LogLine: l})
	}
	q.changed(id, false)
	return nil
}

func (q fakeQueue) SetProgress(_ context.Context, id [16]byte, fence uint64, p api.Progress) error {
	q.b.mu.Lock()
	defer q.b.mu.Unlock()
	j, err := q.held(id, fence)
	if err != nil {
		return err
	}
	j.job.Progress = &p
	q.changed(id, false)
	return nil
}

func (q fakeQueue) Finish(_ context.Context, id [16]byte, fence uint64, result api.Value, failure *api.Failure, retryIn time.Duration) (api.Job, error) {
	if err := checkValue(result); err != nil {
		return api.Job{}, err
	}
	q.b.mu.Lock()
	defer q.b.mu.Unlock()
	j, err := q.held(id, fence)
	if err != nil {
		return api.Job{}, err
	}
	now := time.Now()
	j.worker, j.claimedUntil = "", time.Time{}
	j.job.Result, j.job.Failure = nil, nil
	requeued := false
	switch {
	case j.job.CancelRequested:
		j.job.State, j.job.FinishedAt = api.JobCancelled, timep(now)
	case failure == nil:
		j.job.State, j.job.Result, j.job.FinishedAt = api.JobSucceeded, cloneV(result), timep(now)
	case retryIn >= 0 && j.job.Attempt < j.job.MaxAttempts:
		f := *failure
		j.job.State, j.job.Failure, j.runAfter = api.JobQueued, &f, now.Add(retryIn)
		requeued = true
	default:
		f := *failure
		j.job.State, j.job.Failure, j.job.FinishedAt = api.JobFailed, &f, timep(now)
	}
	q.changed(id, requeued)
	return j.view(), nil
}

func (q fakeQueue) FailQueued(_ context.Context, prefix string, why api.Failure) ([]api.Job, error) {
	q.b.mu.Lock()
	defer q.b.mu.Unlock()
	var out []api.Job
	for _, j := range q.b.jobs {
		if j.job.State != api.JobQueued || !strings.HasPrefix(j.job.Kind, prefix) {
			continue
		}
		f := why
		j.job.State, j.job.Failure, j.job.FinishedAt = api.JobFailed, &f, timep(time.Now())
		q.changed(j.job.ID, false)
		out = append(out, j.view())
	}
	return out, nil
}

// end ends a running attempt as interrupted; called with mu held.
func (q fakeQueue) end(j *fakeJob, once []string, why api.Failure) {
	now := time.Now()
	j.worker, j.claimedUntil = "", time.Time{}
	switch {
	case j.job.CancelRequested:
		j.job.State, j.job.FinishedAt = api.JobCancelled, timep(now)
	case has(once, j.job.Kind) || j.job.Attempt >= j.job.MaxAttempts:
		f := why
		j.job.State, j.job.Failure, j.job.FinishedAt = api.JobFailed, &f, timep(now)
	default:
		f := why
		j.job.State, j.job.Failure = api.JobQueued, &f
		if j.runAfter.After(now) {
			j.runAfter = now
		}
	}
	q.changed(j.job.ID, j.job.State == api.JobQueued)
}

func (q fakeQueue) Recover(_ context.Context, kinds, once []string, keep string, why api.Failure) ([]api.Job, error) {
	q.b.mu.Lock()
	defer q.b.mu.Unlock()
	var out []api.Job
	for _, j := range q.b.jobs {
		if j.job.State == api.JobRunning && has(kinds, j.job.Kind) && !strings.HasPrefix(j.worker, keep) {
			q.end(j, once, why)
			out = append(out, j.view())
		}
	}
	return out, nil
}

func (q fakeQueue) Reclaim(_ context.Context, once []string, except [][16]byte, why api.Failure) ([]api.Job, error) {
	q.b.mu.Lock()
	defer q.b.mu.Unlock()
	skip := map[[16]byte]bool{}
	for _, id := range except {
		skip[id] = true
	}
	now := time.Now()
	var out []api.Job
	for _, j := range q.b.jobs {
		if j.job.State == api.JobRunning && !skip[j.job.ID] && j.claimedUntil.Before(now) {
			q.end(j, once, why)
			out = append(out, j.view())
		}
	}
	return out, nil
}

func (q fakeQueue) NextReady(_ context.Context, kinds []string) (time.Time, bool, error) {
	q.b.mu.Lock()
	defer q.b.mu.Unlock()
	var at time.Time
	for _, j := range q.b.jobs {
		if j.job.State == api.JobQueued && has(kinds, j.job.Kind) && (at.IsZero() || j.runAfter.Before(at)) {
			at = j.runAfter
		}
	}
	return at, !at.IsZero(), nil
}

func (q fakeQueue) Changed(ctx context.Context, id [16]byte) <-chan struct{} {
	return q.b.sig.Subscribe(ctx, signal.Job(id))
}

func (q fakeQueue) Queued(ctx context.Context) <-chan struct{} {
	return q.b.sig.Subscribe(ctx, signal.Queued)
}

// ---- leases

type fakeLeases struct{ b *FakeBackend }

func checkTTL(ttl time.Duration) error {
	if ttl <= 0 || ttl > 24*time.Hour {
		return fmt.Errorf("a lease lasts from a millisecond to a day: %w", api.ErrInvalid)
	}
	return nil
}

func (x fakeLeases) Acquire(_ context.Context, name, holder string, ttl time.Duration) (api.FencedLease, error) {
	if err := checkTTL(ttl); err != nil {
		return api.FencedLease{}, err
	}
	if name == "" || holder == "" {
		return api.FencedLease{}, fmt.Errorf("a lease has a name and a holder: %w", api.ErrInvalid)
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	now := time.Now()
	l := x.b.leases[name]
	switch {
	case l == nil:
		l = &api.FencedLease{Name: name, Fence: 1}
		x.b.leases[name] = l
	case l.Holder == holder && l.ExpiresAt.After(now):
	case l.Holder != "" && l.ExpiresAt.After(now):
		return api.FencedLease{}, fmt.Errorf("lease %s is held by %s: %w", name, l.Holder, api.ErrConflict)
	default:
		l.Fence++
	}
	l.Holder, l.ExpiresAt = holder, now.Add(ttl)
	return *l, nil
}

func (x fakeLeases) Renew(_ context.Context, name, holder string, fence uint64, ttl time.Duration) (api.FencedLease, error) {
	if err := checkTTL(ttl); err != nil {
		return api.FencedLease{}, err
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	now := time.Now()
	l := x.b.leases[name]
	if l == nil || l.Holder != holder || l.Fence != fence || !l.ExpiresAt.After(now) {
		return api.FencedLease{}, fmt.Errorf("lease %s at fence %d is not the holder's any more: %w", name, fence, api.ErrConflict)
	}
	l.ExpiresAt = now.Add(ttl)
	return *l, nil
}

func (x fakeLeases) Release(_ context.Context, name, holder string, fence uint64) error {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	if l := x.b.leases[name]; l != nil && l.Holder == holder && l.Fence == fence {
		l.Holder, l.ExpiresAt = "", time.Time{}
	}
	return nil
}

func (x fakeLeases) Inspect(_ context.Context, name string) (*api.FencedLease, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	l := x.b.leases[name]
	if l == nil || l.Holder == "" || !l.ExpiresAt.After(time.Now()) {
		return nil, nil
	}
	c := *l
	return &c, nil
}

// ---- topics

type fakeMessage struct {
	seq   uint64
	topic string
	value api.Value
	by    string
	at    time.Time
}

type fakeSub struct {
	acked     uint64
	attempts  int
	notBefore time.Time
}

type fakeDeadKey struct {
	topic, sub string
	seq        uint64
}

type fakeDead struct {
	attempts int
	failure  api.Failure
	retry    bool
	at       time.Time
}

type fakeTopics struct{ b *FakeBackend }

func (x fakeTopics) Publish(_ context.Context, topic, by string, payloads []api.Value) (uint64, uint64, error) {
	if len(payloads) == 0 || len(payloads) > 500 {
		return 0, 0, fmt.Errorf("publish 1 to 500 messages: %w", api.ErrInvalid)
	}
	for _, p := range payloads {
		if err := checkValue(p); err != nil {
			return 0, 0, err
		}
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	var first, last uint64
	for _, p := range payloads {
		seq := uint64(len(x.b.messages)) + 1
		x.b.messages = append(x.b.messages, fakeMessage{seq: seq, topic: topic, value: cloneV(p), by: by, at: time.Now()})
		if first == 0 {
			first = seq
		}
		last = seq
	}
	x.b.sig.Notify(signal.Topic(topic))
	return first, last, nil
}

func (x fakeTopics) head(topic string) uint64 {
	var h uint64
	for _, m := range x.b.messages {
		if m.topic == topic {
			h = m.seq
		}
	}
	return h
}

func (x fakeTopics) Subscribe(_ context.Context, topic, sub string, fromStart bool) error {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	k := [2]string{topic, sub}
	if x.b.subs[k] == nil {
		s := &fakeSub{}
		if !fromStart {
			s.acked = x.head(topic)
		}
		x.b.subs[k] = s
	}
	return nil
}

func (x fakeTopics) message(seq uint64) fakeMessage { return x.b.messages[seq-1] }

func (x fakeTopics) after(topic string, acked uint64) *fakeMessage {
	for i := int(acked); i < len(x.b.messages); i++ {
		if x.b.messages[i].topic == topic {
			return &x.b.messages[i]
		}
	}
	return nil
}

func toTopicMessage(m fakeMessage, attempt int) *api.TopicMessage {
	return &api.TopicMessage{Seq: m.seq, PublishedAt: m.at, PublishedBy: m.by, Attempt: attempt, Payload: cloneV(m.value)}
}

func (x fakeTopics) Next(_ context.Context, topic, sub string) (*api.TopicMessage, time.Time, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	var retry *fakeDeadKey
	for k, d := range x.b.dead {
		if k.topic == topic && k.sub == sub && d.retry && (retry == nil || k.seq < retry.seq) {
			k := k
			retry = &k
		}
	}
	if retry != nil {
		return toTopicMessage(x.message(retry.seq), x.b.dead[*retry].attempts+1), time.Time{}, nil
	}
	s := x.b.subs[[2]string{topic, sub}]
	if s == nil {
		return nil, time.Time{}, fmt.Errorf("no subscription %s of %s: %w", sub, topic, api.ErrNotFound)
	}
	m := x.after(topic, s.acked)
	if m == nil {
		return nil, time.Time{}, nil
	}
	if s.notBefore.After(time.Now()) {
		return nil, s.notBefore, nil
	}
	return toTopicMessage(*m, s.attempts+1), time.Time{}, nil
}

func (x fakeTopics) Ack(_ context.Context, topic, sub string, seq uint64) error {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	k := fakeDeadKey{topic, sub, seq}
	if d := x.b.dead[k]; d != nil && d.retry {
		delete(x.b.dead, k)
		x.b.sig.Notify(signal.Topic(topic))
		return nil
	}
	s := x.b.subs[[2]string{topic, sub}]
	if s == nil {
		return fmt.Errorf("no subscription %s of %s: %w", sub, topic, api.ErrNotFound)
	}
	m := x.after(topic, s.acked)
	if m == nil || m.seq != seq {
		return fmt.Errorf("message %d is not waiting for %s: %w", seq, sub, api.ErrNotFound)
	}
	s.acked, s.attempts, s.notBefore = seq, 0, time.Time{}
	x.b.sig.Notify(signal.Topic(topic))
	return nil
}

// Backoff is the first wait before a nacked message comes again.
const topicBackoff = time.Second

func nackWait(attempts int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		return retryAfter
	}
	return min(topicBackoff<<min(attempts-1, 10), time.Minute)
}

func (x fakeTopics) Nack(_ context.Context, topic, sub string, seq uint64, why api.Failure, retryAfter time.Duration) (bool, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	defer x.b.sig.Notify(signal.Topic(topic))
	k := fakeDeadKey{topic, sub, seq}
	if d := x.b.dead[k]; d != nil && d.retry {
		d.retry, d.attempts, d.failure, d.at = false, d.attempts+1, why, time.Now()
		return true, nil
	}
	s := x.b.subs[[2]string{topic, sub}]
	if s == nil {
		return false, fmt.Errorf("no subscription %s of %s: %w", sub, topic, api.ErrNotFound)
	}
	m := x.after(topic, s.acked)
	if m == nil || m.seq != seq {
		return false, fmt.Errorf("message %d is not waiting for %s: %w", seq, sub, api.ErrNotFound)
	}
	s.attempts++
	if s.attempts >= api.MaxDeliveries {
		x.b.dead[k] = &fakeDead{attempts: s.attempts, failure: why, at: time.Now()}
		s.acked, s.attempts, s.notBefore = seq, 0, time.Time{}
		return true, nil
	}
	s.notBefore = time.Now().Add(nackWait(s.attempts, retryAfter))
	return false, nil
}

func (x fakeTopics) Inspect(_ context.Context, topic string) (api.TopicInfo, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	info := api.TopicInfo{Topic: topic, Head: x.head(topic)}
	found := info.Head > 0
	for k, s := range x.b.subs {
		if k[0] != topic {
			continue
		}
		found = true
		si := api.SubscriptionInfo{Name: k[1], Acked: s.acked}
		for _, m := range x.b.messages {
			if m.topic == topic && m.seq > s.acked {
				si.Lag++
			}
		}
		for dk := range x.b.dead {
			if dk.topic == topic && dk.sub == k[1] {
				si.DeadLetters++
			}
		}
		info.Subscriptions = append(info.Subscriptions, si)
	}
	if !found {
		return info, fmt.Errorf("topic %s: %w", topic, api.ErrNotFound)
	}
	sort.Slice(info.Subscriptions, func(a, b int) bool { return info.Subscriptions[a].Name < info.Subscriptions[b].Name })
	return info, nil
}

func (x fakeTopics) DeadLetters(_ context.Context, q api.DeadLetterQuery) ([]api.DeadLetter, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	var out []api.DeadLetter
	for k, d := range x.b.dead {
		if k.topic != q.Topic || q.Subscription != "" && k.sub != q.Subscription || k.seq <= q.After {
			continue
		}
		out = append(out, api.DeadLetter{Subscription: k.sub, Seq: k.seq, Payload: cloneV(x.message(k.seq).value),
			Failure: d.failure, Attempts: d.attempts, At: d.at})
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].Seq != out[b].Seq {
			return out[a].Seq < out[b].Seq
		}
		return out[a].Subscription < out[b].Subscription
	})
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

func (x fakeTopics) Retry(_ context.Context, topic, sub string, seq uint64) error {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	d := x.b.dead[fakeDeadKey{topic, sub, seq}]
	if d == nil {
		return fmt.Errorf("no dead letter %d of %s: %w", seq, sub, api.ErrNotFound)
	}
	d.retry = true
	x.b.sig.Notify(signal.Topic(topic))
	return nil
}

func (x fakeTopics) Discard(_ context.Context, topic, sub string, seq uint64) error {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	delete(x.b.dead, fakeDeadKey{topic, sub, seq})
	return nil
}

func (x fakeTopics) Changed(ctx context.Context, topic string) <-chan struct{} {
	return x.b.sig.Subscribe(ctx, signal.Topic(topic))
}

// ---- notify

type fakeNotify struct{ b *FakeBackend }

func (x fakeNotify) userByPrincipal(p string) *api.User {
	for _, u := range x.b.users {
		if u.Principal == p {
			return u
		}
	}
	return nil
}

func (x fakeNotify) Send(_ context.Context, n api.Notification) (*api.Notification, error) {
	if err := checkNotification(n); err != nil {
		return nil, err
	}
	if err := checkValue(n.Data); err != nil {
		return nil, err
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	if x.userByPrincipal(n.To) == nil {
		return nil, fmt.Errorf("person %s: %w", n.To, api.ErrNotFound)
	}
	if p, ok := x.b.prefs[[2]string{n.To, n.Kind}]; ok && p.Muted {
		return nil, nil
	}
	n.ID, n.CreatedAt, n.ReadAt, n.Answer = ids.New(), time.Now(), nil, ""
	n.Data = cloneM(n.Data)
	if n.Data == nil {
		n.Data = api.Values{}
	}
	n.Actions = append([]api.NotifyAction{}, n.Actions...)
	c := n
	x.b.inbox[n.ID] = &c
	x.b.sig.Notify(signal.Inbox(n.To))
	return &n, nil
}

func checkNotification(n api.Notification) error {
	if strings.TrimSpace(n.Title) == "" || len(n.Title) > 500 {
		return fmt.Errorf("a notification's title is 1 to 500 bytes: %w", api.ErrInvalid)
	}
	if n.Kind == "" || len(n.Kind) > 200 {
		return fmt.Errorf("a notification's kind is 1 to 200 bytes: %w", api.ErrInvalid)
	}
	seen := map[string]bool{}
	for _, a := range n.Actions {
		if a.ID == "" || seen[a.ID] {
			return fmt.Errorf("each answer has an id of its own: %w", api.ErrInvalid)
		}
		seen[a.ID] = true
	}
	return nil
}

func cloneN(n *api.Notification) api.Notification {
	c := *n
	c.Data = cloneM(n.Data)
	c.Actions = append([]api.NotifyAction{}, n.Actions...)
	return c
}

func (x fakeNotify) List(_ context.Context, person string, q api.NotifyQuery) (api.NotificationPage, error) {
	var after [16]byte
	if q.After != "" {
		a, ok := ids.Parse(q.After)
		if !ok {
			return api.NotificationPage{}, fmt.Errorf("a bad cursor: %w", api.ErrInvalid)
		}
		after = a
	}
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	var all []api.Notification
	page := api.NotificationPage{}
	for _, n := range x.b.inbox {
		if n.To != person {
			continue
		}
		if n.ReadAt == nil {
			page.Unread++
		}
		if q.UnreadOnly && n.ReadAt != nil || q.After != "" && string(n.ID[:]) >= string(after[:]) {
			continue
		}
		all = append(all, cloneN(n))
	}
	sort.Slice(all, func(a, b int) bool { return string(all[a].ID[:]) > string(all[b].ID[:]) })
	if len(all) > limit {
		all = all[:limit]
		page.Next = ids.Hex(all[limit-1].ID)
	}
	page.Notifications = all
	return page, nil
}

func (x fakeNotify) MarkRead(_ context.Context, person string, list [][16]byte) (int, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	want := map[[16]byte]bool{}
	for _, id := range list {
		want[id] = true
	}
	n := 0
	for _, m := range x.b.inbox {
		if m.To == person && m.ReadAt == nil && (len(list) == 0 || want[m.ID]) {
			m.ReadAt = timep(time.Now())
			n++
		}
	}
	return n, nil
}

func (x fakeNotify) Answer(_ context.Context, person string, id [16]byte, action string) (api.Notification, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	n := x.b.inbox[id]
	if n == nil || n.To != person {
		return api.Notification{}, fmt.Errorf("notification %s: %w", ids.Hex(id), api.ErrNotFound)
	}
	offered := false
	for _, a := range n.Actions {
		offered = offered || a.ID == action
	}
	if !offered {
		return api.Notification{}, fmt.Errorf("%q is not one of the notification's answers: %w", action, api.ErrInvalid)
	}
	if n.Answer != "" {
		return api.Notification{}, fmt.Errorf("the notification was answered already: %w", api.ErrPrecondition)
	}
	n.Answer = action
	if n.ReadAt == nil {
		n.ReadAt = timep(time.Now())
	}
	return cloneN(n), nil
}

func (x fakeNotify) SetPreference(_ context.Context, person string, p api.NotifyPreference) error {
	if p.Kind == "" {
		return fmt.Errorf("a preference names a kind: %w", api.ErrInvalid)
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	x.b.prefs[[2]string{person, p.Kind}] = p
	return nil
}

func (x fakeNotify) Preferences(_ context.Context, person string) ([]api.NotifyPreference, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	out := []api.NotifyPreference{}
	for k, p := range x.b.prefs {
		if k[0] == person {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Kind < out[b].Kind })
	return out, nil
}

func (x fakeNotify) Watch(ctx context.Context, person string) <-chan api.Notification {
	return watchInbox(ctx, x.b.sig.Subscribe(ctx, signal.Inbox(person)), func(after [16]byte) []api.Notification {
		x.b.mu.Lock()
		defer x.b.mu.Unlock()
		var out []api.Notification
		for _, n := range x.b.inbox {
			if n.To == person && string(n.ID[:]) > string(after[:]) {
				out = append(out, cloneN(n))
			}
		}
		sort.Slice(out, func(a, b int) bool { return string(out[a].ID[:]) < string(out[b].ID[:]) })
		return out
	})
}

// watchInbox sends the notifications newer than the newest when it
// started, each time the inbox is told of one.
func watchInbox(ctx context.Context, changed <-chan struct{}, newer func(after [16]byte) []api.Notification) <-chan api.Notification {
	out := make(chan api.Notification, 64)
	start := ids.New()
	go func() {
		defer close(out)
		last := start
		for {
			select {
			case <-ctx.Done():
				return
			case <-changed:
			}
			for _, n := range newer(last) {
				select {
				case out <- n:
					last = n.ID
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out
}

// ---- secrets

type fakeSecrets struct{ b *FakeBackend }

type fakeSecret struct {
	value []byte
	info  api.SecretInfo
}

func checkSecretName(name string) error {
	if name == "" || len(name) > 200 || strings.ContainsFunc(name, unicode.IsControl) {
		return fmt.Errorf("a secret's name is 1 to 200 characters, without control characters: %w", api.ErrInvalid)
	}
	return nil
}

func (x fakeSecrets) Set(_ context.Context, k api.SecretKey, value []byte, by string) error {
	if k.Namespace == "" {
		return fmt.Errorf("a secret has a namespace: %w", api.ErrInvalid)
	}
	if err := checkSecretName(k.Name); err != nil {
		return err
	}
	if len(value) > api.MaxSecret {
		return fmt.Errorf("a secret is at most 64 KiB: %w", api.ErrInvalid)
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	x.b.secrets[k] = fakeSecret{value: append([]byte{}, value...), info: api.SecretInfo{Key: k, UpdatedAt: time.Now(), UpdatedBy: by}}
	return nil
}

func (x fakeSecrets) Get(_ context.Context, k api.SecretKey) ([]byte, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	v, ok := x.b.secrets[k]
	if !ok {
		return nil, fmt.Errorf("secret %s/%s: %w", k.Namespace, k.Name, api.ErrNotFound)
	}
	return append([]byte{}, v.value...), nil
}

func (x fakeSecrets) List(_ context.Context, q api.SecretQuery) ([]api.SecretInfo, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	out := []api.SecretInfo{}
	for k, v := range x.b.secrets {
		if (q.Namespace == "" || k.Namespace == q.Namespace) && (q.Owners == nil || slices.Contains(q.Owners, k.Owner)) {
			out = append(out, v.info)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].Key, out[j].Key
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Owner < b.Owner
	})
	return out, nil
}

func (x fakeSecrets) Delete(_ context.Context, k api.SecretKey) (bool, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	_, ok := x.b.secrets[k]
	delete(x.b.secrets, k)
	return ok, nil
}

func (x fakeSecrets) Rename(_ context.Context, k api.SecretKey, name, by string) error {
	if err := checkSecretName(name); err != nil {
		return err
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	v, ok := x.b.secrets[k]
	if !ok {
		return fmt.Errorf("secret %s/%s: %w", k.Namespace, k.Name, api.ErrNotFound)
	}
	to := k
	to.Name = name
	if _, taken := x.b.secrets[to]; taken {
		return fmt.Errorf("there is a secret %s already: %w", name, api.ErrExists)
	}
	delete(x.b.secrets, k)
	v.info = api.SecretInfo{Key: to, UpdatedAt: time.Now(), UpdatedBy: by}
	x.b.secrets[to] = v
	return nil
}

// ---- storage

type fakeStorage struct{ b *FakeBackend }

func storageID(k api.StorageKey) string {
	return k.Namespace + "\x00" + string(k.Scope) + "\x00" + k.Owner + "\x00" + k.Key
}

func checkStorageKey(k api.StorageKey) error {
	switch k.Scope {
	case api.StorageGlobal:
		if k.Owner != "" {
			return fmt.Errorf("a global value has no owner: %w", api.ErrInvalid)
		}
	case api.StorageSpace, api.StorageUser:
		if k.Owner == "" {
			return fmt.Errorf("a %s value names its owner: %w", k.Scope, api.ErrInvalid)
		}
	default:
		return fmt.Errorf("scope %q is global, space or user: %w", k.Scope, api.ErrInvalid)
	}
	if k.Namespace == "" || len(k.Key) == 0 || len(k.Key) > 500 {
		return fmt.Errorf("a stored value has a namespace and a key of 1 to 500 bytes: %w", api.ErrInvalid)
	}
	return nil
}

func (x fakeStorage) Get(_ context.Context, k api.StorageKey) (*api.Entry, error) {
	if err := checkStorageKey(k); err != nil {
		return nil, err
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	e := x.b.stored[storageID(k)]
	if e == nil {
		return nil, nil
	}
	c := *e
	c.Value = cloneV(e.Value)
	return &c, nil
}

func (x fakeStorage) Set(_ context.Context, k api.StorageKey, v api.Value, ifRevision *uint64) (uint64, error) {
	if err := checkStorageKey(k); err != nil {
		return 0, err
	}
	b, err := dyn.Marshal(v)
	if err != nil {
		return 0, err
	}
	if len(b) > 1<<20 {
		return 0, fmt.Errorf("a stored value is at most 1 MiB: %w", api.ErrInvalid)
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	id := storageID(k)
	e := x.b.stored[id]
	var rev uint64
	if e != nil {
		rev = e.Revision
	}
	if ifRevision != nil && *ifRevision != rev {
		return 0, fmt.Errorf("%s is at revision %d, not %d: %w", k.Key, rev, *ifRevision, api.ErrConflict)
	}
	x.b.stored[id] = &api.Entry{Key: k.Key, Value: cloneV(v), Revision: rev + 1, UpdatedAt: time.Now()}
	return rev + 1, nil
}

func (x fakeStorage) Delete(_ context.Context, k api.StorageKey, ifRevision *uint64) (bool, error) {
	if err := checkStorageKey(k); err != nil {
		return false, err
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	id := storageID(k)
	e := x.b.stored[id]
	var rev uint64
	if e != nil {
		rev = e.Revision
	}
	if ifRevision != nil && *ifRevision != rev {
		return false, fmt.Errorf("%s is at revision %d, not %d: %w", k.Key, rev, *ifRevision, api.ErrConflict)
	}
	delete(x.b.stored, id)
	return e != nil, nil
}

func (x fakeStorage) List(_ context.Context, l api.StorageList) ([]api.Entry, string, error) {
	if err := checkStorageKey(api.StorageKey{Namespace: l.Namespace, Scope: l.Scope, Owner: l.Owner, Key: "-"}); err != nil {
		return nil, "", err
	}
	limit := l.Limit
	if limit <= 0 {
		limit = 100
	}
	limit = min(limit, 1000)
	prefix := storageID(api.StorageKey{Namespace: l.Namespace, Scope: l.Scope, Owner: l.Owner})
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	var out []api.Entry
	for id, e := range x.b.stored {
		if strings.HasPrefix(id, prefix) && strings.HasPrefix(e.Key, l.Prefix) && e.Key > l.After {
			c := *e
			c.Value = cloneV(e.Value)
			out = append(out, c)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Key < out[b].Key })
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = out[limit-1].Key
	}
	return out, next, nil
}

// ---- access

type fakeAccess struct{ b *FakeBackend }

func checkPrincipal(p string) error {
	if _, _, guest := api.GuestOf(p); p == "*" || guest {
		return nil
	}
	kind, id, ok := strings.Cut(p, ":")
	if !ok || id == "" || kind != "user" && kind != "group" && kind != "node" {
		return fmt.Errorf("%q is not a principal such as user:<sub>, group:<name>, node:<id>, peer:<hub>/user:<sub> or *: %w", p, api.ErrInvalid)
	}
	return nil
}

func (x fakeAccess) Grant(_ context.Context, g api.ResourceGrant) (api.ResourceGrant, error) {
	if err := jobs.CheckResource(g.Resource); err != nil {
		return g, err
	}
	if err := checkPrincipal(g.Principal); err != nil {
		return g, err
	}
	if g.Level < api.LevelView || g.Level > api.LevelManage {
		return g, fmt.Errorf("a level is view, use or manage: %w", api.ErrInvalid)
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	g.CreatedAt = time.Now()
	x.b.grants[[2]string{g.Resource, g.Principal}] = g
	return g, nil
}

func (x fakeAccess) Revoke(_ context.Context, resource, principal string) error {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	k := [2]string{resource, principal}
	if _, ok := x.b.grants[k]; !ok {
		return fmt.Errorf("no grant of %s on %s: %w", principal, resource, api.ErrNotFound)
	}
	delete(x.b.grants, k)
	return nil
}

func (x fakeAccess) on(resource string) []api.ResourceGrant {
	var out []api.ResourceGrant
	for k, g := range x.b.grants {
		if k[0] == resource {
			out = append(out, g)
		}
	}
	sortGrants(out)
	return out
}

func sortGrants(gs []api.ResourceGrant) {
	sort.Slice(gs, func(a, b int) bool {
		if gs[a].Resource != gs[b].Resource {
			return gs[a].Resource < gs[b].Resource
		}
		if gs[a].Level != gs[b].Level {
			return gs[a].Level > gs[b].Level
		}
		return gs[a].Principal < gs[b].Principal
	})
}

// MaxDepth bounds how far grants are inherited.
const maxDepth = 16

func (x fakeAccess) ancestors(resource string) []string {
	var out []string
	for r := x.b.parents[resource]; r != "" && len(out) < maxDepth; r = x.b.parents[r] {
		out = append(out, r)
	}
	return out
}

func (x fakeAccess) Grants(_ context.Context, resource string) (api.ResourceGrants, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	out := api.ResourceGrants{Owner: x.b.owners[resource], Grants: x.on(resource), Inherited: []api.ResourceGrant{}}
	if out.Grants == nil {
		out.Grants = []api.ResourceGrant{}
	}
	for _, a := range x.ancestors(resource) {
		out.Inherited = append(out.Inherited, x.on(a)...)
	}
	return out, nil
}

func (x fakeAccess) level(principal, resource string) api.Level {
	if principal == api.System.Principal {
		return api.LevelManage
	}
	ps := fakeUsers(x).principalsOf(principal)
	if has(ps, "group:"+api.AdminsGroup) {
		return api.LevelManage
	}
	best := api.LevelNone
	for _, r := range append([]string{resource}, x.ancestors(resource)...) {
		if o := x.b.owners[r]; o != "" && o == principal {
			return api.LevelManage
		}
		for _, p := range ps {
			if g, ok := x.b.grants[[2]string{r, p}]; ok && g.Level > best {
				best = g.Level
			}
		}
	}
	return best
}

func (x fakeAccess) Level(_ context.Context, principal, resource string) (api.Level, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	return x.level(principal, resource), nil
}

func (x fakeAccess) Filter(_ context.Context, principal string, resources []string, level api.Level) ([]string, error) {
	if len(resources) > 1000 {
		return nil, fmt.Errorf("filter at most 1000 resources: %w", api.ErrInvalid)
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	out := []string{}
	for _, r := range resources {
		if x.level(principal, r) >= level {
			out = append(out, r)
		}
	}
	return out, nil
}

func (x fakeAccess) SetOwner(_ context.Context, resource, principal string) error {
	if err := jobs.CheckResource(resource); err != nil {
		return err
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	if principal == "" {
		delete(x.b.owners, resource)
	} else {
		x.b.owners[resource] = principal
	}
	return nil
}

func (x fakeAccess) SetParent(_ context.Context, resource, parent string) error {
	if err := jobs.CheckResource(resource); err != nil {
		return err
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	if parent == "" {
		delete(x.b.parents, resource)
		return nil
	}
	if err := jobs.CheckResource(parent); err != nil {
		return err
	}
	for r := parent; r != ""; r = x.b.parents[r] {
		if r == resource {
			return fmt.Errorf("%s is inside %s already: %w", parent, resource, api.ErrInvalid)
		}
	}
	x.b.parents[resource] = parent
	return nil
}

func (x fakeAccess) Forget(_ context.Context, resource string) error {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	for k := range x.b.grants {
		if k[0] == resource {
			delete(x.b.grants, k)
		}
	}
	delete(x.b.owners, resource)
	delete(x.b.parents, resource)
	return nil
}

// ---- audit

type fakeAudit struct{ b *FakeBackend }

func (x fakeAudit) Record(_ context.Context, e api.AuditEntry) (uint64, error) {
	if e.Actor == "" || e.Action == "" {
		return 0, fmt.Errorf("an entry has an actor and an action: %w", api.ErrInvalid)
	}
	if err := checkValue(e.Details); err != nil {
		return 0, err
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	e.Seq, e.At, e.Details = uint64(len(x.b.audit))+1, time.Now(), cloneM(e.Details)
	if e.Details == nil {
		e.Details = api.Values{}
	}
	x.b.audit = append(x.b.audit, e)
	x.b.sig.Notify(signal.Audit)
	return e.Seq, nil
}

func matchAny(patterns []string, name string) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, p := range patterns {
		if events.Match(p, name) {
			return true
		}
	}
	return false
}

func (x fakeAudit) List(_ context.Context, q api.AuditQuery) (api.AuditPage, error) {
	var before uint64
	if q.After != "" {
		n, err := strconv.ParseUint(q.After, 10, 64)
		if err != nil {
			return api.AuditPage{}, fmt.Errorf("a bad cursor: %w", api.ErrInvalid)
		}
		before = n
	}
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	page := api.AuditPage{Entries: []api.AuditEntry{}}
	for i := len(x.b.audit) - 1; i >= 0; i-- {
		e := x.b.audit[i]
		if before > 0 && e.Seq >= before || q.Actor != "" && e.Actor != q.Actor || !matchAny(q.Actions, e.Action) ||
			q.Subject != "" && e.Subject != q.Subject || !q.Since.IsZero() && e.At.Before(q.Since) ||
			!q.Until.IsZero() && !e.At.Before(q.Until) || q.FailedOnly && e.Outcome == nil {
			continue
		}
		if len(page.Entries) == limit {
			page.Next = strconv.FormatUint(page.Entries[limit-1].Seq, 10)
			break
		}
		e.Details = cloneM(e.Details)
		page.Entries = append(page.Entries, e)
	}
	return page, nil
}

func (x fakeAudit) Since(_ context.Context, after uint64, actions []string, limit int) ([]api.AuditEntry, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	var out []api.AuditEntry
	for _, e := range x.b.audit {
		if e.Seq > after && matchAny(actions, e.Action) && len(out) < limit {
			e.Details = cloneM(e.Details)
			out = append(out, e)
		}
	}
	return out, nil
}

func (x fakeAudit) Head(_ context.Context) (uint64, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	return uint64(len(x.b.audit)), nil
}

func (x fakeAudit) Changed(ctx context.Context) <-chan struct{} {
	return x.b.sig.Subscribe(ctx, signal.Audit)
}

// ---- users

type fakeUsers struct{ b *FakeBackend }

func (x fakeUsers) view(u *api.User) api.User {
	c := *u
	c.Groups = [][16]byte{}
	for k := range x.b.members {
		if k[1] == u.ID {
			c.Groups = append(c.Groups, k[0])
		}
	}
	sort.Slice(c.Groups, func(a, b int) bool { return string(c.Groups[a][:]) < string(c.Groups[b][:]) })
	return c
}

func (x fakeUsers) byPrincipal(p string) *api.User {
	for _, u := range x.b.users {
		if u.Principal == p {
			return u
		}
	}
	return nil
}

func (x fakeUsers) admins() int {
	n := 0
	for k := range x.b.members {
		if k[0] == x.b.adminsID {
			n++
		}
	}
	return n
}

// SeenEvery is how often a person's last-seen time is written.
const seenEvery = time.Minute

func (x fakeUsers) Seen(_ context.Context, principal string) (api.User, error) {
	kind, sub, ok := strings.Cut(principal, ":")
	if !ok || kind != "user" || sub == "" {
		return api.User{}, fmt.Errorf("%q is not a person's principal: %w", principal, api.ErrInvalid)
	}
	sub, _ = api.PersonSubject(principal) // a person is named for their subject, not the issuer
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	now := time.Now()
	u := x.byPrincipal(principal)
	if u == nil {
		u = &api.User{ID: ids.New(), Principal: principal, Name: sub, CreatedAt: now, LastSeenAt: timep(now)}
		x.b.users[u.ID] = u
		if x.admins() == 0 {
			x.b.members[[2][16]byte{x.b.adminsID, u.ID}] = true
		}
	} else if u.LastSeenAt == nil || now.Sub(*u.LastSeenAt) > seenEvery {
		u.LastSeenAt = timep(now)
	}
	return x.view(u), nil
}

func (x fakeUsers) Record(_ context.Context, principal string, p api.Profile) (api.User, error) {
	kind, sub, ok := strings.Cut(principal, ":")
	if !ok || kind != "user" || sub == "" {
		return api.User{}, fmt.Errorf("%q is not a person's principal: %w", principal, api.ErrInvalid)
	}
	sub, _ = api.PersonSubject(principal) // a person is named for their subject, not the issuer
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	u := x.byPrincipal(principal)
	if u == nil {
		u = &api.User{ID: ids.New(), Principal: principal, Name: sub, CreatedAt: time.Now()}
		x.b.users[u.ID] = u
	}
	if p.Name != "" {
		u.Name = p.Name
	}
	if p.Login != "" {
		u.Login = p.Login
	}
	if p.Email != "" {
		u.Email = p.Email
	}
	return x.view(u), nil
}

func (x fakeUsers) Ensure(_ context.Context, principal string, p api.Profile) (api.User, error) {
	sub, ok := api.PersonSubject(principal)
	if !ok {
		return api.User{}, fmt.Errorf("%q is not a person's principal: %w", principal, api.ErrInvalid)
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	u := x.byPrincipal(principal)
	if u == nil {
		u = &api.User{ID: ids.New(), Principal: principal, Name: cmp.Or(p.Name, sub), Email: p.Email, CreatedAt: time.Now()}
		x.b.users[u.ID] = u
	}
	return x.view(u), nil
}

func (x fakeUsers) Get(_ context.Context, id [16]byte) (api.User, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	u := x.b.users[id]
	if u == nil {
		return api.User{}, fmt.Errorf("person %s: %w", ids.Hex(id), api.ErrNotFound)
	}
	return x.view(u), nil
}

func (x fakeUsers) GetByPrincipal(_ context.Context, p string) (api.User, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	u := x.byPrincipal(p)
	if u == nil {
		return api.User{}, fmt.Errorf("person %s: %w", p, api.ErrNotFound)
	}
	return x.view(u), nil
}

func (x fakeUsers) sorted() []*api.User {
	all := make([]*api.User, 0, len(x.b.users))
	for _, u := range x.b.users {
		all = append(all, u)
	}
	sort.Slice(all, func(a, b int) bool { return string(all[a].ID[:]) < string(all[b].ID[:]) })
	return all
}

func (x fakeUsers) List(_ context.Context, q api.UserQuery) (api.UserPage, error) {
	var after [16]byte
	if q.After != "" {
		a, ok := ids.Parse(q.After)
		if !ok {
			return api.UserPage{}, fmt.Errorf("a bad cursor: %w", api.ErrInvalid)
		}
		after = a
	}
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	page := api.UserPage{Users: []api.User{}}
	for _, u := range x.sorted() {
		if q.After != "" && string(u.ID[:]) <= string(after[:]) || u.Disabled && !q.IncludeDisabled {
			continue
		}
		if len(page.Users) == limit {
			page.Next = ids.Hex(page.Users[limit-1].ID)
			break
		}
		page.Users = append(page.Users, x.view(u))
	}
	return page, nil
}

func (x fakeUsers) Search(_ context.Context, text string, limit int) ([]api.User, error) {
	if limit <= 0 || limit > 100 {
		limit = 10
	}
	words := strings.Fields(strings.ToLower(text))
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	out := []api.User{}
	for _, u := range x.sorted() {
		if u.Disabled {
			continue
		}
		hay := strings.ToLower(u.Handle + " " + u.Name + " " + u.Login + " " + u.Email)
		all := len(words) > 0
		for _, w := range words {
			all = all && strings.Contains(hay, w)
		}
		if all && len(out) < limit {
			out = append(out, x.view(u))
		}
	}
	return out, nil
}

func (x fakeUsers) SetProfile(_ context.Context, id [16]byte, ch api.ProfileChange) (api.User, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	u := x.b.users[id]
	if u == nil {
		return api.User{}, api.ErrNotFound
	}
	if ch.Name != nil {
		n, err := api.CheckName(*ch.Name)
		if err != nil {
			return api.User{}, err
		}
		u.Name = n
	}
	if ch.Handle != nil {
		for _, o := range x.b.users {
			if o != u && *ch.Handle != "" && o.Handle == *ch.Handle {
				return api.User{}, api.ErrExists
			}
		}
		u.Handle = *ch.Handle
	}
	if ch.Pronouns != nil {
		u.Pronouns = *ch.Pronouns
	}
	if ch.Avatar != nil {
		u.Avatar = nil
		if *ch.Avatar != ([16]byte{}) {
			a := *ch.Avatar
			u.Avatar = &a
		}
	}
	return x.view(u), nil
}

func (x fakeUsers) IsAvatar(_ context.Context, blob [16]byte) (bool, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	for _, u := range x.b.users {
		if u.Avatar != nil && *u.Avatar == blob {
			return true, nil
		}
	}
	return false, nil
}

func (x fakeUsers) SetDisabled(_ context.Context, id [16]byte, disabled bool) (api.User, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	u := x.b.users[id]
	if u == nil {
		return api.User{}, fmt.Errorf("person %s: %w", ids.Hex(id), api.ErrNotFound)
	}
	if disabled && !u.Disabled && x.b.members[[2][16]byte{x.b.adminsID, id}] {
		enabled := 0
		for k := range x.b.members {
			if k[0] == x.b.adminsID && !x.b.users[k[1]].Disabled {
				enabled++
			}
		}
		if enabled <= 1 {
			return api.User{}, fmt.Errorf("they are the last administrator: %w", api.ErrPrecondition)
		}
	}
	u.Disabled = disabled
	return x.view(u), nil
}

func (x fakeUsers) IsAdmin(_ context.Context, principal string) (bool, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	u := x.byPrincipal(principal)
	return u != nil && !u.Disabled && x.b.members[[2][16]byte{x.b.adminsID, u.ID}], nil
}

func (x fakeUsers) principalsOf(principal string) []string {
	out := []string{principal}
	if u := x.byPrincipal(principal); u != nil && !u.Disabled {
		for k := range x.b.members {
			if k[1] == u.ID {
				out = append(out, x.b.groups[k[0]].Principal)
			}
		}
	}
	if strings.HasPrefix(principal, "user:") || strings.HasPrefix(principal, "node:") {
		out = append(out, "*")
	}
	sort.Strings(out[1:])
	return out
}

func (x fakeUsers) PrincipalsOf(_ context.Context, principal string) ([]string, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	return x.principalsOf(principal), nil
}

func (x fakeUsers) group(g *api.Group) api.Group {
	c := *g
	c.Members = 0
	for k := range x.b.members {
		if k[0] == g.ID {
			c.Members++
		}
	}
	return c
}

func (x fakeUsers) Groups(_ context.Context) ([]api.Group, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	out := []api.Group{}
	for _, g := range x.b.groups {
		out = append(out, x.group(g))
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

// CheckGroupName checks a group's name: lowercase letters, digits, - and
// _, up to 63.
func CheckGroupName(name string) error { return names.Group(name) }

func (x fakeUsers) CreateGroup(_ context.Context, name, description string) (api.Group, error) {
	if err := CheckGroupName(name); err != nil {
		return api.Group{}, err
	}
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	for _, g := range x.b.groups {
		if g.Name == name {
			return api.Group{}, fmt.Errorf("group %s: %w", name, api.ErrExists)
		}
	}
	g := &api.Group{ID: ids.New(), Principal: "group:" + name, Name: name, Description: description}
	x.b.groups[g.ID] = g
	return *g, nil
}

func (x fakeUsers) DeleteGroup(_ context.Context, id [16]byte) error {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	g := x.b.groups[id]
	if g == nil {
		return nil
	}
	if g.Builtin {
		return fmt.Errorf("group %s is built in: %w", g.Name, api.ErrPrecondition)
	}
	delete(x.b.groups, id)
	for k := range x.b.members {
		if k[0] == id {
			delete(x.b.members, k)
		}
	}
	for k := range x.b.grants {
		if k[1] == g.Principal {
			delete(x.b.grants, k)
		}
	}
	return nil
}

func (x fakeUsers) AddMember(_ context.Context, group, user [16]byte) error {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	if x.b.groups[group] == nil {
		return fmt.Errorf("group %s: %w", ids.Hex(group), api.ErrNotFound)
	}
	if x.b.users[user] == nil {
		return fmt.Errorf("person %s: %w", ids.Hex(user), api.ErrNotFound)
	}
	x.b.members[[2][16]byte{group, user}] = true
	return nil
}

func (x fakeUsers) RemoveMember(_ context.Context, group, user [16]byte) error {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	k := [2][16]byte{group, user}
	if !x.b.members[k] {
		return nil
	}
	if group == x.b.adminsID && x.admins() <= 1 {
		return fmt.Errorf("they are the last administrator: %w", api.ErrPrecondition)
	}
	delete(x.b.members, k)
	return nil
}

func (x fakeUsers) Members(_ context.Context, group [16]byte) ([]api.User, error) {
	x.b.mu.Lock()
	defer x.b.mu.Unlock()
	if x.b.groups[group] == nil {
		return nil, fmt.Errorf("group %s: %w", ids.Hex(group), api.ErrNotFound)
	}
	out := []api.User{}
	for _, u := range x.sorted() {
		if x.b.members[[2][16]byte{group, u.ID}] {
			out = append(out, x.view(u))
		}
	}
	return out, nil
}
