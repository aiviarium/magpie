package facets

import (
	"context"
	"encoding/hex"
	"errors"
	"time"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
)

type jobsFacet struct{ base }

func buildJobs(d Deps) (*node.Facet, error) {
	f := &jobsFacet{newBase(d, interfaces.Jobs, "rookery.jobs")}
	return f.bind(interfaces.Jobs, "rookery.jobs", map[string]handler{
		"Jobs.get":       f.get,
		"Jobs.list":      f.list,
		"Jobs.watch":     f.watch,
		"Jobs.log":       f.log,
		"Jobs.cancel":    f.cancel,
		"Jobs.retry":     f.retry,
		"Jobs.enqueue":   f.enqueue,
		"Leases.acquire": f.acquire,
		"Leases.renew":   f.renew,
		"Leases.release": f.release,
		"Leases.inspect": f.inspect,
	})
}

func (f *jobsFacet) jobOut(j api.Job) value.Struct {
	m := map[string]any{
		"id": value.UUID(j.ID), "kind": j.Kind, "subject": opt(j.Subject), "state": f.t.Enum("JobState." + string(j.State)),
		"params": f.valuesOut(j.Params), "failure": f.failureOut(j.Failure), "progress": f.progressOut(j.Progress),
		"attempt": uint64(j.Attempt), "maxAttempts": uint64(j.MaxAttempts), "cancelRequested": j.CancelRequested,
		"logSize": j.LogSize, "createdAt": j.CreatedAt, "createdBy": j.CreatedBy,
		"runAt": optTime(j.RunAt), "startedAt": optTime(j.StartedAt), "finishedAt": optTime(j.FinishedAt),
	}
	if j.State == api.JobSucceeded {
		m["result"] = f.valueOut(j.Result)
	}
	if j.Parent != nil {
		m["parent"] = value.UUID(*j.Parent)
	}
	return f.mustStruct("Job", m)
}

func (f *jobsFacet) refOut(j api.Job) value.Struct {
	return f.mustStruct("JobRef", map[string]any{"id": value.UUID(j.ID), "kind": j.Kind, "subject": opt(j.Subject)})
}

func (f *jobsFacet) logItemOut(it api.LogItem) value.Struct {
	m := map[string]any{"seq": it.Seq, "at": it.At, "level": f.logLevel(it.Level), "text": it.Text}
	if len(it.Fields) > 0 {
		m["fields"] = f.valuesOut(it.Fields)
	}
	return f.mustStruct("LogItem", m)
}

// sees is whether the caller may see a job: their own, one on a subject
// they may view, or any for an administrator.
func (f *jobsFacet) sees(ctx context.Context, c caller, j api.Job) (bool, error) {
	if c.admin || j.CreatedBy == c.Principal {
		return true, nil
	}
	if j.Subject == "" {
		return false, nil
	}
	l, err := f.level(ctx, c, j.Subject)
	return l >= api.LevelView, err
}

// manages is whether the caller may cancel or retry a job.
func (f *jobsFacet) manages(ctx context.Context, c caller, j api.Job) (bool, error) {
	if c.admin || j.CreatedBy == c.Principal {
		return true, nil
	}
	if j.Subject == "" {
		return false, nil
	}
	l, err := f.level(ctx, c, j.Subject)
	return l >= api.LevelManage, err
}

func (f *jobsFacet) notFound(id [16]byte) error {
	return f.t.NotFound("job", hex.EncodeToString(id[:]))
}

// visible gets a job the caller may see; not_found for others, so as not
// to tell what exists.
func (f *jobsFacet) visible(ctx context.Context, c caller, id [16]byte) (api.Job, error) {
	j, err := f.d.Platform.Jobs().Get(ctx, id)
	if errors.Is(err, api.ErrNotFound) {
		return j, f.notFound(id)
	}
	if err != nil {
		return j, err
	}
	ok, err := f.sees(ctx, c, j)
	if err != nil {
		return j, err
	}
	if !ok {
		return j, f.notFound(id)
	}
	return j, nil
}

func (f *jobsFacet) idInput(call *session.ServerCall) ([16]byte, error) {
	in, err := call.Input()
	if err != nil {
		return [16]byte{}, err
	}
	id, ok := uuidIn(in)
	if !ok {
		return id, invalid("a job id is a UUID")
	}
	return id, nil
}

func (f *jobsFacet) get(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	id, err := f.idInput(call)
	if err != nil {
		return nil, err
	}
	j, err := f.visible(ctx, c, id)
	if err != nil {
		return nil, err
	}
	return f.jobOut(j), nil
}

