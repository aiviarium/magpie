package facets

import (
	"context"
	"errors"

	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/ids"
	"github.com/aiviarium/rookery/platform/sources"
)

// The Spaces service of rookery.sources: what a space works from. View on
// the space reads the list and use changes it. Each source keeps its own
// access: a repository's, a host's for a folder (use, as the file methods
// need), an entity's for a document. Of a source the caller can't reach,
// the list shows only its kind and the label a member gave it: no title,
// path or reference, which would tell what the source is.

// hostNode is a host's node at the hub, as rookeryd names it.
func hostNode(id [16]byte) string { return "host." + ids.Hex(id) }

func hostURI(id [16]byte) string { return "host://" + ids.Hex(id) }

// space checks the caller's level on a space: one they may not view is
// not found.
func (f *sourcesFacet) space(ctx context.Context, c caller, id [16]byte, need api.Level) error {
	uri := sources.SpaceURI(id)
	l, err := f.level(ctx, c, uri)
	if err != nil {
		return err
	}
	if l < api.LevelView {
		return f.t.NotFound("space", ids.Hex(id))
	}
	if l < need {
		return f.denied(uri, need)
	}
	return nil
}

// sourceView is what the caller may see of a source.
type sourceView struct {
	title   string
	visible bool
}

func (f *sourcesFacet) views(ctx context.Context, c caller, list []sources.Source) ([]sourceView, error) {
	out := make([]sourceView, len(list))
	var uris []string
	for _, x := range list {
		if x.Kind == sources.KindDocument {
			uris = append(uris, x.URI)
		}
	}
	titles := map[string]string{}
	if len(uris) > 0 && f.d.Entities != nil {
		es, err := f.d.Entities.Resolve(ctx, c.viewer(), uris)
		if err != nil {
			return nil, err
		}
		for _, e := range es {
			titles[e.URI] = e.Title
		}
	}
	for i, x := range list {
		switch x.Kind {
		case sources.KindRepository:
			r, err := f.d.Sources.Repository(ctx, *x.Repository)
			if err != nil {
				continue
			}
			if l, err := f.level(ctx, c, r.URI()); err == nil && l >= api.LevelView {
				out[i] = sourceView{title: r.Name, visible: true}
			}
		case sources.KindFolder:
			l, err := f.level(ctx, c, hostURI(*x.Host))
			if err != nil || l < api.LevelUse {
				continue
			}
			if name, err := f.d.Sources.HostName(ctx, *x.Host); err == nil {
				out[i] = sourceView{title: name + ":" + x.Path, visible: true}
			}
		case sources.KindDocument:
			if t, ok := titles[x.URI]; ok {
				out[i] = sourceView{title: t, visible: true}
			}
		}
	}
	return out, nil
}

func (f *sourcesFacet) sourceOut(x sources.Source, v sourceView) value.Struct {
	m := map[string]any{"id": value.UUID(x.ID), "space": value.UUID(x.Space), "kind": f.t.Enum("SourceKind." + x.Kind),
		"visible": v.visible, "createdAt": x.CreatedAt, "createdBy": x.CreatedBy}
	if x.Label != "" {
		m["label"] = x.Label
	}
	if !v.visible {
		return f.mustStruct("Source", m)
	}
	switch x.Kind {
	case sources.KindRepository:
		m["repository"] = value.UUID(*x.Repository)
		m["uri"] = sources.RepositoryURI(*x.Repository)
	case sources.KindFolder:
		m["host"], m["node"], m["path"] = value.UUID(*x.Host), hostNode(*x.Host), x.Path
	case sources.KindDocument:
		m["uri"] = x.URI
	}
	if v.title != "" {
		m["title"] = v.title
	}
	return f.mustStruct("Source", m)
}

