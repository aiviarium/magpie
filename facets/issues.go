package facets

import (
	"context"
	"errors"
	"slices"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/ids"
	"github.com/aiviarium/rookery/platform/issues"
)

// rookery.issues: an issue's access is its space's. View reads issues,
// comments, labels, cycles, shared views and activity, and watches; use
// makes and changes issues, comments, relates and keeps personal views;
// manage deletes issues, keeps labels, cycles and shared views, and
// deletes others' comments. issues.Issues keeps the records.
type issuesFacet struct{ base }

func buildIssues(d Deps) (*node.Facet, error) {
	if d.Issues == nil {
		return nil, nil
	}
	f := &issuesFacet{newBase(d, interfaces.Issues, "rookery.issues")}
	return f.bind(interfaces.Issues, "rookery.issues", map[string]handler{
		"Issues.create":          f.create,
		"Issues.get":             f.get,
		"Issues.update":          f.update,
		"Issues.move":            f.move,
		"Issues.delete":          f.delete,
		"Issues.list":            f.list,
		"Issues.watch":           f.watch,
		"Issues.relate":          f.relate,
		"Issues.unrelate":        f.unrelate,
		"Issues.subscribe":       f.subscribe,
		"Issues.unsubscribe":     f.unsubscribe,
		"Issues.history":         f.history,
		"Issues.states":          f.states,
		"Comments.comment":       f.comment,
		"Comments.editComment":   f.editComment,
		"Comments.deleteComment": f.deleteComment,
		"Comments.comments":      f.comments,
		"Labels.labels":          f.labels,
		"Labels.createLabel":     f.createLabel,
		"Labels.updateLabel":     f.updateLabel,
		"Labels.deleteLabel":     f.deleteLabel,
		"Cycles.cycles":          f.cycles,
		"Cycles.createCycle":     f.createCycle,
		"Cycles.updateCycle":     f.updateCycle,
		"Cycles.deleteCycle":     f.deleteCycle,
		"Views.views":            f.views,
		"Views.saveView":         f.saveView,
		"Views.deleteView":       f.deleteView,
	})
}

// ---- access

// spaceLevel is the caller's level on a space; a space they don't see is
// not found.
func (f *issuesFacet) spaceLevel(ctx context.Context, c caller, space [16]byte, need api.Level) (api.Level, error) {
	uri := issues.SpaceURI(space)
	l, err := f.level(ctx, c, uri)
	if err != nil {
		return 0, err
	}
	if l < api.LevelView {
		return 0, f.t.NotFound("space", ids.Hex(space))
	}
	if l < need {
		return l, f.denied(uri, need)
	}
	return l, nil
}

// open is an issue the caller holds at least need on, with their level.
func (f *issuesFacet) open(ctx context.Context, c caller, id [16]byte, need api.Level) (issues.Issue, api.Level, error) {
	i, err := f.d.Issues.Get(ctx, id)
	if errors.Is(err, api.ErrNotFound) {
		return i, 0, f.t.NotFound("issue", ids.Hex(id))
	}
	if err != nil {
		return i, 0, err
	}
	l, err := f.level(ctx, c, issues.SpaceURI(i.Space))
	if err != nil {
		return i, 0, err
	}
	if l < api.LevelView {
		return i, 0, f.t.NotFound("issue", ids.Hex(id))
	}
	if l < need {
		return i, l, f.denied(i.URI(), need)
	}
	return i, l, nil
}

func (f *issuesFacet) openIn(ctx context.Context, c caller, v any, need api.Level) (issues.Issue, api.Level, error) {
	id, ok := uuidIn(v)
	if !ok {
		return issues.Issue{}, 0, invalid("an issue's id is a UUID")
	}
	return f.open(ctx, c, id, need)
}

