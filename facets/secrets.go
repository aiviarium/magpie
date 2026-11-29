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
)

// rookery.secrets: a namespace's global secrets are its owner's (the
// plugin, or node:<namespace>) and an administrator's; a person's own are
// theirs alone, an administrator's included. A plugin's host half reaches
// its own namespace only, and a person's own secrets there only while it
// serves that person.
type secretsFacet struct{ base }

func buildSecrets(d Deps) (*node.Facet, error) {
	f := &secretsFacet{newBase(d, interfaces.Secrets, "rookery.secrets")}
	return f.bind(interfaces.Secrets, "rookery.secrets", map[string]handler{
		"Secrets.list":   f.list,
		"Secrets.get":    f.get,
		"Secrets.set":    f.set,
		"Secrets.delete": f.delete,
		"Secrets.rename": f.rename,
	})
}

func rookerySecrets() error {
	return session.Errorf(status.PermissionDenied, "the secrets of namespace %s are Rookery's own and not served", api.RookeryNamespace)
}

func secretResource(k api.SecretKey) string { return "secret://" + k.Namespace + "/" + k.Name }

// key reads a SecretKey and checks the caller may use it.
func (f *secretsFacet) key(c caller, v any) (api.SecretKey, error) {
	in, err := f.t.Fields("SecretKey", v)
	if err != nil {
		return api.SecretKey{}, err
	}
	k := api.SecretKey{Namespace: sval.String(in, "namespace"), Name: sval.String(in, "name")}
	if k.Namespace == "" {
		return k, invalid("a secret has a namespace")
	}
	if k.Namespace == api.RookeryNamespace {
		return k, rookerySecrets()
	}
	if err := c.pluginNamespace(k.Namespace); err != nil {
		return k, err
	}
	switch f.t.EnumName(in["scope"]) {
	case "global":
		if !c.ownsNamespace(k.Namespace) {
			return k, session.Errorf(status.PermissionDenied, "the global secrets of %s are %s's and an administrator's", k.Namespace, k.Namespace)
		}
	case "user":
		k.Owner = c.ownPrincipal()
		if k.Owner == "" {
			return k, invalid("the caller has no secrets of its own; use global")
		}
	default:
		return k, invalid("a secret's scope is global or user")
	}
	return k, nil
}

func (f *secretsFacet) keyOut(k api.SecretKey) value.Struct {
	scope := "global"
	if !k.Global() {
		scope = "user"
	}
	return f.mustStruct("SecretKey", map[string]any{"namespace": k.Namespace, "name": k.Name, "scope": f.t.Enum("SecretScope." + scope)})
}

func (f *secretsFacet) list(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "SecretQuery")
	if err != nil {
		return nil, err
	}
	q := api.SecretQuery{Namespace: sval.String(in, "namespace")}
	if q.Namespace == api.RookeryNamespace {
		return nil, rookerySecrets()
	}
	if c.Plugin != "" {
		q.Namespace = c.Plugin
	}
	scope := f.t.EnumName(in["scope"])
	own := c.ownPrincipal()
	var owners []string
	if scope != "user" {
		owners = append(owners, "")
	}
	if scope != "global" && own != "" {
		owners = append(owners, own)
	}
	q.Owners = owners
	if len(owners) == 0 {
		return []any{}, nil
	}
	infos, err := f.d.Platform.Secrets().List(ctx, q)
	if err != nil {
		return nil, err
	}
	out := []any{}
	for _, i := range infos {
		// Global ones only of namespaces the caller owns; Rookery's never.
		if i.Key.Namespace == api.RookeryNamespace || i.Key.Global() && !c.ownsNamespace(i.Key.Namespace) {
			continue
		}
		out = append(out, f.mustStruct("SecretInfo", map[string]any{"key": f.keyOut(i.Key), "updatedAt": i.UpdatedAt, "updatedBy": i.UpdatedBy}))
	}
	return out, nil
}

func (f *secretsFacet) get(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	k, err := f.key(c, in)
	if err != nil {
		return nil, err
	}
	v, err := f.d.Platform.Secrets().Get(ctx, k)
	if err != nil {
		return nil, err
	}
	return v, nil
}

func (c caller) by() string {
	if c.Plugin != "" && c.Principal == "" {
		return "plugin:" + c.Plugin
	}
	return c.Principal
}

func (f *secretsFacet) set(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "SetSecret")
	if err != nil {
		return nil, err
	}
	k, err := f.key(c, in["key"])
	if err != nil {
		return nil, err
	}
	v, _ := in["value"].([]byte)
	err = f.d.Platform.Secrets().Set(ctx, k, v, c.by())
	f.audit(ctx, c, "secret.set", secretResource(k), api.Values{"scope": scopeName(k)}, err)
	return nil, err
}

func scopeName(k api.SecretKey) string {
	if k.Global() {
		return "global"
	}
	return "user"
}

func (f *secretsFacet) delete(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	k, err := f.key(c, in)
	if err != nil {
		return nil, err
	}
	gone, err := f.d.Platform.Secrets().Delete(ctx, k)
	if gone || err != nil {
		f.audit(ctx, c, "secret.delete", secretResource(k), api.Values{"scope": scopeName(k)}, err)
	}
	return nil, err
}

func (f *secretsFacet) rename(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "RenameSecret")
	if err != nil {
		return nil, err
	}
	k, err := f.key(c, in["key"])
	if err != nil {
		return nil, err
	}
	name := sval.String(in, "name")
	err = f.d.Platform.Secrets().Rename(ctx, k, name, c.by())
	f.audit(ctx, c, "secret.rename", secretResource(api.SecretKey{Namespace: k.Namespace, Name: name}), api.Values{"from": k.Name}, err)
	return nil, err
}
