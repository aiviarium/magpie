package facets

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/interfaces"
	"github.com/aiviarium/magpie/interfaces/conform/sval"
	"github.com/aiviarium/magpie/internal/ids"
	"github.com/aiviarium/magpie/sources"
)

// magpie.sources: a repository's access is its space's, or its
// registrar's when it has none. View reads it and its change requests,
// statuses, actions and timeline; use proposes and reviews changes,
// comments, posts statuses and events and runs actions; manage registers
// and changes it and others' change requests. Actions are an app's own:
// only an app's node declares them, hears their runs and answers them.
// sources.Sources keeps the records.
type sourcesFacet struct{ base }

func buildSources(d Deps) (*node.Facet, error) {
	if d.Sources == nil {
		return nil, nil
	}
	f := &sourcesFacet{newBase(d, interfaces.Sources, "magpie.sources")}
	return f.bind(interfaces.Sources, "magpie.sources", map[string]handler{
		"Repositories.register":         f.register,
		"Repositories.repository":       f.repository,
		"Repositories.repositories":     f.repositories,
		"Repositories.updateRepository": f.updateRepository,
		"Repositories.removeRepository": f.removeRepository,
		"Changes.createChange":          f.createChange,
		"Changes.change":                f.change,
		"Changes.changes":               f.changes,
		"Changes.updateChange":          f.updateChange,
		"Changes.review":                f.review,
		"Changes.comment":               f.comment,
		"Changes.comments":              f.comments,
		"Statuses.postStatus":           f.postStatus,
		"Statuses.statuses":             f.statuses,
		"Actions.declareAction":         f.declareAction,
		"Actions.removeAction":          f.removeAction,
		"Actions.actions":               f.actions,
		"Actions.invoke":                f.invoke,
		"Actions.get":                   f.run,
		"Actions.invocations":           f.invocations,
		"Actions.resolve":               f.resolve,
		"Timeline.appendEvent":          f.appendEvent,
		"Timeline.events":               f.events,
		"Timeline.watchEvents":          f.watchEvents,
		"Spaces.addSource":              f.addSource,
		"Spaces.sources":                f.spaceSources,
		"Spaces.updateSource":           f.updateSource,
		"Spaces.removeSource":           f.removeSource,
	})
}

// app is the app a node caller is, node:<app>, or "".
func (c caller) app() string {
	app, ok := api.NodeApp(c.Principal)
	if !ok {
		return ""
	}
	return app
}

// sourceNamespace is whose statuses, events and actions a caller's are: an
// app's id, or user.<id> for a person.
func (c caller) sourceNamespace() string {
	switch {
	case c.app() != "":
		return c.app()
	case strings.HasPrefix(c.Principal, "user:"):
		return api.UserNamespace(c.Principal)
	}
	return strings.ReplaceAll(c.by(), ":", ".")
}

// ---- access

// repo is a repository the caller holds at least need on, with their
// level; one they may not view is not found.
func (f *sourcesFacet) repo(ctx context.Context, c caller, id [16]byte, need api.Level) (sources.Repository, api.Level, error) {
	r, err := f.d.Sources.Repository(ctx, id)
	if errors.Is(err, api.ErrNotFound) {
		return r, 0, f.t.NotFound("repository", ids.Hex(id))
	}
	if err != nil {
		return r, 0, err
	}
	l, err := f.level(ctx, c, r.URI())
	if err != nil {
		return r, 0, err
	}
	if l < api.LevelView {
		return r, 0, f.t.NotFound("repository", ids.Hex(id))
	}
	if l < need {
		return r, l, f.denied(r.URI(), need)
	}
	return r, l, nil
}

func (f *sourcesFacet) repoIn(ctx context.Context, c caller, v any, need api.Level) (sources.Repository, api.Level, error) {
	id, ok := uuidIn(v)
	if !ok {
		return sources.Repository{}, 0, invalid("a repository's id is a UUID")
	}
	return f.repo(ctx, c, id, need)
}