func (f *sourcesFacet) addSource(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "AddSource")
	if err != nil {
		return nil, err
	}
	sp, ok := uuidIn(in["space"])
	if !ok {
		return nil, invalid("a space id is a UUID")
	}
	if err := f.space(ctx, c, sp, api.LevelUse); err != nil {
		return nil, err
	}
	n := sources.NewSource{Space: sp, Kind: f.t.EnumName(in["kind"]), Label: sval.String(in, "label"), By: c.by()}
	switch n.Kind {
	case sources.KindRepository:
		r, _, err := f.repoIn(ctx, c, in["repository"], api.LevelView)
		if err != nil {
			return nil, err
		}
		n.Repository = &r.ID
	case sources.KindFolder:
		h, ok := uuidIn(in["host"])
		if !ok {
			return nil, invalid("a folder names its host")
		}
		_, err := f.d.Sources.HostName(ctx, h)
		if errors.Is(err, api.ErrNotFound) {
			return nil, f.t.NotFound("host", ids.Hex(h))
		}
		if err != nil {
			return nil, err
		}
		// A folder is read and written through the host's file methods,
		// which need use on the host.
		l, err := f.level(ctx, c, hostURI(h))
		if err != nil {
			return nil, err
		}
		if l < api.LevelView {
			return nil, f.t.NotFound("host", ids.Hex(h))
		}
		if l < api.LevelUse {
			return nil, f.denied(hostURI(h), api.LevelUse)
		}
		n.Host, n.Path = &h, sval.String(in, "path")
	case sources.KindDocument:
		uri := sval.String(in, "uri")
		if f.d.Entities == nil {
			return nil, f.t.NotFound("entity", uri)
		}
		e, err := f.d.Entities.Get(ctx, c.viewer(), uri)
		if errors.Is(err, api.ErrNotFound) {
			return nil, f.t.NotFound("entity", uri)
		}
		if err != nil {
			return nil, err
		}
		n.URI = e.URI
	}
	x, err := f.d.Sources.AddSource(ctx, n)
	if err != nil {
		return nil, err
	}
	vs, err := f.views(ctx, c, []sources.Source{x})
	if err != nil {
		return nil, err
	}
	return f.sourceOut(x, vs[0]), nil
}

func (f *sourcesFacet) spaceSources(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	sp, ok := uuidIn(in)
	if !ok {
		return nil, invalid("a space id is a UUID")
	}
	if err := f.space(ctx, c, sp, api.LevelView); err != nil {
		return nil, err
	}
	list, err := f.d.Sources.SpaceSources(ctx, sp)
	if err != nil {
		return nil, err
	}
	vs, err := f.views(ctx, c, list)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(list))
	for i, x := range list {
		out[i] = f.sourceOut(x, vs[i])
	}
	return out, nil
}

// sourceIn is a source of a space the caller holds need on.
func (f *sourcesFacet) sourceIn(ctx context.Context, c caller, v any, need api.Level) (sources.Source, error) {
	id, ok := uuidIn(v)
	if !ok {
		return sources.Source{}, invalid("a source id is a UUID")
	}
	x, err := f.d.Sources.SpaceSource(ctx, id)
	if errors.Is(err, api.ErrNotFound) {
		return x, f.t.NotFound("source", ids.Hex(id))
	}
	if err != nil {
		return x, err
	}
	if err := f.space(ctx, c, x.Space, need); err != nil {
		if session.Code(err) == status.NotFound {
			return x, f.t.NotFound("source", ids.Hex(id))
		}
		return x, err
	}
	return x, nil
}

func (f *sourcesFacet) updateSource(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "UpdateSource")
	if err != nil {
		return nil, err
	}
	x, err := f.sourceIn(ctx, c, in["id"], api.LevelUse)
	if err != nil {
		return nil, err
	}
	var label *string
	if v, ok := in["label"].(string); ok {
		label = &v
	}
	var pos *int
	if v, ok := in["position"].(uint64); ok {
		p := int(min(v, sources.MaxSources))
		pos = &p
	}
	x, err = f.d.Sources.UpdateSource(ctx, x.ID, label, pos)
	if err != nil {
		return nil, err
	}
	vs, err := f.views(ctx, c, []sources.Source{x})
	if err != nil {
		return nil, err
	}
	return f.sourceOut(x, vs[0]), nil
}

func (f *sourcesFacet) removeSource(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	x, err := f.sourceIn(ctx, c, in, api.LevelUse)
	if session.Code(err) == status.NotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return nil, f.d.Sources.RemoveSource(ctx, x.ID)
}