func (f *jobsFacet) list(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "JobQuery")
	if err != nil {
		return nil, err
	}
	q := api.JobQuery{Kinds: strings_(sval.List(in, "kinds")), Subject: sval.String(in, "subject"),
		CreatedBy: sval.String(in, "createdBy"), Limit: int(sval.Uint(in, "limit")), After: cursorIn(in["after"])}
	for _, s := range sval.List(in, "states") {
		q.States = append(q.States, api.JobState(f.t.EnumName(s)))
	}
	if p, ok := uuidIn(in["parent"]); ok {
		q.Parent = &p
	}
	page, err := f.d.Platform.Jobs().List(ctx, q)
	if err != nil {
		return nil, err
	}
	jobs := []any{}
	for _, j := range page.Jobs {
		ok, err := f.sees(ctx, c, j)
		if err != nil {
			return nil, err
		}
		if ok {
			jobs = append(jobs, f.jobOut(j))
		}
	}
	return f.mustStruct("JobPage", map[string]any{"jobs": jobs, "next": cursorOut(page.Next)}), nil
}

func (f *jobsFacet) event(variant string, v any) value.Union {
	return f.t.MustUnion("JobEvent", variant, v)
}

func (f *jobsFacet) watch(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "WatchJob")
	if err != nil {
		return nil, err
	}
	id, ok := uuidIn(in["id"])
	if !ok {
		return nil, invalid("a job id is a UUID")
	}
	withLog := in["log"] == true
	after := sval.Uint(in, "after")
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Subscribe before the first read, so no change falls between.
	changed := f.d.Platform.Jobs().Changed(ctx, id)
	j, err := f.visible(ctx, c, id)
	if err != nil {
		return nil, err
	}
	if err := call.Send(ctx, f.event("state", f.jobOut(j))); err != nil {
		return nil, err
	}
	last := j
	for {
		if withLog {
			for {
				items, err := f.d.Platform.Jobs().Log(ctx, id, after, 500)
				if err != nil {
					return nil, err
				}
				for _, it := range items {
					if err := call.Send(ctx, f.event("log", f.logItemOut(it))); err != nil {
						return nil, err
					}
					after = it.Seq
				}
				if len(items) < 500 {
					break
				}
			}
		}
		if j.State.Done() {
			return nil, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
		if j, err = f.d.Platform.Jobs().Get(ctx, id); err != nil {
			return nil, err
		}
		if j.State != last.State || j.Attempt != last.Attempt || j.CancelRequested != last.CancelRequested {
			if err := call.Send(ctx, f.event("state", f.jobOut(j))); err != nil {
				return nil, err
			}
		} else if j.Progress != nil && (last.Progress == nil || *j.Progress != *last.Progress) {
			if err := call.Send(ctx, f.event("progress", f.progressOut(j.Progress))); err != nil {
				return nil, err
			}
		}
		last = j
	}
}

func (f *jobsFacet) log(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "LogRequest")
	if err != nil {
		return nil, err
	}
	id, ok := uuidIn(in["id"])
	if !ok {
		return nil, invalid("a job id is a UUID")
	}
	j, err := f.visible(ctx, c, id)
	if err != nil {
		return nil, err
	}
	limit := int(min(sval.Uint(in, "limit"), 1000))
	items, err := f.d.Platform.Jobs().Log(ctx, id, sval.Uint(in, "after"), limit)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(items))
	for i, it := range items {
		out[i] = f.logItemOut(it)
	}
	return f.mustStruct("LogPage", map[string]any{"items": out, "state": f.t.Enum("JobState." + string(j.State))}), nil
}

func (f *jobsFacet) managed(ctx context.Context, call *session.ServerCall, c caller) (api.Job, error) {
	id, err := f.idInput(call)
	if err != nil {
		return api.Job{}, err
	}
	j, err := f.visible(ctx, c, id)
	if err != nil {
		return j, err
	}
	ok, err := f.manages(ctx, c, j)
	if err != nil {
		return j, err
	}
	if !ok {
		return j, f.denied(j.Subject, api.LevelManage)
	}
	return j, nil
}

func (f *jobsFacet) cancel(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	j, err := f.managed(ctx, call, c)
	if err != nil {
		return nil, err
	}
	j, err = f.d.Platform.Jobs().Cancel(ctx, j.ID)
	if err != nil {
		return nil, err
	}
	return f.jobOut(j), nil
}