// viewable are the spaces with a key among want (all of them, when want
// is empty) that the caller may view.
func (f *issuesFacet) viewable(ctx context.Context, c caller, want [][16]byte) ([][16]byte, error) {
	all, err := f.d.Issues.KeyedSpaces(ctx)
	if err != nil {
		return nil, err
	}
	if len(want) > 0 {
		all = slices.DeleteFunc(all, func(id [16]byte) bool { return !slices.Contains(want, id) })
	}
	if c.admin || len(all) == 0 {
		return all, nil
	}
	principal := c.Principal
	if c.Plugin != "" && c.Principal == "" {
		principal = "plugin:" + c.Plugin
	}
	uris := make([]string, len(all))
	for n, id := range all {
		uris[n] = issues.SpaceURI(id)
	}
	ok, err := f.d.Platform.Access().Filter(ctx, principal, uris, api.LevelView)
	if err != nil {
		return nil, err
	}
	out := make([][16]byte, 0, len(ok))
	for n, u := range uris {
		if slices.Contains(ok, u) {
			out = append(out, all[n])
		}
	}
	return out, nil
}

// ---- values

func (f *issuesFacet) priorityIn(v any) (int, error) {
	n := slices.Index(issues.Priorities, f.t.EnumName(v))
	if n < 0 {
		return 0, invalid("a priority is none, urgent, high, medium or low")
	}
	return n, nil
}

// issueOut is an issue as the caller sees it, at their level l on its
// space. Its relations to issues of spaces they don't see are left out,
// so an issue's key doesn't reach those who may not view it.
func (f *issuesFacet) issueOut(ctx context.Context, i issues.Issue, l api.Level, c caller) value.Struct {
	sees := map[[16]byte]bool{i.Space: true}
	rels := make([]any, 0, len(i.Relations))
	for _, r := range i.Relations {
		ok, known := sees[r.Space]
		if !known {
			ol, err := f.level(ctx, c, issues.SpaceURI(r.Space))
			ok = err == nil && ol >= api.LevelView
			sees[r.Space] = ok
		}
		if ok {
			rels = append(rels, f.mustStruct("Relation", map[string]any{"kind": f.t.Enum("RelationKind." + r.Kind), "issue": value.UUID(r.Issue), "key": r.Key}))
		}
	}
	category := i.Category
	if !slices.Contains(issues.Categories, category) {
		category = issues.CategoryUnstarted
	}
	m := map[string]any{"id": value.UUID(i.ID), "uri": i.URI(), "key": i.Key(), "number": uint64(i.Number), "space": value.UUID(i.Space),
		"title": i.Title, "state": i.State, "category": f.t.Enum("StateCategory." + category),
		"priority": f.t.Enum("Priority." + issues.Priorities[i.Priority]), "due": opt(i.Due), "rank": i.Rank,
		"assignees": toAnyStrings(i.Assignees), "labels": uuidsOut(i.Labels), "relations": rels,
		"subscribed": i.Subscribed(c.Principal), "createdBy": i.CreatedBy, "createdAt": i.CreatedAt, "updatedAt": i.UpdatedAt,
		"startedAt": optTime(i.StartedAt), "completedAt": optTime(i.CompletedAt), "canceledAt": optTime(i.CanceledAt),
		"level": f.levelOut(l)}
	if i.Estimate != nil {
		m["estimate"] = *i.Estimate
	}
	if i.Cycle != nil {
		m["cycle"] = value.UUID(*i.Cycle)
	}
	if i.Parent != nil {
		m["parent"] = value.UUID(*i.Parent)
	}
	if i.Description != nil {
		m["description"] = value.UUID(*i.Description)
	}
	return f.mustStruct("Issue", m)
}

// filterIn reads an IssueFilter; user:me in its assignees is the caller.
func (f *issuesFacet) filterIn(v any, c caller) (issues.Filter, [][16]byte, error) {
	in, err := f.t.Fields("IssueFilter", v)
	if err != nil {
		return issues.Filter{}, nil, err
	}
	ff := issues.Filter{States: strings_(sval.List(in, "states")), Text: sval.String(in, "text")}
	if ff.Labels, err = idsIn(sval.List(in, "labels")); err != nil {
		return ff, nil, err
	}
	if ff.Cycles, err = idsIn(sval.List(in, "cycles")); err != nil {
		return ff, nil, err
	}
	spaces, err := idsIn(sval.List(in, "spaces"))
	if err != nil {
		return ff, nil, err
	}
	for _, x := range sval.List(in, "categories") {
		ff.Categories = append(ff.Categories, f.t.EnumName(x))
	}
	for _, x := range sval.List(in, "priorities") {
		p, err := f.priorityIn(x)
		if err != nil {
			return ff, nil, err
		}
		ff.Priorities = append(ff.Priorities, p)
	}
	for _, p := range strings_(sval.List(in, "assignees")) {
		if p == "user:me" {
			p = c.Principal
		}
		ff.Assignees = append(ff.Assignees, p)
	}
	if p, ok := uuidIn(in["parent"]); ok {
		ff.Parent = &p
	}
	return ff, spaces, ff.Check()
}