// changeIn is a change request, with the caller's level on its
// repository, at least need.
func (f *sourcesFacet) changeIn(ctx context.Context, c caller, v any, need api.Level) (sources.Change, api.Level, error) {
	id, ok := uuidIn(v)
	if !ok {
		return sources.Change{}, 0, invalid("a change request's id is a UUID")
	}
	ch, err := f.d.Sources.Change(ctx, id)
	if errors.Is(err, api.ErrNotFound) {
		return ch, 0, f.t.NotFound("change", ids.Hex(id))
	}
	if err != nil {
		return ch, 0, err
	}
	_, l, err := f.repo(ctx, c, ch.Repository, need)
	if err != nil && l < api.LevelView {
		return ch, 0, f.t.NotFound("change", ids.Hex(id))
	}
	return ch, l, err
}

// targetIn reads a Target and checks the caller's level on its repository.
func (f *sourcesFacet) targetIn(ctx context.Context, c caller, v any, need api.Level) (sources.Target, error) {
	m, err := f.t.Fields("Target", v)
	if err != nil {
		return sources.Target{}, err
	}
	repo, ok := uuidIn(m["repository"])
	if !ok {
		return sources.Target{}, invalid("a repository's id is a UUID")
	}
	t := sources.Target{Repository: repo, Kind: f.t.EnumName(m["kind"]), Ref: sval.String(m, "ref")}
	if ch, ok := uuidIn(m["change"]); ok {
		t.Change = &ch
	}
	if _, _, err := f.repo(ctx, c, repo, need); err != nil {
		return t, err
	}
	t, err = f.d.Sources.CheckTarget(ctx, t)
	if errors.Is(err, api.ErrNotFound) && t.Change != nil {
		return t, f.t.NotFound("change", ids.Hex(*t.Change))
	}
	return t, err
}

// appOnly refuses a caller that is not an app's node: actions are an
// app's to offer and answer.
func (f *sourcesFacet) appOnly(c caller) error {
	if c.app() == "" {
		return session.Errorf(status.PermissionDenied, "only an app's node offers actions and answers their runs")
	}
	return nil
}

// ---- values

func (f *sourcesFacet) repoOut(r sources.Repository, l api.Level) value.Struct {
	m := map[string]any{"id": value.UUID(r.ID), "uri": r.URI(), "name": r.Name, "provider": r.Provider, "locator": r.Locator,
		"description": r.Description, "createdAt": r.CreatedAt, "createdBy": r.CreatedBy, "level": f.levelOut(l)}
	if r.Space != nil {
		m["space"] = value.UUID(*r.Space)
	}
	return f.mustStruct("Repository", m)
}

func (f *sourcesFacet) changeOut(ch sources.Change) value.Struct {
	reviewers := make([]any, len(ch.Reviewers))
	for n, r := range ch.Reviewers {
		m := map[string]any{"principal": r.Principal, "at": optTime(r.At)}
		if r.Verdict != "" {
			m["verdict"] = f.t.Enum("Verdict." + r.Verdict)
		}
		reviewers[n] = f.mustStruct("Reviewer", m)
	}
	m := map[string]any{"id": value.UUID(ch.ID), "uri": ch.URI(), "repository": value.UUID(ch.Repository), "number": uint64(ch.Number),
		"title": ch.Title, "description": ch.Description, "author": ch.Author, "source": ch.Source, "target": ch.Target,
		"sourceRevision": opt(ch.SourceRevision), "state": ch.State, "category": f.t.Enum("ChangeCategory." + ch.Category),
		"draft": ch.Draft, "reviewers": reviewers, "approvals": uint64(ch.Approvals()), "mergedRevision": opt(ch.MergedRevision),
		"createdAt": ch.CreatedAt, "updatedAt": ch.UpdatedAt, "closedAt": optTime(ch.ClosedAt)}
	if ch.External != nil {
		m["external"] = f.mustStruct("External", map[string]any{"system": ch.External.System, "id": ch.External.ID,
			"url": opt(ch.External.URL)})
	}
	return f.mustStruct("Change", m)
}

func (f *sourcesFacet) targetOut(t sources.Target) value.Struct {
	m := map[string]any{"repository": value.UUID(t.Repository), "kind": f.t.Enum("TargetKind." + t.Kind), "ref": opt(t.Ref)}
	if t.Change != nil {
		m["change"] = value.UUID(*t.Change)
	}
	return f.mustStruct("Target", m)
}

func (f *sourcesFacet) optValue(v api.Value) any {
	if v == nil {
		return nil
	}
	return f.valueOut(v)
}

