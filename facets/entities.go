package facets

import (
	"context"
	"strings"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/entities"
)

// rookery.entities: entities of the schemes a caller declares (its
// namespace, and namespace.*), visible as Access says: through their
// parent, or their space unless private, and to their owner, the person
// who registered them. A plugin serving no one, or a node, always sees
// its own namespace's.
type entitiesFacet struct{ base }

func init() { register("rookery.entities", buildEntities) }

func buildEntities(d Deps) (*node.Facet, error) {
	if d.Entities == nil {
		return nil, nil
	}
	f := &entitiesFacet{newBase(d, interfaces.Entities, "rookery.entities")}
	return f.bind(interfaces.Entities, "rookery.entities", map[string]handler{
		"Entities.register":   f.register,
		"Entities.remove":     f.remove,
		"Entities.alias":      f.alias,
		"Entities.resolve":    f.resolve,
		"Entities.search":     f.search,
		"Entities.text":       f.text,
		"Entities.references": f.references,
	})
}

// viewer is who the caller reads the index as.
func (c caller) viewer() entities.Viewer {
	switch {
	case c.admin:
		return entities.Viewer{Admin: true, Principal: c.Principal}
	case c.Plugin != "" && c.Principal == "":
		return entities.Viewer{Principal: "plugin:" + c.Plugin, Namespace: c.Plugin}
	case c.Plugin == "" && strings.HasPrefix(c.Principal, "node:"):
		return entities.Viewer{Principal: c.Principal, Namespace: c.namespace()}
	}
	return entities.Viewer{Principal: c.Principal}
}

func (f *entitiesFacet) infoOut(x entities.Entity) value.Struct {
	m := map[string]any{"uri": x.URI, "scheme": x.Scheme, "title": x.Title, "subtitle": opt(x.Subtitle), "icon": opt(x.Icon),
		"parent": opt(x.Parent), "private": x.Private, "updatedAt": x.UpdatedAt}
	if x.Space != nil {
		m["space"] = value.UUID(*x.Space)
	}
	return f.mustStruct("EntityInfo", m)
}

func (f *entitiesFacet) uriIn(call *session.ServerCall) (string, error) {
	in, err := call.Input()
	if err != nil {
		return "", err
	}
	u, ok := in.(string)
	if !ok || u == "" {
		return "", invalid("a URI is scheme://id")
	}
	return u, nil
}

func (f *entitiesFacet) register(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "RegisterEntity")
	if err != nil {
		return nil, err
	}
	r := entities.Record{URI: sval.String(in, "uri"), Title: sval.String(in, "title"), Subtitle: sval.String(in, "subtitle"),
		Icon: sval.String(in, "icon"), Parent: sval.String(in, "parent"), Private: in["private"] == true,
		Refs: strings_(sval.List(in, "refs")), SearchText: sval.String(in, "searchText")}
	if id, ok := uuidIn(in["space"]); ok {
		// A person puts things in a space they may use.
		if strings.HasPrefix(c.Principal, "user:") {
			if err := f.need(ctx, c, SpaceURI(id), api.LevelUse); err != nil {
				return nil, err
			}
		}
		r.Space = &id
	}
	if strings.HasPrefix(c.Principal, "user:") {
		r.Owner = c.Principal
	}
	x, err := f.d.Entities.Register(ctx, c.namespace(), r)
	if err != nil {
		return nil, err
	}
	return f.infoOut(x), nil
}

func (f *entitiesFacet) remove(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	u, err := f.uriIn(call)
	if err != nil {
		return nil, err
	}
	_, err = f.d.Entities.Remove(ctx, c.namespace(), u)
	return nil, err
}

func (f *entitiesFacet) alias(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "AliasRequest")
	if err != nil {
		return nil, err
	}
	return nil, f.d.Entities.Alias(ctx, c.namespace(), sval.String(in, "uri"), sval.String(in, "target"))
}

func (f *entitiesFacet) resolve(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	l, _ := in.([]any)
	es, err := f.d.Entities.Resolve(ctx, c.viewer(), strings_(l))
	if err != nil {
		return nil, err
	}
	out := make([]any, len(es))
	for i, x := range es {
		out[i] = f.infoOut(x)
	}
	return out, nil
}

func (f *entitiesFacet) search(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "EntitySearch")
	if err != nil {
		return nil, err
	}
	q := entities.Search{Text: sval.String(in, "text"), Schemes: strings_(sval.List(in, "schemes")),
		Limit: int(min(sval.Uint(in, "limit"), entities.MaxLimit)), After: cursorIn(in["after"])}
	for _, s := range sval.List(in, "spaces") {
		if id, ok := uuidIn(s); ok {
			q.Spaces = append(q.Spaces, id)
		}
	}
	r, err := f.d.Entities.Search(ctx, c.viewer(), q)
	if err != nil {
		return nil, err
	}
	hits := make([]any, len(r.Hits))
	for i, h := range r.Hits {
		hits[i] = f.mustStruct("Hit", map[string]any{"entity": f.infoOut(h.Entity), "score": h.Score, "snippet": opt(h.Snippet)})
	}
	counts := make(map[string]any, len(r.Counts))
	for k, n := range r.Counts {
		counts[k] = n
	}
	return f.mustStruct("SearchResult", map[string]any{"hits": hits, "counts": counts, "next": cursorOut(r.Next)}), nil
}

func (f *entitiesFacet) text(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "TextRequest")
	if err != nil {
		return nil, err
	}
	ts, missing, err := f.d.Entities.Text(ctx, c.viewer(), strings_(sval.List(in, "uris")), int(min(sval.Uint(in, "maxChars"), 1<<30)))
	if err != nil {
		return nil, err
	}
	texts := make([]any, len(ts))
	for i, t := range ts {
		texts[i] = f.mustStruct("EntityText", map[string]any{"uri": t.URI, "text": t.Text, "truncated": t.Truncated})
	}
	miss := make([]any, len(missing))
	for i, m := range missing {
		miss[i] = m
	}
	return f.mustStruct("TextResult", map[string]any{"texts": texts, "missing": miss}), nil
}

func (f *entitiesFacet) references(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "ReferenceQuery")
	if err != nil {
		return nil, err
	}
	to := f.t.EnumName(in["direction"]) == "to"
	rs, err := f.d.Entities.References(ctx, c.viewer(), sval.String(in, "uri"), to)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(rs))
	for i, r := range rs {
		m := map[string]any{"from": r.From, "to": r.To, "dangling": r.Dangling}
		if r.Entity != nil {
			m["entity"] = f.infoOut(*r.Entity)
		}
		out[i] = f.mustStruct("Reference", m)
	}
	return out, nil
}