func (f *issuesFacet) filterOut(ff issues.Filter, spaces [][16]byte) value.Struct {
	cats := make([]any, len(ff.Categories))
	for n, c := range ff.Categories {
		cats[n] = f.t.Enum("StateCategory." + c)
	}
	prios := make([]any, len(ff.Priorities))
	for n, p := range ff.Priorities {
		prios[n] = f.t.Enum("Priority." + issues.Priorities[p])
	}
	m := map[string]any{"spaces": uuidsOut(spaces), "states": toAnyStrings(ff.States), "categories": cats, "priorities": prios,
		"assignees": toAnyStrings(ff.Assignees), "labels": uuidsOut(ff.Labels), "cycles": uuidsOut(ff.Cycles), "text": opt(ff.Text)}
	if ff.Parent != nil {
		m["parent"] = value.UUID(*ff.Parent)
	}
	return f.mustStruct("IssueFilter", m)
}

func floatIn(v any) (*float64, bool) {
	switch x := v.(type) {
	case float64:
		return &x, true
	case float32:
		y := float64(x)
		return &y, true
	}
	return nil, false
}

// ---- Issues

func (f *issuesFacet) create(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "CreateIssue")
	if err != nil {
		return nil, err
	}
	space, ok := uuidIn(in["space"])
	if !ok {
		return nil, invalid("a space id is a UUID")
	}
	l, err := f.spaceLevel(ctx, c, space, api.LevelUse)
	if err != nil {
		return nil, err
	}
	n := issues.NewIssue{Space: space, Title: sval.String(in, "title"), Description: sval.String(in, "description"),
		State: sval.String(in, "state"), Due: sval.String(in, "due"), Assignees: strings_(sval.List(in, "assignees")), By: c.by()}
	if n.Labels, err = idsIn(sval.List(in, "labels")); err != nil {
		return nil, err
	}
	if in["priority"] != nil {
		if n.Priority, err = f.priorityIn(in["priority"]); err != nil {
			return nil, err
		}
	}
	n.Estimate, _ = floatIn(in["estimate"])
	if id, ok := uuidIn(in["cycle"]); ok {
		n.Cycle = &id
	}
	if id, ok := uuidIn(in["parent"]); ok {
		n.Parent = &id
	}
	i, err := f.d.Issues.Create(ctx, n)
	if err != nil {
		return nil, err
	}
	return f.issueOut(ctx, i, l, c), nil
}

func (f *issuesFacet) get(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	name, v := f.t.Variant("IssueRef", in)
	var id [16]byte
	switch name {
	case "id":
		var ok bool
		if id, ok = uuidIn(v); !ok {
			return nil, invalid("an issue's id is a UUID")
		}
	case "key":
		key, _ := v.(string)
		i, err := f.d.Issues.ByKey(ctx, key)
		if errors.Is(err, api.ErrNotFound) {
			return nil, f.t.NotFound("issue", key)
		}
		if err != nil {
			return nil, err
		}
		id = i.ID
	default:
		return nil, invalid("an issue is named by id or key")
	}
	i, l, err := f.open(ctx, c, id, api.LevelView)
	if err != nil {
		return nil, err
	}
	return f.issueOut(ctx, i, l, c), nil
}

