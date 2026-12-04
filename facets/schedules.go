package facets

import (
	"context"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/schedules"
)

// rookery.schedules: a caller sees and changes the schedules of its own
// namespace, which start jobs of its own kinds as the caller; an
// administrator those of every namespace, and makes schedules of any
// kind in rookery's.
type schedulesFacet struct{ base }

func buildSchedules(d Deps) (*node.Facet, error) {
	if d.Schedules == nil {
		return nil, nil
	}
	f := &schedulesFacet{newBase(d, interfaces.Schedules, "rookery.schedules")}
	return f.bind(interfaces.Schedules, "rookery.schedules", map[string]handler{
		"Schedules.list":   f.list,
		"Schedules.get":    f.get,
		"Schedules.create": f.create,
		"Schedules.update": f.update,
		"Schedules.remove": f.remove,
		"Schedules.fire":   f.fire,
	})
}

// principal is who a caller's jobs run as.
func (c caller) principal() string {
	if c.Principal == "" && c.Plugin != "" {
		return "plugin:" + c.Plugin
	}
	return c.Principal
}

func (f *schedulesFacet) out(x schedules.Schedule) value.Struct {
	var when value.Union
	if x.When.Every > 0 {
		when = f.t.MustUnion("When", "every", x.When.Every)
	} else {
		when = f.t.MustUnion("When", "cron", f.mustStruct("Cron", map[string]any{"expr": x.When.Cron, "timezone": opt(x.When.Timezone)}))
	}
	job := map[string]any{"kind": x.Job.Kind, "params": f.valuesOut(x.Job.Params), "subject": opt(x.Job.Subject)}
	if x.Job.MaxAttempts > 0 {
		job["maxAttempts"] = uint64(x.Job.MaxAttempts)
	}
	m := map[string]any{"id": value.UUID(x.ID), "name": x.Name, "namespace": x.Namespace, "when": when,
		"missed": f.t.Enum("Missed." + x.Missed), "job": f.mustStruct("JobSpec", job), "enabled": x.Enabled,
		"nextAt": optTime(x.NextAt), "lastAt": optTime(x.LastAt), "createdBy": x.CreatedBy}
	if !x.Enabled {
		m["nextAt"] = nil
	}
	if x.LastJob != nil {
		m["lastJob"] = value.UUID(*x.LastJob)
	}
	return f.mustStruct("ScheduleInfo", m)
}

func (f *schedulesFacet) whenIn(v any) (schedules.When, error) {
	name, x := f.t.Variant("When", v)
	switch name {
	case "every":
		n, _ := x.(uint64)
		if n == 0 {
			return schedules.When{}, invalid("an interval is at least a second")
		}
		return schedules.When{Every: n}, nil
	case "cron":
		m, err := f.t.Fields("Cron", x)
		if err != nil {
			return schedules.When{}, err
		}
		return schedules.When{Cron: sval.String(m, "expr"), Timezone: sval.String(m, "timezone")}, nil
	}
	return schedules.When{}, invalid("a schedule fires by cron or every so many seconds")
}

func (f *schedulesFacet) jobIn(v any) (schedules.Job, error) {
	m, err := f.t.Fields("JobSpec", v)
	if err != nil {
		return schedules.Job{}, err
	}
	p, err := f.valuesIn(m["params"])
	if err != nil {
		return schedules.Job{}, err
	}
	return schedules.Job{Kind: sval.String(m, "kind"), Params: p, Subject: sval.String(m, "subject"),
		MaxAttempts: int(min(sval.Uint(m, "maxAttempts"), 1000))}, nil
}

func (f *schedulesFacet) missedIn(v any) (string, error) {
	switch n := f.t.EnumName(v); n {
	case schedules.MissedSkip, schedules.MissedOnce, schedules.MissedAll:
		return n, nil
	}
	return "", invalid("missed is skip, once or all")
}

