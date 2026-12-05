package facets

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"strings"

	"github.com/aiviarium/sparrow/go/directoryiface"
	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/interfaces"
	"github.com/aiviarium/magpie/interfaces/conform/sval"
)

// magpie.directory serves sparrow.directory from Magpie's people and
// groups: everyone who may call it sees the people who are not disabled,
// as magpie.users' search does. A picture is listed when it fits the
// directory's limits (64 KiB, PNG, JPEG or WebP); a larger one is only
// magpie.users'.
type directoryFacet struct{ base }

func buildDirectory(d Deps) (*node.Facet, error) {
	f := &directoryFacet{newBase(d, interfaces.Directory, "magpie.directory")}
	return f.bind(interfaces.Directory, "magpie.directory", map[string]handler{
		"Directory.self":   f.self,
		"Directory.lookup": f.lookup,
		"Directory.search": f.search,
		"Directory.avatar": f.avatar,
	})
}

// directoryTypes are the pictures sparrow.directory carries.
var directoryTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/webp": true}

// groupNames maps the groups' ids to their principals.
func (f *directoryFacet) groupNames(ctx context.Context) (map[[16]byte]string, []api.Group, error) {
	gs, err := f.d.Platform.Users().Groups(ctx)
	if err != nil {
		return nil, nil, err
	}
	m := make(map[[16]byte]string, len(gs))
	for _, g := range gs {
		m[g.ID] = g.Principal
	}
	return m, gs, nil
}

// avatarHash is a person's picture as the directory names it, or nil.
func (f *directoryFacet) avatarHash(ctx context.Context, u api.User) []byte {
	if u.Avatar == nil || f.d.Blobs == nil {
		return nil
	}
	b, err := f.d.Blobs.Get(ctx, *u.Avatar)
	if err != nil || b.Size > directoryiface.MaxAvatarBytes || !directoryTypes[strings.ToLower(b.ContentType)] {
		return nil
	}
	return append([]byte{directoryiface.AvatarHashFirst}, b.SHA256...)
}

func (f *directoryFacet) personOut(ctx context.Context, u api.User, groups map[[16]byte]string) value.Struct {
	name := u.Name
	if name == "" {
		name = u.Handle
	}
	if name == "" {
		name = subjectOf(u.Principal)
	}
	m := map[string]any{"principal": u.Principal, "name": name}
	if h := f.avatarHash(ctx, u); h != nil {
		m["avatar"] = h
	}
	gs := []any{}
	for _, id := range u.Groups {
		if p, ok := groups[id]; ok {
			gs = append(gs, p)
		}
	}
	m["groups"] = gs
	return f.mustStruct("DirectoryEntry", m)
}

func (f *directoryFacet) groupOut(g api.Group) value.Struct {
	return f.mustStruct("DirectoryEntry", map[string]any{"principal": g.Principal, "name": g.Name})
}

func (f *directoryFacet) self(ctx context.Context, _ *session.ServerCall, c caller) (any, error) {
	if !strings.HasPrefix(c.Principal, "user:") {
		return nil, session.Errorf(status.NotFound, "the directory has no entry for %s", c.Principal)
	}
	u, err := f.d.Platform.Users().GetByPrincipal(ctx, c.Principal)
	if err != nil {
		return nil, err
	}
	groups, _, err := f.groupNames(ctx)
	if err != nil {
		return nil, err
	}
	return f.personOut(ctx, u, groups), nil
}

func (f *directoryFacet) lookup(ctx context.Context, call *session.ServerCall, _ caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	asked := strings_(listOf(in))
	if len(asked) > directoryiface.MaxLookup {
		return nil, invalid("a lookup asks for at most %d principals", directoryiface.MaxLookup)
	}
	groups, gs, err := f.groupNames(ctx)
	if err != nil {
		return nil, err
	}
	out := []any{}
	seen := map[string]bool{}
	for _, p := range asked {
		if seen[p] {
			continue
		}
		seen[p] = true
		switch {
		case strings.HasPrefix(p, "user:"):
			u, err := f.d.Platform.Users().GetByPrincipal(ctx, p)
			if errors.Is(err, api.ErrNotFound) || err == nil && u.Disabled {
				continue
			}
			if err != nil {
				return nil, err
			}
			out = append(out, f.personOut(ctx, u, groups))
		case strings.HasPrefix(p, "group:"):
			for _, g := range gs {
				if g.Principal == p {
					out = append(out, f.groupOut(g))
				}
			}
		}
	}
	return out, nil
}

// listOf is a list input.
func listOf(v any) []any {
	l, _ := v.([]any)
	return l
}

func (f *directoryFacet) search(ctx context.Context, call *session.ServerCall, _ caller) (any, error) {
	in, err := f.input(call, "DirectorySearch")
	if err != nil {
		return nil, err
	}
	text := strings.TrimSpace(sval.String(in, "text"))
	limit := int(sval.Uint(in, "limit"))
	if limit <= 0 {
		limit = directoryiface.DefaultSearch
	}
	limit = min(limit, directoryiface.MaxSearch)
	kinds := map[string]bool{}
	for _, k := range strings_(listOf(in["kinds"])) {
		kinds[k] = true
	}
	all := len(kinds) == 0
	groups, gs, err := f.groupNames(ctx)
	if err != nil {
		return nil, err
	}
	out := []any{}
	if all || kinds["user"] {
		us, err := f.d.Platform.Users().Search(ctx, text, limit)
		if err != nil {
			return nil, err
		}
		for _, u := range us {
			if !u.Disabled {
				out = append(out, f.personOut(ctx, u, groups))
			}
		}
	}
	if all || kinds["group"] {
		low := strings.ToLower(text)
		for _, g := range gs {
			if len(out) >= limit {
				break
			}
			if strings.Contains(strings.ToLower(g.Name), low) {
				out = append(out, f.groupOut(g))
			}
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *directoryFacet) avatar(ctx context.Context, call *session.ServerCall, _ caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	hash, _ := in.([]byte)
	none := session.Errorf(status.NotFound, "the directory has no picture with this hash")
	if len(hash) != 1+sha256.Size || hash[0] != directoryiface.AvatarHashFirst || f.d.Blobs == nil {
		return nil, none
	}
	ids, err := f.d.Blobs.WithSHA256(ctx, hash[1:])
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		ok, err := f.d.Platform.Users().IsAvatar(ctx, id)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		b, err := f.d.Blobs.Get(ctx, id)
		if err != nil || b.Size > directoryiface.MaxAvatarBytes || !directoryTypes[strings.ToLower(b.ContentType)] {
			continue
		}
		r, _, err := f.d.Blobs.Open(b, 0, 0)
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil {
			return nil, err
		}
		if sum := sha256.Sum256(data); !bytes.Equal(sum[:], hash[1:]) {
			continue
		}
		return f.mustStruct("Avatar", map[string]any{"mediaType": strings.ToLower(b.ContentType), "data": data}), nil
	}
	return nil, none
}