func (f *issuesFacet) update(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "UpdateIssue")
	if err != nil {
		return nil, err
	}
	i, l, err := f.openIn(ctx, c, in["id"], api.LevelUse)
	if err != nil {
		return nil, err
	}
	str := func(k string) *string {
		if s, ok := in[k].(string); ok {
			return &s
		}
		return nil
	}
	ch := issues.Change{Title: str("title"), State: str("state"), Due: str("due"), Clear: strings_(sval.List(in, "clear")), By: c.by()}
	if in["priority"] != nil {
		p, err := f.priorityIn(in["priority"])
		if err != nil {
			return nil, err
		}
		ch.Priority = &p
	}
	ch.Estimate, _ = floatIn(in["estimate"])
	if id, ok := uuidIn(in["cycle"]); ok {
		ch.Cycle = &id
	}
	if id, ok := uuidIn(in["parent"]); ok {
		ch.Parent = &id
	}
	if l, ok := in["assignees"].([]any); ok {
		people := strings_(l)
		ch.Assignees = &people
	}
	if list, ok := in["labels"].([]any); ok {
		labels, err := idsIn(list)
		if err != nil {
			return nil, err
		}
		ch.Labels = &labels
	}
	out, err := f.d.Issues.Update(ctx, i.ID, ch)
	if err != nil {
		return nil, err
	}
	return f.issueOut(ctx, out, l, c), nil
}

func (f *issuesFacet) move(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "MoveIssue")
	if err != nil {
		return nil, err
	}
	i, l, err := f.openIn(ctx, c, in["id"], api.LevelUse)
	if err != nil {
		return nil, err
	}
	var after, before *[16]byte
	if id, ok := uuidIn(in["after"]); ok {
		after = &id
	}
	if id, ok := uuidIn(in["before"]); ok {
		before = &id
	}
	var state *string
	if s, ok := in["state"].(string); ok {
		state = &s
	}
	out, err := f.d.Issues.Move(ctx, i.ID, after, before, state, c.by())
	if err != nil {
		return nil, err
	}
	return f.issueOut(ctx, out, l, c), nil
}

func (f *issuesFacet) delete(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	i, _, err := f.openIn(ctx, c, in, api.LevelManage)
	if isNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_, err = f.d.Issues.Delete(ctx, i.ID, c.by())
	return nil, err
}

func (f *issuesFacet) list(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "IssueQuery")
	if err != nil {
		return nil, err
	}
	ff, want, err := f.filterIn(in["filter"], c)
	if err != nil {
		return nil, err
	}
	if ff.Spaces, err = f.viewable(ctx, c, want); err != nil {
		return nil, err
	}
	q := issues.Query{Filter: ff, After: cursorIn(in["after"])}
	if in["sort"] != nil {
		q.Sort = f.t.EnumName(in["sort"])
	}
	if n, ok := in["limit"].(uint64); ok {
		q.Limit = int(min(n, issues.MaxLimit))
	}
	list, next, err := f.d.Issues.List(ctx, q)
	if err != nil {
		return nil, err
	}
	return f.pageOut(ctx, c, list, next)
}

func (f *issuesFacet) pageOut(ctx context.Context, c caller, list []issues.Issue, next string) (value.Struct, error) {
	levels := map[[16]byte]api.Level{}
	out := make([]any, len(list))
	for n, i := range list {
		l, ok := levels[i.Space]
		if !ok {
			var err error
			if l, err = f.level(ctx, c, issues.SpaceURI(i.Space)); err != nil {
				return value.Struct{}, err
			}
			levels[i.Space] = l
		}
		out[n] = f.issueOut(ctx, i, l, c)
	}
	return f.mustStruct("IssuePage", map[string]any{"issues": out, "next": cursorOut(next)}), nil
}

func (f *issuesFacet) watch(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	ff, want, err := f.filterIn(in, c)
	if err != nil {
		return nil, err
	}
	spaces := func(ctx context.Context) ([][16]byte, error) { return f.viewable(ctx, c, want) }
	err = f.d.Issues.Watch(ctx, ff, spaces, func(ev issues.Event) error {
		var out value.Union
		switch {
		case ev.Snapshot != nil:
			page, err := f.pageOut(ctx, c, ev.Snapshot, "")
			if err != nil {
				return err
			}
			out = f.t.MustUnion("IssueEvent", "snapshot", page)
		case ev.Changed != nil:
			l, err := f.level(ctx, c, issues.SpaceURI(ev.Changed.Space))
			if err != nil {
				return err
			}
			out = f.t.MustUnion("IssueEvent", "changed", f.issueOut(ctx, *ev.Changed, l, c))
		default:
			out = f.t.MustUnion("IssueEvent", "removed", value.UUID(*ev.Removed))
		}
		return call.Send(ctx, out)
	})
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return nil, nil
	}
	return nil, err
}

