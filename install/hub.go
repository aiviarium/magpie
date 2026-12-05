package install

import (
	"context"
	"fmt"
	"time"

	"github.com/aiviarium/sparrow/go/admin"
	"github.com/aiviarium/sparrow/go/adminiface"
	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/keyauth"
	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/wire"

	"github.com/aiviarium/magpie/config"
	"github.com/aiviarium/magpie/slicectl"
)

// hubTimeout bounds one connection to the hub and each call on it.
const hubTimeout = 10 * time.Second

// connect connects a node to the hub.
func (i *Installer) connect(ctx context.Context, n *node.Node) error {
	ctx, cancel := context.WithTimeout(ctx, hubTimeout)
	defer cancel()
	if i.o.Connect != nil {
		return i.o.Connect(ctx, n)
	}
	return n.Dial(ctx, i.link.URL, config.Hub{TLSPin: i.hubPin, Address: i.hubAddress}.DialOptions(i.link))
}

// reaches reports whether key can reach the facet of the slice: false
// when the hub has no slice for it or grants it nothing on it.
func (i *Installer) reaches(ctx context.Context, key *keyauth.Key) (bool, error) {
	n := node.New(node.Options{Auth: key.Auth(keyauth.Audience(i.link.URL), time.Now())})
	if err := i.connect(ctx, n); err != nil {
		return false, fmt.Errorf("connect to the hub %s: %w", i.link.URL, err)
	}
	defer n.Close()
	ac, err := admin.NewClient(n.Session(), adminiface.SliceFacetPrefix+config.DefaultSlice)
	if err != nil {
		return false, nil
	}
	cctx, cancel := context.WithTimeout(ctx, hubTimeout)
	defer cancel()
	if _, err := ac.Get(cctx); err != nil {
		if session.Code(err) == status.PermissionDenied {
			return false, nil
		}
		return false, fmt.Errorf("read slice %s: %w", config.DefaultSlice, err)
	}
	return true, nil
}

// hub checks that Magpie's key reaches its slice of the hub, and adds the
// slice and the key's grant to the hub's document when it is given the
// hub administrator's credential.
func (i *Installer) hub(ctx context.Context) (string, error) {
	key, err := keyauth.Load(i.secretPath(controllerFile))
	if err != nil {
		return "", err
	}
	ok, err := i.reaches(ctx, key)
	if err != nil {
		return "", err
	}
	if ok {
		return "slice " + config.DefaultSlice + " is there", nil
	}
	if i.a.HubAdminTokenFile == "" {
		return "", fmt.Errorf("%s; then run this again, or pass --hub-admin-token-file", slicectl.Missing(config.DefaultSlice, config.DefaultSlice, key.Principal()))
	}
	if err := i.addSlice(ctx, key.Principal()); err != nil {
		return "", fmt.Errorf("adding slice %s to the hub: %w", config.DefaultSlice, err)
	}
	if ok, err = i.reaches(ctx, key); err != nil || !ok {
		if err == nil {
			err = fmt.Errorf("the key %s still cannot reach slice %s", key.Principal(), config.DefaultSlice)
		}
		return "", err
	}
	return "added slice " + config.DefaultSlice + " and the grant of " + key.Principal(), nil
}

// addSlice commits the slice and the key's manage grant on its facet to
// the hub's own document, as the administrator whose bearer token is in
// --hub-admin-token-file, and confirms it.
func (i *Installer) addSlice(ctx context.Context, principal string) error {
	token, err := config.ReadSecret(i.a.HubAdminTokenFile)
	if err != nil {
		return err
	}
	n := node.New(node.Options{Auth: &wire.Auth{Scheme: "bearer", Credentials: cbor.AppendText(nil, token)}})
	if err := i.connect(ctx, n); err != nil {
		return fmt.Errorf("connect to the hub as its administrator: %w", err)
	}
	defer n.Close()
	ac, err := admin.NewClient(n.Session(), "")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*hubTimeout)
	defer cancel()
	snap, err := ac.Get(ctx)
	if err != nil {
		return err
	}
	cfg := admin.EmptyConfig()
	if snap.Config != nil {
		cfg = snap.Config.Clone()
	}
	if cfg.Slices == nil {
		cfg.Slices = map[string]*admin.Slice{}
	}
	if cfg.Slices[config.DefaultSlice] == nil {
		cfg.Slices[config.DefaultSlice] = &admin.Slice{Scope: []string{config.DefaultSlice + ".*"}}
	}
	grant := admin.Grant{Principal: principal, Target: adminiface.SliceFacetPrefix + config.DefaultSlice, Level: admin.LevelManage}
	have := false
	for _, g := range cfg.Grants {
		have = have || g == grant
	}
	if !have {
		cfg.Grants = append(cfg.Grants, grant)
	}
	rev, err := ac.Commit(ctx, snap.Revision, cfg, uint64(hubTimeout/time.Millisecond))
	if err != nil {
		if ps := admin.ProblemsOf(err); len(ps) > 0 {
			return fmt.Errorf("the hub refuses the document: %v", ps)
		}
		return err
	}
	return ac.Confirm(ctx, rev)
}