func (f *sourcesFacet) statusOut(st sources.Status) value.Struct {
	return f.mustStruct("Status", map[string]any{"target": f.targetOut(st.Target), "namespace": st.Namespace, "name": st.Name,
		"state": f.t.Enum("StatusState." + st.State), "summary": st.Summary, "detailsUrl": opt(st.DetailsURL), "log": opt(st.Log),
		"data": f.optValue(st.Data), "by": st.By, "at": st.At})
}

func (f *sourcesFacet) eventOut(e sources.Event) value.Struct {
	return f.mustStruct("Event", map[string]any{"seq": uint64(e.Seq), "target": f.targetOut(e.Target), "kind": e.Kind,
		"namespace": e.Namespace, "actor": e.Actor, "at": e.At, "summary": e.Summary, "link": opt(e.Link), "data": f.optValue(e.Data)})
}

func (f *sourcesFacet) enumList(typ string, v []string) []any {
	out := make([]any, len(v))
	for n, x := range v {
		out[n] = f.t.Enum(typ + "." + x)
	}
	return out
}

func (f *sourcesFacet) actionOut(a sources.Action) value.Struct {
	form := make([]any, len(a.Form))
	for n, fl := range a.Form {
		form[n] = f.mustStruct("FormField", map[string]any{"name": fl.Name, "label": fl.Label, "kind": f.t.Enum("FieldKind." + fl.Kind),
			"help": opt(fl.Help), "required": fl.Required, "choices": anyStrings(fl.Choices), "default": f.optValue(fl.Default)})
	}
	return f.mustStruct("Action", map[string]any{"namespace": a.Namespace, "id": a.ID, "label": a.Label, "help": opt(a.Help),
		"appliesTo": f.enumList("TargetKind", a.AppliesTo), "repositories": uuidsOut(a.Repositories),
		"categories": f.enumList("ChangeCategory", a.Categories), "abilities": anyStrings(a.Abilities), "form": form,
		"confirm": opt(a.Confirm), "group": opt(a.Group)})
}

func (f *sourcesFacet) invocationOut(v sources.Invocation) value.Struct {
	return f.mustStruct("Invocation", map[string]any{"id": value.UUID(v.ID), "namespace": v.Namespace, "action": v.Action,
		"target": f.targetOut(v.Target), "input": f.valuesOut(v.Input), "by": v.By, "state": f.t.Enum("InvocationState." + v.State),
		"message": opt(v.Message), "at": v.At, "resolvedAt": optTime(v.ResolvedAt)})
}

func strPtr(m map[string]any, k string) *string {
	s, ok := m[k].(string)
	if !ok {
		return nil
	}
	return &s
}

// ---- Repositories

// SourcesChangedEvent is published on magpie.events when a repository is
// registered or removed. It names the repository and the change, not what
// else changed: a listener reads the space's sources again.
const SourcesChangedEvent = "magpie.sources.changed"

// changed tells the listeners of a repository's registration or removal.
func (f *sourcesFacet) changed(ctx context.Context, r sources.Repository, change string) {
	p := map[string]any{"repository": api.UUID(r.ID), "change": change}
	var aud api.Audience
	if r.Space != nil {
		aud.Space = SpaceURI(*r.Space)
		p["space"] = aud.Space
	} else {
		aud.Principals = []string{r.CreatedBy}
	}
	f.d.Platform.Events().Publish(ctx, api.Event{Name: SourcesChangedEvent, At: time.Now().UTC(), Source: r.CreatedBy,
		Payload: p, Audience: aud})
}

func (f *sourcesFacet) register(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "RegisterRepository")
	if err != nil {
		return nil, err
	}
	n := sources.NewRepository{Name: sval.String(in, "name"), Provider: sval.String(in, "provider"), Locator: sval.String(in, "locator"),
		Description: sval.String(in, "description"), By: c.by()}
	if sp, ok := uuidIn(in["space"]); ok {
		uri := SpaceURI(sp)
		l, err := f.level(ctx, c, uri)
		if err != nil {
			return nil, err
		}
		if l < api.LevelView {
			return nil, f.t.NotFound("space", ids.Hex(sp))
		}
		if l < api.LevelUse {
			return nil, f.denied(uri, api.LevelUse)
		}
		n.Space = &sp
	}
	r, err := f.d.Sources.Register(ctx, n)
	if err != nil {
		return nil, err
	}
	_, l, err := f.repo(ctx, c, r.ID, api.LevelView)
	if err != nil {
		return nil, err
	}
	f.changed(ctx, r, "registered")
	return f.repoOut(r, l), nil
}