func (f *issuesFacet) relation(ctx context.Context, call *session.ServerCall, c caller, add bool) (any, error) {
	in, err := f.input(call, "Relate")
	if err != nil {
		return nil, err
	}
	i, l, err := f.openIn(ctx, c, in["issue"], api.LevelUse)
	if err != nil {
		return nil, err
	}
	other, _, err := f.openIn(ctx, c, in["other"], api.LevelUse)
	if err != nil {
		return nil, err
	}
	kind := f.t.EnumName(in["kind"])
	var out issues.Issue
	if add {
		out, err = f.d.Issues.Relate(ctx, i.ID, other.ID, kind, c.by())
	} else {
		out, err = f.d.Issues.Unrelate(ctx, i.ID, other.ID, kind, c.by())
	}
	if err != nil {
		return nil, err
	}
	return f.issueOut(ctx, out, l, c), nil
}

func (f *issuesFacet) relate(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	return f.relation(ctx, call, c, true)
}

func (f *issuesFacet) unrelate(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	return f.relation(ctx, call, c, false)
}

func (f *issuesFacet) subscription(ctx context.Context, call *session.ServerCall, c caller, on bool) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	person, err := c.person()
	if err != nil {
		return nil, err
	}
	i, l, err := f.openIn(ctx, c, in, api.LevelView)
	if err != nil {
		return nil, err
	}
	out, err := f.d.Issues.Subscribe(ctx, i.ID, person, on)
	if err != nil {
		return nil, err
	}
	return f.issueOut(ctx, out, l, c), nil
}

func (f *issuesFacet) subscribe(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	return f.subscription(ctx, call, c, true)
}

func (f *issuesFacet) unsubscribe(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	return f.subscription(ctx, call, c, false)
}

func (f *issuesFacet) history(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "HistoryQuery")
	if err != nil {
		return nil, err
	}
	i, _, err := f.openIn(ctx, c, in["issue"], api.LevelView)
	if err != nil {
		return nil, err
	}
	after, err := issues.SeqAfter(cursorIn(in["after"]))
	if err != nil {
		return nil, err
	}
	limit, _ := in["limit"].(uint64)
	list, next, err := f.d.Issues.History(ctx, i.ID, after, int(min(limit, 500)))
	if err != nil {
		return nil, err
	}
	out := make([]any, len(list))
	for n, a := range list {
		m := map[string]any{"seq": a.Seq, "issue": value.UUID(a.Issue), "at": a.At, "by": a.By, "kind": a.Kind}
		if a.Old != nil {
			m["from"] = f.valueOut(a.Old)
		}
		if a.New != nil {
			m["to"] = f.valueOut(a.New)
		}
		out[n] = f.mustStruct("Activity", m)
	}
	page := map[string]any{"activity": out}
	if next != 0 {
		page["next"] = cursorOut(issues.SeqCursor(next))
	}
	return f.mustStruct("HistoryPage", page), nil
}

func (f *issuesFacet) states(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	space, ok := uuidIn(in)
	if !ok {
		return nil, invalid("a space id is a UUID")
	}
	if _, err := f.spaceLevel(ctx, c, space, api.LevelView); err != nil {
		return nil, err
	}
	states, err := f.d.Issues.States(ctx, space)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(states))
	for n, st := range states {
		out[n] = f.mustStruct("WorkflowState", map[string]any{"id": st.ID, "name": st.Name,
			"category": f.t.Enum("StateCategory." + st.Category), "color": opt(st.Color)})
	}
	return out, nil
}

// ---- Comments

func (f *issuesFacet) commentOut(cm issues.Comment) value.Struct {
	m := map[string]any{"id": value.UUID(cm.ID), "issue": value.UUID(cm.Issue), "body": cm.Body, "createdBy": cm.CreatedBy,
		"createdAt": cm.CreatedAt, "editedAt": optTime(cm.EditedAt)}
	if cm.Parent != nil {
		m["parent"] = value.UUID(*cm.Parent)
	}
	return f.mustStruct("Comment", m)
}

