package facets

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
)

// AnsweredEvent is the event a notification's sender gets when it is
// answered. Its payload has id, kind, action and by.
const AnsweredEvent = "rookery.notify.answered"

type notifyFacet struct{ base }

func buildNotify(d Deps) (*node.Facet, error) {
	f := &notifyFacet{newBase(d, interfaces.Notify, "rookery.notify")}
	return f.bind(interfaces.Notify, "rookery.notify", map[string]handler{
		"Notify.send":          f.send,
		"Notify.list":          f.list,
		"Notify.markRead":      f.markRead,
		"Notify.answer":        f.answer,
		"Notify.setPreference": f.setPreference,
		"Notify.preferences":   f.preferences,
		"Notify.watch":         f.watch,
	})
}

func (f *notifyFacet) out(n api.Notification) value.Struct {
	actions := make([]any, len(n.Actions))
	for i, a := range n.Actions {
		actions[i] = f.mustStruct("NotifyAction", map[string]any{"id": a.ID, "label": a.Label})
	}
	return f.mustStruct("Notification", map[string]any{"id": value.UUID(n.ID), "kind": n.Kind, "title": n.Title,
		"body": opt(n.Body), "link": opt(n.Link), "data": f.valuesOut(n.Data), "actions": actions, "from": n.From,
		"createdAt": n.CreatedAt, "readAt": optTime(n.ReadAt), "answer": opt(n.Answer)})
}

// send is for nodes, Rookery's own parts and administrators: people
// reach each other through what those offer, not directly.
func (f *notifyFacet) send(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	// Plugins send too, of kinds in their own namespace, and are named as
	// the sender: an answer comes back to plugin:<id>.
	if !c.admin && !strings.HasPrefix(c.Principal, "node:") && c.Plugin == "" {
		return nil, session.Errorf(status.PermissionDenied, "only nodes, plugins and administrators send notifications")
	}
	in, err := f.input(call, "Send")
	if err != nil {
		return nil, err
	}
	n := api.Notification{To: sval.String(in, "to"), Kind: sval.String(in, "kind"), Title: sval.String(in, "title"),
		Body: sval.String(in, "body"), Link: sval.String(in, "link"), From: c.Principal}
	if c.Plugin != "" {
		if err := c.own("notification kind", n.Kind); err != nil {
			return nil, err
		}
		n.From = "plugin:" + c.Plugin
	}
	if !strings.HasPrefix(n.To, "user:") {
		return nil, invalid("a notification goes to a person, user:<sub>")
	}
	if n.Data, err = f.valuesIn(in["data"]); err != nil {
		return nil, err
	}
	for _, a := range sval.List(in, "actions") {
		m, err := f.t.Fields("NotifyAction", a)
		if err != nil {
			return nil, err
		}
		n.Actions = append(n.Actions, api.NotifyAction{ID: sval.String(m, "id"), Label: sval.String(m, "label")})
	}
	sent, err := f.d.Platform.Notify().Send(ctx, n)
	if errors.Is(err, api.ErrNotFound) {
		return nil, f.t.NotFound("person", n.To)
	}
	if err != nil {
		return nil, err
	}
	m := map[string]any{}
	if sent != nil {
		m["notification"] = f.out(*sent)
	}
	return f.mustStruct("Sent", m), nil
}

func (f *notifyFacet) list(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	person, err := c.person()
	if err != nil {
		return nil, err
	}
	in, err := f.input(call, "NotifyQuery")
	if err != nil {
		return nil, err
	}
	page, err := f.d.Platform.Notify().List(ctx, person, api.NotifyQuery{UnreadOnly: in["unreadOnly"] == true,
		Limit: int(min(sval.Uint(in, "limit"), 500)), After: cursorIn(in["after"])})
	if err != nil {
		return nil, err
	}
	ns := make([]any, len(page.Notifications))
	for i, n := range page.Notifications {
		ns[i] = f.out(n)
	}
	return f.mustStruct("NotificationPage", map[string]any{"notifications": ns, "unread": page.Unread, "next": cursorOut(page.Next)}), nil
}

func (f *notifyFacet) markRead(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	person, err := c.person()
	if err != nil {
		return nil, err
	}
	in, err := f.input(call, "MarkRead")
	if err != nil {
		return nil, err
	}
	var ids [][16]byte
	for _, x := range sval.List(in, "ids") {
		id, ok := uuidIn(x)
		if !ok {
			return nil, invalid("a notification id is a UUID")
		}
		ids = append(ids, id)
	}
	n, err := f.d.Platform.Notify().MarkRead(ctx, person, ids)
	return uint64(n), err
}

func (f *notifyFacet) answer(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	person, err := c.person()
	if err != nil {
		return nil, err
	}
	in, err := f.input(call, "Answer")
	if err != nil {
		return nil, err
	}
	id, ok := uuidIn(in["id"])
	if !ok {
		return nil, invalid("a notification id is a UUID")
	}
	action := sval.String(in, "action")
	n, err := f.d.Platform.Notify().Answer(ctx, person, id, action)
	if errors.Is(err, api.ErrNotFound) {
		return nil, f.t.NotFound("notification", hex.EncodeToString(id[:]))
	}
	if errors.Is(err, api.ErrInvalid) {
		return nil, session.Errorf(status.NotFound, "%s", err.Error())
	}
	if err != nil {
		return nil, err
	}
	f.d.Platform.Events().Publish(ctx, api.Event{Name: AnsweredEvent, At: time.Now().UTC(), Source: person,
		Payload:  map[string]any{"id": api.UUID(n.ID), "kind": n.Kind, "action": action, "by": person},
		Audience: api.Audience{Principals: []string{n.From}}})
	return f.out(n), nil
}