func (f *jobsFacet) retry(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	j, err := f.managed(ctx, call, c)
	if err != nil {
		return nil, err
	}
	j, err = f.d.Platform.Jobs().Retry(ctx, j.ID, c.Principal)
	if err != nil {
		return nil, err
	}
	return f.refOut(j), nil
}

func (f *jobsFacet) enqueue(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "Enqueue")
	if err != nil {
		return nil, err
	}
	n := api.NewJob{Kind: sval.String(in, "kind"), Subject: sval.String(in, "subject"),
		IdempotencyKey: sval.String(in, "idempotencyKey"), RunAt: timeIn(in["runAt"]),
		MaxAttempts: int(min(sval.Uint(in, "maxAttempts"), 1000)), CreatedBy: c.Principal}
	if err := c.own("job kind", n.Kind); err != nil {
		return nil, err
	}
	if n.Params, err = f.valuesIn(in["params"]); err != nil {
		return nil, err
	}
	if n.Subject != "" {
		if err := f.need(ctx, c, n.Subject, api.LevelUse); err != nil {
			return nil, err
		}
	}
	j, err := f.d.Platform.Jobs().Enqueue(ctx, n)
	if err != nil {
		return nil, err
	}
	return f.refOut(j), nil
}

// ---- leases

// holderOf is how a lease's holder is kept: the caller's principal, then
// the holder it names, so only the caller renews or releases it.
func holderOf(c caller, holder string) string { return c.Principal + "/" + holder }

func (f *jobsFacet) leaseOut(l api.FencedLease) value.Struct {
	return f.mustStruct("Lease", map[string]any{"name": l.Name, "holder": l.Holder, "fence": l.Fence, "expiresAt": l.ExpiresAt})
}

func leaseTTL(ms uint64) (time.Duration, error) {
	if ms == 0 {
		return 0, invalid("a lease lasts at least a millisecond")
	}
	return millis(ms), nil
}

func (f *jobsFacet) acquire(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "LeaseRequest")
	if err != nil {
		return nil, err
	}
	name := sval.String(in, "name")
	if err := c.own("lease", name); err != nil {
		return nil, err
	}
	ttl, err := leaseTTL(sval.Uint(in, "ttlMs"))
	if err != nil {
		return nil, err
	}
	l, err := f.d.Platform.Leases().Acquire(ctx, name, holderOf(c, sval.String(in, "holder")), ttl)
	if err != nil {
		return nil, err
	}
	return f.leaseOut(l), nil
}

// held is the caller's lease at a fence.
func (f *jobsFacet) held(ctx context.Context, c caller, name string, fence uint64) (*api.FencedLease, error) {
	if err := c.own("lease", name); err != nil {
		return nil, err
	}
	l, err := f.d.Platform.Leases().Inspect(ctx, name)
	if err != nil {
		return nil, err
	}
	if l == nil || l.Fence != fence || len(l.Holder) <= len(c.Principal) || l.Holder[:len(c.Principal)+1] != c.Principal+"/" {
		return nil, nil
	}
	return l, nil
}

func (f *jobsFacet) renew(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "LeaseRenew")
	if err != nil {
		return nil, err
	}
	name, fence := sval.String(in, "name"), sval.Uint(in, "fence")
	ttl, err := leaseTTL(sval.Uint(in, "ttlMs"))
	if err != nil {
		return nil, err
	}
	l, err := f.held(ctx, c, name, fence)
	if err != nil {
		return nil, err
	}
	if l == nil {
		return nil, session.Errorf(status.Aborted, "lease %s at fence %d is not the caller's any more", name, fence)
	}
	nl, err := f.d.Platform.Leases().Renew(ctx, name, l.Holder, fence, ttl)
	if err != nil {
		return nil, err
	}
	return f.leaseOut(nl), nil
}

func (f *jobsFacet) release(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "LeaseRelease")
	if err != nil {
		return nil, err
	}
	name, fence := sval.String(in, "name"), sval.Uint(in, "fence")
	l, err := f.held(ctx, c, name, fence)
	if err != nil || l == nil {
		return nil, err
	}
	return nil, f.d.Platform.Leases().Release(ctx, name, l.Holder, fence)
}

func (f *jobsFacet) inspect(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	name, _ := in.(string)
	if err := c.own("lease", name); err != nil {
		return nil, err
	}
	l, err := f.d.Platform.Leases().Inspect(ctx, name)
	if err != nil {
		return nil, err
	}
	m := map[string]any{"name": name}
	if l != nil {
		m["lease"] = f.leaseOut(*l)
	}
	return f.mustStruct("LeaseState", m), nil
}
