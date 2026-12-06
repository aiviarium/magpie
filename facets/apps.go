package facets

import (
	"context"
	"errors"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/apps"
	"github.com/aiviarium/magpie/data"
	"github.com/aiviarium/magpie/interfaces"
	"github.com/aiviarium/magpie/interfaces/conform/sval"
	"github.com/aiviarium/magpie/settings"
)

// magpie.apps: a node declares and removes its own namespace
// (node:<id> is app <id> with each "." written "-"), an administrator any.
// Everyone may list them.
type appsFacet struct{ base }

func buildApps(d Deps) (*node.Facet, error) {
	if d.Apps == nil {
		return nil, nil
	}
	f := &appsFacet{newBase(d, interfaces.Apps, "magpie.apps")}
	return f.bind(interfaces.Apps, "magpie.apps", map[string]handler{
		"Apps.declare": f.declare,
		"Apps.list":    f.list,
		"Apps.get":     f.get,
		"Apps.remove":  f.remove,
	})
}

// mayDeclare refuses a caller that is neither the app's node nor an
// administrator.
func (c caller) mayDeclare(ns string) error {
	if c.admin || api.IsNodeOf(c.Principal, ns) {
		return nil
	}
	return session.Errorf(status.PermissionDenied, "app %s is declared by its own node or an administrator", ns)
}

func (f *appsFacet) appOut(a apps.App) value.Struct {
	return f.mustStruct("App", map[string]any{"namespace": a.Namespace, "version": a.Version, "declaredBy": a.DeclaredBy,
		"declaredAt": a.DeclaredAt, "collections": anyList(a.Collections), "spaceKinds": anyList(a.SpaceKinds), "settings": anyList(a.Settings)})
}

func anyList(l []string) []any {
	out := make([]any, len(l))
	for i, s := range l {
		out[i] = s
	}
	return out
}

func (f *appsFacet) declare(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "AppDeclaration")
	if err != nil {
		return nil, err
	}
	d := apps.Declaration{Namespace: sval.String(in, "namespace"), Version: sval.String(in, "version"), Prune: in["prune"] == true, By: c.Principal}
	if d.Namespace == "" {
		id, ok := api.NodeApp(c.Principal)
		if !ok {
			return nil, invalid("%s is not a node, so the declaration names its namespace", c.Principal)
		}
		d.Namespace = id
	}
	if err := c.mayDeclare(d.Namespace); err != nil {
		return nil, err
	}
	if raw, ok := in["collections"].([]byte); ok && len(raw) > 0 {
		if d.Collections, err = data.ParseCollections(raw); err != nil {
			return nil, err
		}
	}
	if raw, ok := in["settings"].([]byte); ok && len(raw) > 0 {
		if d.Settings, err = settings.ParseDeclarations(raw); err != nil {
			return nil, err
		}
	}
	if l, ok := in["spaceKinds"].([]any); ok {
		for _, v := range l {
			k, err := f.t.Fields("AppSpaceKind", v)
			if err != nil {
				return nil, err
			}
			d.SpaceKinds = append(d.SpaceKinds, data.SpaceKindDef{ID: sval.String(k, "id"), Title: sval.String(k, "title"), Description: sval.String(k, "description")})
		}
	}
	a, err := f.d.Apps.Declare(ctx, d)
	f.audit(ctx, c, "magpie.apps.declare", data.AppURI(d.Namespace), api.Values{"version": d.Version, "prune": d.Prune}, err)
	var se *data.SchemaError
	if errors.As(err, &se) {
		reason := ""
		if len(se.Differences) > 0 {
			reason = se.Differences[0].Collection
			if fl := se.Differences[0].Field; fl != "" {
				reason += "." + fl
			}
		}
		return nil, f.t.Error(status.FailedPrecondition, se.Error(), "precondition", "Precondition",
			map[string]any{"reason": reason, "message": se.Error()})
	}
	if err != nil {
		return nil, err
	}
	return f.appOut(a), nil
}

func (f *appsFacet) list(ctx context.Context, _ *session.ServerCall, _ caller) (any, error) {
	l, err := f.d.Apps.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(l))
	for i, a := range l {
		out[i] = f.appOut(a)
	}
	return out, nil
}

func (f *appsFacet) get(ctx context.Context, call *session.ServerCall, _ caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	ns, _ := in.(string)
	a, err := f.d.Apps.Get(ctx, ns)
	if err != nil {
		return nil, err
	}
	return f.appOut(a), nil
}

func (f *appsFacet) remove(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "RemoveApp")
	if err != nil {
		return nil, err
	}
	ns, purge := sval.String(in, "namespace"), in["purge"] == true
	if err := c.mayDeclare(ns); err != nil {
		return nil, err
	}
	_, err = f.d.Apps.Remove(ctx, ns, purge)
	f.audit(ctx, c, "magpie.apps.remove", data.AppURI(ns), api.Values{"purge": purge}, err)
	return nil, err
}