func (f *sourcesFacet) repository(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	r, l, err := f.repoIn(ctx, c, in, api.LevelView)
	if err != nil {
		return nil, err
	}
	return f.repoOut(r, l), nil
}

func (f *sourcesFacet) repositories(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "RepositoryQuery")
	if err != nil {
		return nil, err
	}
	var spaces [][16]byte
	for _, v := range sval.List(in, "spaces") {
		id, ok := uuidIn(v)
		if !ok {
			return nil, invalid("a space id is a UUID")
		}
		spaces = append(spaces, id)
	}
	list, err := f.d.Sources.Repositories(ctx, spaces)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(list))
	for _, r := range list {
		l, err := f.level(ctx, c, r.URI())
		if err != nil {
			return nil, err
		}
		if l >= api.LevelView {
			out = append(out, f.repoOut(r, l))
		}
	}
	return out, nil
}

func (f *sourcesFacet) updateRepository(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "UpdateRepository")
	if err != nil {
		return nil, err
	}
	r, l, err := f.repoIn(ctx, c, in["id"], api.LevelManage)
	if err != nil {
		return nil, err
	}
	r, err = f.d.Sources.UpdateRepository(ctx, r.ID, sources.RepoChange{Name: strPtr(in, "name"), Description: strPtr(in, "description"),
		Locator: strPtr(in, "locator")})
	if err != nil {
		return nil, err
	}
	return f.repoOut(r, l), nil
}

func (f *sourcesFacet) removeRepository(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	r, _, err := f.repoIn(ctx, c, in, api.LevelManage)
	if isNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := f.d.Sources.RemoveRepository(ctx, r.ID); err != nil {
		return nil, err
	}
	f.changed(ctx, r, "removed")
	return nil, nil
}

// ---- Changes

func (f *sourcesFacet) externalIn(v any) (*sources.External, error) {
	if v == nil {
		return nil, nil
	}
	m, err := f.t.Fields("External", v)
	if err != nil {
		return nil, err
	}
	return &sources.External{System: sval.String(m, "system"), ID: sval.String(m, "id"), URL: sval.String(m, "url")}, nil
}

func (f *sourcesFacet) createChange(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "CreateChange")
	if err != nil {
		return nil, err
	}
	r, _, err := f.repoIn(ctx, c, in["repository"], api.LevelUse)
	if err != nil {
		return nil, err
	}
	ext, err := f.externalIn(in["external"])
	if err != nil {
		return nil, err
	}
	n := sources.NewChange{Repository: r.ID, Title: sval.String(in, "title"), Description: sval.String(in, "description"),
		Source: sval.String(in, "source"), Target: sval.String(in, "target"), SourceRevision: sval.String(in, "sourceRevision"),
		Reviewers: strings_(sval.List(in, "reviewers")), State: sval.String(in, "state"), External: ext, By: c.by()}
	n.Draft, _ = in["draft"].(bool)
	if in["category"] != nil {
		n.Category = f.t.EnumName(in["category"])
	}
	if c.app() != "" {
		n.Namespace = c.app()
	}
	ch, _, err := f.d.Sources.CreateChange(ctx, n)
	if err != nil {
		return nil, err
	}
	return f.changeOut(ch), nil
}

func (f *sourcesFacet) change(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	ch, _, err := f.changeIn(ctx, c, in, api.LevelView)
	if err != nil {
		return nil, err
	}
	return f.changeOut(ch), nil
}

func (f *sourcesFacet) changes(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "ChangeQuery")
	if err != nil {
		return nil, err
	}
	r, _, err := f.repoIn(ctx, c, in["repository"], api.LevelView)
	if err != nil {
		return nil, err
	}
	q := sources.ChangeQuery{Repository: r.ID, Author: sval.String(in, "author"), Reviewer: sval.String(in, "reviewer"),
		Limit: int(min(sval.Uint(in, "limit"), sources.MaxPage)), After: cursorIn(in["after"])}
	for _, v := range sval.List(in, "categories") {
		q.Categories = append(q.Categories, f.t.EnumName(v))
	}
	list, next, err := f.d.Sources.Changes(ctx, q)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(list))
	for n, ch := range list {
		out[n] = f.changeOut(ch)
	}
	return f.mustStruct("ChangePage", map[string]any{"changes": out, "next": cursorOut(next)}), nil
}