// openComment is a comment and the caller's level on its issue.
func (f *issuesFacet) openComment(ctx context.Context, c caller, v any) (issues.Comment, api.Level, error) {
	id, ok := uuidIn(v)
	if !ok {
		return issues.Comment{}, 0, invalid("a comment's id is a UUID")
	}
	cm, err := f.d.Issues.GetComment(ctx, id)
	if errors.Is(err, api.ErrNotFound) {
		return cm, 0, f.t.NotFound("comment", ids.Hex(id))
	}
	if err != nil {
		return cm, 0, err
	}
	_, l, err := f.open(ctx, c, cm.Issue, api.LevelView)
	if isNotFound(err) {
		return cm, 0, f.t.NotFound("comment", ids.Hex(id))
	}
	return cm, l, err
}

func (f *issuesFacet) comment(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "AddComment")
	if err != nil {
		return nil, err
	}
	i, _, err := f.openIn(ctx, c, in["issue"], api.LevelUse)
	if err != nil {
		return nil, err
	}
	var parent *[16]byte
	if id, ok := uuidIn(in["parent"]); ok {
		parent = &id
	}
	cm, err := f.d.Issues.AddComment(ctx, i.ID, parent, sval.String(in, "body"), c.by())
	if err != nil {
		return nil, err
	}
	return f.commentOut(cm), nil
}

func (f *issuesFacet) editComment(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "EditComment")
	if err != nil {
		return nil, err
	}
	cm, l, err := f.openComment(ctx, c, in["id"])
	if err != nil {
		return nil, err
	}
	if cm.CreatedBy != c.by() || l < api.LevelUse {
		return nil, f.t.Error(status.PermissionDenied, "only who wrote a comment edits it", "denied", "Denied",
			map[string]any{"resource": issues.URI(cm.Issue), "need": f.levelOut(api.LevelUse)})
	}
	out, err := f.d.Issues.EditComment(ctx, cm.ID, sval.String(in, "body"), c.by())
	if err != nil {
		return nil, err
	}
	return f.commentOut(out), nil
}

func (f *issuesFacet) deleteComment(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	cm, l, err := f.openComment(ctx, c, in)
	if isNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if (cm.CreatedBy != c.by() || l < api.LevelUse) && l < api.LevelManage {
		return nil, f.denied(issues.URI(cm.Issue), api.LevelManage)
	}
	_, err = f.d.Issues.DeleteComment(ctx, cm.ID, c.by())
	return nil, err
}

func (f *issuesFacet) comments(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	i, _, err := f.openIn(ctx, c, in, api.LevelView)
	if err != nil {
		return nil, err
	}
	list, err := f.d.Issues.Comments(ctx, i.ID)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(list))
	for n, cm := range list {
		out[n] = f.commentOut(cm)
	}
	return out, nil
}

// ---- Labels

func (f *issuesFacet) labelOut(l issues.Label) value.Struct {
	return f.mustStruct("Label", map[string]any{"id": value.UUID(l.ID), "space": value.UUID(l.Space), "name": l.Name,
		"color": opt(l.Color), "description": opt(l.Description)})
}

func (f *issuesFacet) spaceIn(ctx context.Context, c caller, v any, need api.Level) ([16]byte, error) {
	space, ok := uuidIn(v)
	if !ok {
		return space, invalid("a space id is a UUID")
	}
	_, err := f.spaceLevel(ctx, c, space, need)
	return space, err
}

func (f *issuesFacet) labels(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	space, err := f.spaceIn(ctx, c, in, api.LevelView)
	if err != nil {
		return nil, err
	}
	list, err := f.d.Issues.Labels(ctx, space)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(list))
	for n, l := range list {
		out[n] = f.labelOut(l)
	}
	return out, nil
}

func (f *issuesFacet) createLabel(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "CreateLabel")
	if err != nil {
		return nil, err
	}
	space, err := f.spaceIn(ctx, c, in["space"], api.LevelManage)
	if err != nil {
		return nil, err
	}
	l, err := f.d.Issues.CreateLabel(ctx, issues.Label{Space: space, Name: sval.String(in, "name"), Color: sval.String(in, "color"),
		Description: sval.String(in, "description")})
	if err != nil {
		return nil, err
	}
	return f.labelOut(l), nil
}

