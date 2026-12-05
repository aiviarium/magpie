package facets

import (
	"context"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/data"
)

// rookery.spaces: the spaces rows and documents live in (platform/data).
// A person's personal space is made on their first look at their spaces;
// sign-in can make it sooner with data.EnsurePersonal. Others' personal
// spaces are never listed, and are not found unless the caller is an
// administrator.
type spacesFacet struct{ base }

func buildSpaces(d Deps) (*node.Facet, error) {
	if d.Data == nil {
		return nil, nil
	}
	f := &spacesFacet{newBase(d, interfaces.Spaces, "rookery.spaces")}
	return f.bind(interfaces.Spaces, "rookery.spaces", map[string]handler{
		"Spaces.list":   f.list,
		"Spaces.get":    f.get,
		"Spaces.create": f.create,
		"Spaces.update": f.update,
		"Spaces.kinds":  f.kinds,
	})
}

func (f *spacesFacet) spaceOut(s data.Space) value.Struct {
	m := map[string]any{"id": value.UUID(s.ID), "slug": s.Slug, "name": s.Name, "kind": s.Kind,
		"owner": s.Owner, "personal": s.Personal, "createdAt": s.CreatedAt, "level": f.levelOut(s.Level),
		"description": opt(s.Description), "archived": s.Archived, "key": opt(s.Key)}
	if s.Parent != nil {
		m["parent"] = value.UUID(*s.Parent)
	}
	return f.mustStruct("SpaceInfo", m)
}

func (f *spacesFacet) list(ctx context.Context, _ *session.ServerCall, c caller) (any, error) {
	ss, err := f.d.Data.Spaces(ctx, c.Actor)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = f.spaceOut(s)
	}
	return out, nil
}

func (f *spacesFacet) get(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	var ref data.SpaceRef
	name, v := f.t.Variant("SpaceRef", in)
	switch name {
	case "id":
		id, ok := uuidIn(v)
		if !ok {
			return nil, invalid("a space id is a UUID")
		}
		ref.ID = &id
	case "slug":
		ref.Slug, _ = v.(string)
		if ref.Slug == "" {
			return nil, invalid("an empty slug")
		}
	case "personal":
		ref.Personal = true
	default:
		return nil, invalid("a space is named by id, slug or personal")
	}
	s, err := f.d.Data.Space(ctx, c.Actor, ref)
	if err != nil {
		return nil, err
	}
	return f.spaceOut(s), nil
}

func (f *spacesFacet) create(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "CreateSpace")
	if err != nil {
		return nil, err
	}
	n := data.NewSpace{Name: sval.String(in, "name"), Slug: sval.String(in, "slug"), Kind: sval.String(in, "kind"),
		Description: sval.String(in, "description"), Key: sval.String(in, "key")}
	if id, ok := uuidIn(in["parent"]); ok {
		n.Parent = &id
	}
	s, err := f.d.Data.CreateSpace(ctx, c.Actor, n)
	if err != nil {
		return nil, err
	}
	return f.spaceOut(s), nil
}

func (f *spacesFacet) update(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "UpdateSpace")
	if err != nil {
		return nil, err
	}
	id, ok := uuidIn(in["id"])
	if !ok {
		return nil, invalid("a space id is a UUID")
	}
	var ch data.SpaceChange
	str := func(k string) *string {
		if s, ok := in[k].(string); ok {
			return &s
		}
		return nil
	}
	ch.Name, ch.Slug, ch.Description = str("name"), str("slug"), str("description")
	if b, ok := in["archived"].(bool); ok {
		ch.Archived = &b
	}
	if p, ok := uuidIn(in["parent"]); ok {
		ch.Parent = &p
	}
	ch.TopLevel, _ = in["topLevel"].(bool)
	s, err := f.d.Data.UpdateSpace(ctx, c.Actor, id, ch)
	if err != nil {
		return nil, err
	}
	return f.spaceOut(s), nil
}

func (f *spacesFacet) kinds(ctx context.Context, _ *session.ServerCall, _ caller) (any, error) {
	ks, err := f.d.Data.SpaceKinds(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(ks))
	for i, k := range ks {
		out[i] = f.mustStruct("SpaceKind", map[string]any{"kind": k.Kind, "plugin": k.Plugin, "label": k.Label, "description": opt(k.Description)})
	}
	return out, nil
}