func (f *notifyFacet) setPreference(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	person, err := c.person()
	if err != nil {
		return nil, err
	}
	in, err := f.input(call, "Preference")
	if err != nil {
		return nil, err
	}
	return nil, f.d.Platform.Notify().SetPreference(ctx, person, api.NotifyPreference{Kind: sval.String(in, "kind"),
		Muted: in["muted"] == true, Native: in["native"] == true})
}

func (f *notifyFacet) preferences(ctx context.Context, _ *session.ServerCall, c caller) (any, error) {
	person, err := c.person()
	if err != nil {
		return nil, err
	}
	ps, err := f.d.Platform.Notify().Preferences(ctx, person)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(ps))
	for i, p := range ps {
		out[i] = f.mustStruct("Preference", map[string]any{"kind": p.Kind, "muted": p.Muted, "native": p.Native})
	}
	return out, nil
}

func (f *notifyFacet) watch(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	person, err := c.person()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for n := range f.d.Platform.Notify().Watch(ctx, person) {
		if err := call.Send(ctx, f.out(n)); err != nil {
			return nil, err
		}
	}
	return nil, ctx.Err()
}

// ---- storage

type storageFacet struct{ base }

func buildStorage(d Deps) (*node.Facet, error) {
	f := &storageFacet{newBase(d, interfaces.Storage, "rookery.storage")}
	return f.bind(interfaces.Storage, "rookery.storage", map[string]handler{
		"Storage.get":    f.get,
		"Storage.set":    f.set,
		"Storage.delete": f.delete,
		"Storage.list":   f.list,
	})
}

// key reads a key's namespace, scope and owner and checks the caller may
// use them at a level: view to read, use to write values of a space.
func (f *storageFacet) key(ctx context.Context, c caller, in map[string]any, l api.Level) (api.StorageKey, error) {
	k := api.StorageKey{Namespace: sval.String(in, "namespace"), Scope: api.StorageScope(f.t.EnumName(in["scope"])), Key: sval.String(in, "key")}
	if err := c.own("namespace", k.Namespace+"."); err != nil {
		return k, err
	}
	switch k.Scope {
	case api.StorageGlobal:
	case api.StorageUser:
		if !strings.HasPrefix(c.Principal, "user:") && !strings.HasPrefix(c.Principal, "node:") {
			return k, invalid("the local socket has no values of its own; use global")
		}
		k.Owner = c.Principal
	case api.StorageSpace:
		id, ok := uuidIn(in["space"])
		if !ok {
			return k, invalid("a space's value names the space")
		}
		if err := f.need(ctx, c, SpaceURI(id), l); err != nil {
			return k, err
		}
		k.Owner = hex.EncodeToString(id[:])
	default:
		return k, invalid("a scope is global, space or user")
	}
	return k, nil
}

func (f *storageFacet) entryOut(e api.Entry) value.Struct {
	return f.mustStruct("Entry", map[string]any{"key": e.Key, "value": f.valueOut(e.Value), "revision": e.Revision, "updatedAt": e.UpdatedAt})
}

func (f *storageFacet) get(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "StorageKey")
	if err != nil {
		return nil, err
	}
	k, err := f.key(ctx, c, in, api.LevelView)
	if err != nil {
		return nil, err
	}
	e, err := f.d.Platform.Storage().Get(ctx, k)
	if err != nil || e == nil {
		return nil, err
	}
	return f.entryOut(*e), nil
}

func ifRevision(in map[string]any) *uint64 {
	if r, ok := in["ifRevision"].(uint64); ok {
		return &r
	}
	return nil
}

func (f *storageFacet) set(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "StorageSet")
	if err != nil {
		return nil, err
	}
	km, err := f.t.Fields("StorageKey", in["key"])
	if err != nil {
		return nil, err
	}
	k, err := f.key(ctx, c, km, api.LevelUse)
	if err != nil {
		return nil, err
	}
	v, err := f.valueIn(in["value"])
	if err != nil {
		return nil, err
	}
	return f.d.Platform.Storage().Set(ctx, k, v, ifRevision(in))
}

func (f *storageFacet) delete(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "StorageDelete")
	if err != nil {
		return nil, err
	}
	km, err := f.t.Fields("StorageKey", in["key"])
	if err != nil {
		return nil, err
	}
	k, err := f.key(ctx, c, km, api.LevelUse)
	if err != nil {
		return nil, err
	}
	return f.d.Platform.Storage().Delete(ctx, k, ifRevision(in))
}

func (f *storageFacet) list(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "StorageList")
	if err != nil {
		return nil, err
	}
	k, err := f.key(ctx, c, map[string]any{"namespace": in["namespace"], "scope": in["scope"], "space": in["space"], "key": "-"}, api.LevelView)
	if err != nil {
		return nil, err
	}
	es, next, err := f.d.Platform.Storage().List(ctx, api.StorageList{Namespace: k.Namespace, Scope: k.Scope, Owner: k.Owner,
		Prefix: sval.String(in, "prefix"), After: sval.String(in, "after"), Limit: int(min(sval.Uint(in, "limit"), 1000))})
	if err != nil {
		return nil, err
	}
	out := make([]any, len(es))
	for i, e := range es {
		out[i] = f.entryOut(e)
	}
	return f.mustStruct("EntryPage", map[string]any{"entries": out, "next": opt(next)}), nil
}