// openLabel is a label of a space the caller holds need on.
func (f *issuesFacet) openLabel(ctx context.Context, c caller, v any, need api.Level) (issues.Label, error) {
	id, ok := uuidIn(v)
	if !ok {
		return issues.Label{}, invalid("a label's id is a UUID")
	}
	l, err := f.d.Issues.GetLabel(ctx, id)
	if errors.Is(err, api.ErrNotFound) {
		return l, f.t.NotFound("label", ids.Hex(id))
	}
	if err != nil {
		return l, err
	}
	if _, err := f.spaceLevel(ctx, c, l.Space, need); isNotFound(err) {
		return l, f.t.NotFound("label", ids.Hex(id))
	} else if err != nil {
		return l, err
	}
	return l, nil
}

func (f *issuesFacet) updateLabel(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "UpdateLabel")
	if err != nil {
		return nil, err
	}
	l, err := f.openLabel(ctx, c, in["id"], api.LevelManage)
	if err != nil {
		return nil, err
	}
	str := func(k string) *string {
		if s, ok := in[k].(string); ok {
			return &s
		}
		return nil
	}
	out, err := f.d.Issues.UpdateLabel(ctx, l.ID, issues.LabelChange{Name: str("name"), Color: str("color"), Description: str("description")})
	if err != nil {
		return nil, err
	}
	return f.labelOut(out), nil
}

func (f *issuesFacet) deleteLabel(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	l, err := f.openLabel(ctx, c, in, api.LevelManage)
	if isNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_, err = f.d.Issues.DeleteLabel(ctx, l.ID, c.by())
	return nil, err
}

// ---- Cycles

func (f *issuesFacet) cycleOut(cy issues.Cycle) value.Struct {
	return f.mustStruct("Cycle", map[string]any{"id": value.UUID(cy.ID), "space": value.UUID(cy.Space), "number": uint64(cy.Number),
		"name": opt(cy.Name), "starts": cy.Starts, "ends": cy.Ends, "issues": uint64(cy.Issues), "completed": uint64(cy.Completed)})
}

func (f *issuesFacet) cycles(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	space, err := f.spaceIn(ctx, c, in, api.LevelView)
	if err != nil {
		return nil, err
	}
	list, err := f.d.Issues.Cycles(ctx, space)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(list))
	for n, cy := range list {
		out[n] = f.cycleOut(cy)
	}
	return out, nil
}

func (f *issuesFacet) createCycle(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "CreateCycle")
	if err != nil {
		return nil, err
	}
	space, err := f.spaceIn(ctx, c, in["space"], api.LevelManage)
	if err != nil {
		return nil, err
	}
	cy, err := f.d.Issues.CreateCycle(ctx, issues.Cycle{Space: space, Name: sval.String(in, "name"), Starts: sval.String(in, "starts"),
		Ends: sval.String(in, "ends")})
	if err != nil {
		return nil, err
	}
	return f.cycleOut(cy), nil
}

func (f *issuesFacet) openCycle(ctx context.Context, c caller, v any, need api.Level) (issues.Cycle, error) {
	id, ok := uuidIn(v)
	if !ok {
		return issues.Cycle{}, invalid("a cycle's id is a UUID")
	}
	cy, err := f.d.Issues.GetCycle(ctx, id)
	if errors.Is(err, api.ErrNotFound) {
		return cy, f.t.NotFound("cycle", ids.Hex(id))
	}
	if err != nil {
		return cy, err
	}
	if _, err := f.spaceLevel(ctx, c, cy.Space, need); isNotFound(err) {
		return cy, f.t.NotFound("cycle", ids.Hex(id))
	} else if err != nil {
		return cy, err
	}
	return cy, nil
}

func (f *issuesFacet) updateCycle(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "UpdateCycle")
	if err != nil {
		return nil, err
	}
	cy, err := f.openCycle(ctx, c, in["id"], api.LevelManage)
	if err != nil {
		return nil, err
	}
	str := func(k string) *string {
		if s, ok := in[k].(string); ok {
			return &s
		}
		return nil
	}
	out, err := f.d.Issues.UpdateCycle(ctx, cy.ID, issues.CycleChange{Name: str("name"), Starts: str("starts"), Ends: str("ends")})
	if err != nil {
		return nil, err
	}
	return f.cycleOut(out), nil
}