func (f *sourcesFacet) updateChange(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "UpdateChange")
	if err != nil {
		return nil, err
	}
	ch, l, err := f.changeIn(ctx, c, in["id"], api.LevelUse)
	if err != nil {
		return nil, err
	}
	u := sources.Update{Title: strPtr(in, "title"), Description: strPtr(in, "description"), Source: strPtr(in, "source"),
		Target: strPtr(in, "target"), SourceRevision: strPtr(in, "sourceRevision"), State: strPtr(in, "state"),
		MergedRevision: strPtr(in, "mergedRevision")}
	if in["category"] != nil {
		cat := f.t.EnumName(in["category"])
		u.Category = &cat
	}
	if d, ok := in["draft"].(bool); ok {
		u.Draft = &d
	}
	if list, ok := in["reviewers"].([]any); ok {
		people := strings_(list)
		u.Reviewers = &people
	}
	// The author and those who manage change anything; an app with use
	// moves a change request along, as a merge queue or a mirror does.
	full := l >= api.LevelManage || ch.Author == c.by()
	if !full {
		onlyProgress := u.Title == nil && u.Description == nil && u.Source == nil && u.Target == nil && u.Draft == nil && u.Reviewers == nil
		if c.app() == "" || !onlyProgress {
			return nil, f.denied(ch.URI(), api.LevelManage)
		}
	}
	namespace := ""
	if c.app() != "" {
		namespace = c.app()
	}
	ch, err = f.d.Sources.UpdateChange(ctx, ch.ID, u, c.by(), namespace)
	if err != nil {
		return nil, err
	}
	return f.changeOut(ch), nil
}

func (f *sourcesFacet) review(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "Review")
	if err != nil {
		return nil, err
	}
	ch, _, err := f.changeIn(ctx, c, in["change"], api.LevelUse)
	if err != nil {
		return nil, err
	}
	ch, err = f.d.Sources.Review(ctx, ch.ID, f.t.EnumName(in["verdict"]), sval.String(in, "body"), c.by())
	if err != nil {
		return nil, err
	}
	return f.changeOut(ch), nil
}

func (f *sourcesFacet) commentOut(cm sources.Comment) value.Struct {
	m := map[string]any{"id": value.UUID(cm.ID), "change": value.UUID(cm.Change), "author": cm.Author, "body": cm.Body,
		"path": opt(cm.Path), "revision": opt(cm.Revision), "createdAt": cm.CreatedAt}
	if cm.Line > 0 {
		m["line"] = uint64(cm.Line)
	}
	if cm.Verdict != "" {
		m["verdict"] = f.t.Enum("Verdict." + cm.Verdict)
	}
	return f.mustStruct("Comment", m)
}

func (f *sourcesFacet) comment(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "PostComment")
	if err != nil {
		return nil, err
	}
	ch, _, err := f.changeIn(ctx, c, in["change"], api.LevelUse)
	if err != nil {
		return nil, err
	}
	cm, err := f.d.Sources.PostComment(ctx, sources.NewComment{Change: ch.ID, Body: sval.String(in, "body"), Path: sval.String(in, "path"),
		Line: int64(min(sval.Uint(in, "line"), 1<<40)), Revision: sval.String(in, "revision"), By: c.by()})
	if err != nil {
		return nil, err
	}
	return f.commentOut(cm), nil
}

func (f *sourcesFacet) comments(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	ch, _, err := f.changeIn(ctx, c, in, api.LevelView)
	if err != nil {
		return nil, err
	}
	list, err := f.d.Sources.Comments(ctx, ch.ID)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(list))
	for n, cm := range list {
		out[n] = f.commentOut(cm)
	}
	return out, nil
}

// ---- Statuses

