package facets_test

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"slices"
	"testing"

	"github.com/aiviarium/sparrow/go/directoryiface"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"
)

// magpie.directory: sparrow.directory from the people and groups. ada is
// the administrator, mo a person with a picture.
func TestDirectory(t *testing.T) {
	e, _ := newFacEnv(t)
	dt, bt, ut := e.ty("magpie.directory"), e.ty("magpie.blobs"), e.ty("magpie.users")
	entry := func(v any) map[string]any { return e.fields("magpie.directory", "DirectoryEntry", v) }
	byPrincipal := func(v any) map[string]map[string]any {
		out := map[string]map[string]any{}
		l, _ := v.([]any)
		for _, x := range l {
			m := entry(x)
			out[m["principal"].(string)] = m
		}
		return out
	}

	pic := []byte("\x89PNG a made-up picture")
	in := map[string]any{"name": "mo.png", "contentType": "image/png", "data": value.Token(1), "size": uint64(len(pic))}
	cc := e.open(mo, "magpie.blobs", "Blobs.put", bt.MustStruct("BlobPut", in))
	w := cc.Writer(e.ctx, 1)
	go func() {
		_, _ = w.Write(pic)
		_ = w.Close()
	}()
	out, err := cc.Response(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	id := e.fields("magpie.blobs", "BlobInfo", out)["id"]
	e.must(mo, "magpie.users", "Users.updateMe", ut.MustStruct("ProfileUpdate", map[string]any{"avatar": id, "name": "Mo Example"}))
	sum := sha256.Sum256(pic)
	hash := append([]byte{directoryiface.AvatarHashFirst}, sum[:]...)

	me := entry(e.must(mo, "magpie.directory", "Directory.self", nil))
	if me["principal"] != mo || me["name"] != "Mo Example" || !bytes.Equal(me["avatar"].([]byte), hash) {
		t.Fatalf("mo's own entry: %v", me)
	}
	if a := entry(e.must(ada, "magpie.directory", "Directory.self", nil)); !slices.Contains(strs(a["groups"]), "group:admins") {
		t.Fatalf("ada's groups: %v", a)
	}
	_, err = e.call(notes, "magpie.directory", "Directory.self", nil)
	wantCode(t, "a node's own entry", err, status.NotFound)

	got := byPrincipal(e.must(mo, "magpie.directory", "Directory.lookup",
		[]any{ada, mo, mo, "user:nobody@login.example.test", "group:admins", "group:nobody", notes}))
	if len(got) != 3 || got[ada] == nil || got[mo] == nil || got["group:admins"]["name"] != "admins" {
		t.Fatalf("lookup: %v", got)
	}
	many := make([]any, directoryiface.MaxLookup+1)
	for i := range many {
		many[i] = "user:someone@login.example.test"
	}
	_, err = e.call(mo, "magpie.directory", "Directory.lookup", many)
	wantCode(t, "too many principals", err, status.InvalidArgument)

	search := func(text string, kinds ...string) map[string]map[string]any {
		in := map[string]any{"text": text}
		if len(kinds) > 0 {
			ks := make([]any, len(kinds))
			for i, k := range kinds {
				ks[i] = k
			}
			in["kinds"] = ks
		}
		return byPrincipal(e.must(ada, "magpie.directory", "Directory.search", dt.MustStruct("DirectorySearch", in)))
	}
	if got := search("Mo Ex", "user"); got[mo] == nil || len(got) != 1 {
		t.Fatalf("search for mo: %v", got)
	}
	if got := search("adm", "group"); got["group:admins"] == nil || len(got) != 1 {
		t.Fatalf("search for a group: %v", got)
	}
	if got := search("adm", "user"); got["group:admins"] != nil {
		t.Fatalf("kinds: %v", got)
	}

	a := e.fields("magpie.directory", "Avatar", e.must(ada, "magpie.directory", "Directory.avatar", hash))
	if a["mediaType"] != "image/png" || !bytes.Equal(a["data"].([]byte), pic) {
		t.Fatalf("the picture: %v", a)
	}
	for _, bad := range [][]byte{nil, hash[1:], append([]byte{0x02}, sum[:]...), bytes.Repeat([]byte{1}, 33)} {
		_, err := e.call(ada, "magpie.directory", "Directory.avatar", bad)
		wantCode(t, fmt.Sprintf("no picture %x", bad), err, status.NotFound)
	}
}