func (f *issuesFacet) deleteCycle(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	cy, err := f.openCycle(ctx, c, in, api.LevelManage)
	if isNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_, err = f.d.Issues.DeleteCycle(ctx, cy.ID, c.by())
	return nil, err
}

// ---- Views

func (f *issuesFacet) viewOut(v issues.View) value.Struct {
	m := map[string]any{"id": value.UUID(v.ID), "space": value.UUID(v.Space), "name": v.Name, "owner": v.Owner, "shared": v.Shared,
		"filter": f.filterOut(v.Filter, nil), "display": f.valuesOut(v.Display), "updatedAt": v.UpdatedAt}
	if v.Sort != "" {
		m["sort"] = f.t.Enum("IssueSort." + v.Sort)
	}
	return f.mustStruct("View", m)
}

func (f *issuesFacet) views(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	space, err := f.spaceIn(ctx, c, in, api.LevelView)
	if err != nil {
		return nil, err
	}
	list, err := f.d.Issues.Views(ctx, space, c.by())
	if err != nil {
		return nil, err
	}
	out := make([]any, len(list))
	for n, v := range list {
		out[n] = f.viewOut(v)
	}
	return out, nil
}

// mayKeep reports whether the caller may change or delete a view: a
// shared one needs manage on its space, a personal one is its owner's.
func (f *issuesFacet) mayKeep(v issues.View, c caller, l api.Level) bool {
	if v.Shared {
		return l >= api.LevelManage
	}
	return v.Owner == c.by()
}

func (f *issuesFacet) saveView(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "SaveView")
	if err != nil {
		return nil, err
	}
	space, ok := uuidIn(in["space"])
	if !ok {
		return nil, invalid("a space id is a UUID")
	}
	l, err := f.spaceLevel(ctx, c, space, api.LevelView)
	if err != nil {
		return nil, err
	}
	ff, _, err := f.filterIn(in["filter"], c)
	if err != nil {
		return nil, err
	}
	display, err := f.valuesIn(in["display"])
	if err != nil {
		return nil, err
	}
	v := issues.View{Space: space, Owner: c.by(), Name: sval.String(in, "name"), Filter: ff, Display: display}
	v.Shared, _ = in["shared"].(bool)
	if in["sort"] != nil {
		v.Sort = f.t.EnumName(in["sort"])
	}
	if id, ok := uuidIn(in["id"]); ok {
		old, err := f.d.Issues.GetView(ctx, id)
		if errors.Is(err, api.ErrNotFound) || (err == nil && (old.Space != space || (!old.Shared && old.Owner != c.by()))) {
			return nil, f.t.NotFound("view", ids.Hex(id))
		}
		if err != nil {
			return nil, err
		}
		if !f.mayKeep(old, c, l) {
			return nil, f.denied(issues.SpaceURI(space), api.LevelManage)
		}
		v.ID, v.Owner = old.ID, old.Owner
	}
	if !f.mayKeep(v, c, l) {
		return nil, f.denied(issues.SpaceURI(space), api.LevelManage)
	}
	out, err := f.d.Issues.SaveView(ctx, v)
	if err != nil {
		return nil, err
	}
	return f.viewOut(out), nil
}

func (f *issuesFacet) deleteView(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	id, ok := uuidIn(in)
	if !ok {
		return nil, invalid("a view's id is a UUID")
	}
	v, err := f.d.Issues.GetView(ctx, id)
	if errors.Is(err, api.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	l, err := f.level(ctx, c, issues.SpaceURI(v.Space))
	if err != nil {
		return nil, err
	}
	if l < api.LevelView || (!v.Shared && v.Owner != c.by()) {
		return nil, nil
	}
	if !f.mayKeep(v, c, l) {
		return nil, f.denied(issues.SpaceURI(v.Space), api.LevelManage)
	}
	_, err = f.d.Issues.DeleteView(ctx, id)
	return nil, err
}

// isNotFound reports a not-found error of the facet or the platform.
func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, api.ErrNotFound) {
		return true
	}
	var se *session.Error
	return errors.As(err, &se) && se.Code == status.NotFound
}