func (f *sourcesFacet) postStatus(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "PostStatus")
	if err != nil {
		return nil, err
	}
	t, err := f.targetIn(ctx, c, in["target"], api.LevelUse)
	if err != nil {
		return nil, err
	}
	var data api.Value
	if in["data"] != nil {
		if data, err = f.valueIn(in["data"]); err != nil {
			return nil, err
		}
	}
	st, err := f.d.Sources.PostStatus(ctx, sources.Status{Target: t, Namespace: c.sourceNamespace(), Name: sval.String(in, "name"),
		State: f.t.EnumName(in["state"]), Summary: sval.String(in, "summary"), DetailsURL: sval.String(in, "detailsUrl"),
		Log: sval.String(in, "log"), Data: data, By: c.by()})
	if err != nil {
		return nil, err
	}
	return f.statusOut(st), nil
}

func (f *sourcesFacet) statuses(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	t, err := f.targetIn(ctx, c, in, api.LevelView)
	if err != nil {
		return nil, err
	}
	list, err := f.d.Sources.Statuses(ctx, t)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(list))
	for n, st := range list {
		out[n] = f.statusOut(st)
	}
	return out, nil
}

// ---- Actions

func (f *sourcesFacet) declareAction(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "DeclareAction")
	if err != nil {
		return nil, err
	}
	if err := f.appOnly(c); err != nil {
		return nil, err
	}
	a := sources.Action{Namespace: c.app(), ID: sval.String(in, "id"), Label: sval.String(in, "label"), Help: sval.String(in, "help"),
		Abilities: strings_(sval.List(in, "abilities")), Confirm: sval.String(in, "confirm"), Group: sval.String(in, "group")}
	for _, v := range sval.List(in, "appliesTo") {
		a.AppliesTo = append(a.AppliesTo, f.t.EnumName(v))
	}
	for _, v := range sval.List(in, "categories") {
		a.Categories = append(a.Categories, f.t.EnumName(v))
	}
	for _, v := range sval.List(in, "repositories") {
		id, ok := uuidIn(v)
		if !ok {
			return nil, invalid("a repository's id is a UUID")
		}
		a.Repositories = append(a.Repositories, id)
	}
	for _, v := range sval.List(in, "form") {
		m, err := f.t.Fields("FormField", v)
		if err != nil {
			return nil, err
		}
		fl := sources.Field{Name: sval.String(m, "name"), Label: sval.String(m, "label"), Kind: f.t.EnumName(m["kind"]),
			Help: sval.String(m, "help"), Choices: strings_(sval.List(m, "choices"))}
		fl.Required, _ = m["required"].(bool)
		if m["default"] != nil {
			if fl.Default, err = f.valueIn(m["default"]); err != nil {
				return nil, err
			}
		}
		a.Form = append(a.Form, fl)
	}
	a, err = f.d.Sources.DeclareAction(ctx, a)
	if err != nil {
		return nil, err
	}
	return f.actionOut(a), nil
}

func (f *sourcesFacet) removeAction(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "ActionRef")
	if err != nil {
		return nil, err
	}
	if err := f.appOnly(c); err != nil {
		return nil, err
	}
	return nil, f.d.Sources.RemoveAction(ctx, c.app(), sval.String(in, "id"))
}

func (f *sourcesFacet) actions(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	t, err := f.targetIn(ctx, c, in, api.LevelView)
	if err != nil {
		return nil, err
	}
	list, err := f.d.Sources.Actions(ctx, t)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(list))
	for n, a := range list {
		out[n] = f.actionOut(a)
	}
	return out, nil
}

func (f *sourcesFacet) invoke(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "Invoke")
	if err != nil {
		return nil, err
	}
	t, err := f.targetIn(ctx, c, in["target"], api.LevelUse)
	if err != nil {
		return nil, err
	}
	input, err := f.valuesIn(in["input"])
	if err != nil {
		return nil, err
	}
	v, err := f.d.Sources.Invoke(ctx, sval.String(in, "namespace"), sval.String(in, "action"), t, input, c.by())
	if err != nil {
		return nil, err
	}
	return f.invocationOut(v), nil
}