func (f *schedulesFacet) idIn(call *session.ServerCall) ([16]byte, error) {
	in, err := call.Input()
	if err != nil {
		return [16]byte{}, err
	}
	id, ok := uuidIn(in)
	if !ok {
		return id, invalid("a schedule's id is a UUID")
	}
	return id, nil
}

func (f *schedulesFacet) list(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "ScheduleQuery")
	if err != nil {
		return nil, err
	}
	ns := c.namespace()
	if want := sval.String(in, "namespace"); want != "" {
		if ns != "" && want != ns {
			return []any{}, nil
		}
		ns = want
	}
	xs, err := f.d.Schedules.List(ctx, ns)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(xs))
	for i, x := range xs {
		out[i] = f.out(x)
	}
	return out, nil
}

func (f *schedulesFacet) get(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	id, err := f.idIn(call)
	if err != nil {
		return nil, err
	}
	x, err := f.d.Schedules.Get(ctx, c.namespace(), id)
	if err != nil {
		return nil, err
	}
	return f.out(x), nil
}

func (f *schedulesFacet) create(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "CreateSchedule")
	if err != nil {
		return nil, err
	}
	n := schedules.New{Name: sval.String(in, "name"), Missed: schedules.MissedSkip}
	if n.When, err = f.whenIn(in["when"]); err != nil {
		return nil, err
	}
	if in["missed"] != nil {
		if n.Missed, err = f.missedIn(in["missed"]); err != nil {
			return nil, err
		}
	}
	if n.Job, err = f.jobIn(in["job"]); err != nil {
		return nil, err
	}
	if n.Job.Subject != "" {
		if err := f.need(ctx, c, n.Job.Subject, api.LevelUse); err != nil {
			return nil, err
		}
	}
	if e, ok := in["enabled"].(bool); ok {
		n.Enabled = &e
	}
	x, err := f.d.Schedules.Create(ctx, c.namespace(), c.principal(), n)
	if err != nil {
		return nil, err
	}
	return f.out(x), nil
}

func (f *schedulesFacet) update(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "UpdateSchedule")
	if err != nil {
		return nil, err
	}
	id, ok := uuidIn(in["id"])
	if !ok {
		return nil, invalid("a schedule's id is a UUID")
	}
	var ch schedules.Changes
	if in["when"] != nil {
		w, err := f.whenIn(in["when"])
		if err != nil {
			return nil, err
		}
		ch.When = &w
	}
	if in["missed"] != nil {
		m, err := f.missedIn(in["missed"])
		if err != nil {
			return nil, err
		}
		ch.Missed = &m
	}
	if in["job"] != nil {
		j, err := f.jobIn(in["job"])
		if err != nil {
			return nil, err
		}
		if j.Subject != "" {
			if err := f.need(ctx, c, j.Subject, api.LevelUse); err != nil {
				return nil, err
			}
		}
		ch.Job = &j
	}
	if e, ok := in["enabled"].(bool); ok {
		ch.Enabled = &e
	}
	x, err := f.d.Schedules.Update(ctx, c.namespace(), id, ch)
	if err != nil {
		return nil, err
	}
	return f.out(x), nil
}

func (f *schedulesFacet) remove(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	id, err := f.idIn(call)
	if err != nil {
		return nil, err
	}
	x, err := f.d.Schedules.Get(ctx, "", id)
	if err != nil {
		return nil, nil // already gone
	}
	if ns := c.namespace(); ns != "" && x.Namespace != ns {
		return nil, session.Errorf(status.PermissionDenied, "the schedule is %s's", x.Namespace)
	}
	return nil, f.d.Schedules.Remove(ctx, c.namespace(), id)
}

func (f *schedulesFacet) fire(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	id, err := f.idIn(call)
	if err != nil {
		return nil, err
	}
	j, err := f.d.Schedules.Fire(ctx, c.namespace(), id)
	if err != nil {
		return nil, err
	}
	return f.mustStruct("JobRef", map[string]any{"id": value.UUID(j.ID), "kind": j.Kind, "subject": opt(j.Subject)}), nil
}