// run is one run of an action. It is found by its id only where the caller may view the repository it ran on:
// anywhere else it is not found.
func (f *sourcesFacet) run(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	id, ok := uuidIn(in)
	if !ok {
		return nil, invalid("a run's id is a UUID")
	}
	v, err := f.d.Sources.Invocation(ctx, id)
	if errors.Is(err, api.ErrNotFound) {
		return nil, f.t.NotFound("invocation", ids.Hex(id))
	}
	if err != nil {
		return nil, err
	}
	r, err := f.d.Sources.Repository(ctx, v.Target.Repository)
	if err != nil {
		return nil, err
	}
	// A repository the caller can't view is not named: the run is not found.
	if l, err := f.level(ctx, c, r.URI()); err != nil {
		return nil, err
	} else if l < api.LevelView {
		return nil, f.t.NotFound("invocation", ids.Hex(id))
	}
	return f.invocationOut(v), nil
}

func (f *sourcesFacet) invocations(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	if err := f.appOnly(c); err != nil {
		return nil, err
	}
	err := f.d.Sources.Invocations(ctx, c.app(), func(v sources.Invocation) error {
		return call.Send(ctx, f.invocationOut(v))
	})
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return nil, nil
	}
	return nil, err
}

func (f *sourcesFacet) resolve(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "Resolve")
	if err != nil {
		return nil, err
	}
	if err := f.appOnly(c); err != nil {
		return nil, err
	}
	id, ok := uuidIn(in["invocation"])
	if !ok {
		return nil, invalid("a run's id is a UUID")
	}
	ok, _ = in["succeeded"].(bool)
	v, err := f.d.Sources.Resolve(ctx, c.app(), id, ok, sval.String(in, "message"), c.by())
	if errors.Is(err, api.ErrNotFound) {
		return nil, f.t.NotFound("invocation", ids.Hex(id))
	}
	if err != nil {
		return nil, err
	}
	return f.invocationOut(v), nil
}

// ---- Timeline

func (f *sourcesFacet) appendEvent(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "AppendEvent")
	if err != nil {
		return nil, err
	}
	t, err := f.targetIn(ctx, c, in["target"], api.LevelUse)
	if err != nil {
		return nil, err
	}
	var data api.Value
	if in["data"] != nil {
		if data, err = f.valueIn(in["data"]); err != nil {
			return nil, err
		}
	}
	e, err := f.d.Sources.AppendEvent(ctx, sources.Event{Target: t, Kind: sval.String(in, "kind"), Namespace: c.sourceNamespace(),
		Actor: c.by(), Summary: sval.String(in, "summary"), Link: sval.String(in, "link"), Data: data})
	if err != nil {
		return nil, err
	}
	return f.eventOut(e), nil
}

func (f *sourcesFacet) eventQueryIn(ctx context.Context, c caller, in map[string]any) (sources.EventQuery, error) {
	r, _, err := f.repoIn(ctx, c, in["repository"], api.LevelView)
	if err != nil {
		return sources.EventQuery{}, err
	}
	q := sources.EventQuery{Repository: r.ID, After: int64(min(sval.Uint(in, "after"), 1<<62)),
		Limit: int(min(sval.Uint(in, "limit"), sources.MaxEvents))}
	if id, ok := uuidIn(in["change"]); ok {
		ch, _, err := f.changeIn(ctx, c, value.UUID(id), api.LevelView)
		if err != nil {
			return q, err
		}
		if ch.Repository != r.ID {
			return q, f.t.NotFound("change", ids.Hex(id))
		}
		q.Change = &id
	}
	return q, nil
}

func (f *sourcesFacet) events(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "EventQuery")
	if err != nil {
		return nil, err
	}
	q, err := f.eventQueryIn(ctx, c, in)
	if err != nil {
		return nil, err
	}
	list, more, err := f.d.Sources.Events(ctx, q)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(list))
	for n, e := range list {
		out[n] = f.eventOut(e)
	}
	return f.mustStruct("EventPage", map[string]any{"events": out, "more": more}), nil
}

func (f *sourcesFacet) watchEvents(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "EventQuery")
	if err != nil {
		return nil, err
	}
	q, err := f.eventQueryIn(ctx, c, in)
	if err != nil {
		return nil, err
	}
	check := func(ctx context.Context) error {
		_, _, err := f.repo(ctx, c, q.Repository, api.LevelView)
		return err
	}
	err = f.d.Sources.WatchEvents(ctx, q, check, func(e sources.Event) error { return call.Send(ctx, f.eventOut(e)) })
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return nil, nil
	}
	return nil, err
}

func anyStrings(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}
