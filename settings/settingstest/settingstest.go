// Package settingstest checks that an implementation of settings.Storage
// behaves as the settings expect. The Postgres storage and the SQLite one
// run the same checks (storage.conformance.one_suite).
package settingstest

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/aiviarium/magpie/settings"
)

// Backend is a fresh, migrated, empty backend for one check.
type Backend struct {
	Storage settings.Storage
	// NewSpace makes a space in id with parent, for Ancestors. It is nil
	// when the backend cannot make one.
	NewSpace func(ctx context.Context, id [16]byte, parent *[16]byte) error
}

// Backing makes a Backend and returns a function that opens another handle
// on it (storage.conformance.fresh_backend,
// storage.conformance.restart_checks).
type Backing func(t *testing.T) (open func() Backend)

// Run runs every check of settings.Storage.
func Run(t *testing.T, backing Backing) {
	t.Run("storage.settings.value_per_layer", func(t *testing.T) { t.Parallel(); setDeclarations(t, backing(t)()) })
	t.Run("storage.settings.value_per_layer (counts)", func(t *testing.T) { t.Parallel(); declarationCounts(t, backing(t)()) })
	t.Run("storage.settings.forget_settings", func(t *testing.T) { t.Parallel(); forgetDeclarations(t, backing(t)()) })
	t.Run("storage.settings.value_checked", func(t *testing.T) { t.Parallel(); putValue(t, backing(t)()) })
	t.Run("storage.settings.resolve_chain", func(t *testing.T) { t.Parallel(); values(t, backing(t)()) })
	t.Run("storage.settings.value_per_layer (delete)", func(t *testing.T) { t.Parallel(); deleteValue(t, backing(t)()) })
	t.Run("storage.access.space_parent", func(t *testing.T) { t.Parallel(); ancestors(t, backing(t)()) })
	t.Run("storage.conformance.restart_checks", func(t *testing.T) { t.Parallel(); restart(t, backing(t)) })
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return c
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func decl(key, title string) []byte {
	b, err := json.Marshal(settings.Declaration{Namespace: "notes", Key: key, Title: title, Type: "string"})
	if err != nil {
		panic(err)
	}
	return b
}

// setDeclarations replaces every declaration an app made
// (storage.settings.value_per_layer's declarations, storage.apps.declare_as_a_whole).
func setDeclarations(t *testing.T, b Backend) {
	c := ctx(t)
	s := b.Storage
	if got, err := s.Declarations(c, "notes"); err != nil || len(got) != 0 {
		t.Fatalf("a fresh backend: %v %v", got, err)
	}
	must(t, s.SetDeclarations(c, "notes", map[string][]byte{"notes.a": decl("notes.a", "A"), "notes.b": decl("notes.b", "B")}))
	got, err := s.Declarations(c, "notes")
	must(t, err)
	if len(got) != 2 {
		t.Fatalf("the declarations: %d", len(got))
	}
	// By key.
	var keys []string
	for _, raw := range got {
		var d settings.Declaration
		must(t, json.Unmarshal(raw, &d))
		keys = append(keys, d.Key)
	}
	if keys[0] != "notes.a" || keys[1] != "notes.b" {
		t.Fatalf("the declarations in order: %v", keys)
	}
	// A second set replaces the first: what it leaves out goes.
	must(t, s.SetDeclarations(c, "notes", map[string][]byte{"notes.b": decl("notes.b", "B2"), "notes.c": decl("notes.c", "C")}))
	got, err = s.Declarations(c, "notes")
	must(t, err)
	if len(got) != 2 {
		t.Fatalf("after replacing: %d", len(got))
	}
	for _, raw := range got {
		var d settings.Declaration
		must(t, json.Unmarshal(raw, &d))
		if d.Key == "notes.a" {
			t.Fatal("a replaced declaration is still there")
		}
	}
	// Declarations are each namespace's.
	must(t, s.SetDeclarations(c, "tasks", map[string][]byte{"tasks.a": []byte(`{"namespace":"tasks","key":"tasks.a","title":"A","type":"string"}`)}))
	if got, err := s.Declarations(c, "notes"); err != nil || len(got) != 2 {
		t.Fatalf("tasks changed notes: %v %v", got, err)
	}
}

// declarationCounts answers how many declarations each namespace has.
func declarationCounts(t *testing.T, b Backend) {
	c := ctx(t)
	counts, err := b.Storage.DeclarationCounts(c)
	must(t, err)
	if len(counts) != 0 {
		t.Fatalf("a fresh backend: %v", counts)
	}
	must(t, b.Storage.SetDeclarations(c, "notes", map[string][]byte{"notes.a": decl("notes.a", "A"), "notes.b": decl("notes.b", "B")}))
	must(t, b.Storage.SetDeclarations(c, "tasks", map[string][]byte{"tasks.a": decl("tasks.a", "A")}))
	counts, err = b.Storage.DeclarationCounts(c)
	must(t, err)
	if counts["notes"] != 2 || counts["tasks"] != 1 || len(counts) != 2 {
		t.Fatalf("the counts: %v", counts)
	}
}

// forgetDeclarations forgets an app's declarations, and with purge its
// values too (storage.settings.forget_settings).
func forgetDeclarations(t *testing.T, b Backend) {
	c := ctx(t)
	s := b.Storage
	must(t, s.SetDeclarations(c, "notes", map[string][]byte{"notes.a": decl("notes.a", "A")}))
	must(t, s.PutValue(c, "notes", "notes.a", settings.ScopeGlobal, "", settings.Stored{Value: []byte(`"x"`)}, "user:ada"))
	must(t, s.ForgetDeclarations(c, "notes", false))
	if got, err := s.Declarations(c, "notes"); err != nil || len(got) != 0 {
		t.Fatalf("the declarations: %v %v", got, err)
	}
	if v, err := s.Values(c, "notes", nil, []settings.At{{Scope: settings.ScopeGlobal}}); err != nil || !bytes.Equal(v["notes.a"][string(settings.ScopeGlobal)+"|"].Value, []byte(`"x"`)) {
		t.Fatalf("an unpurged value: %v %v", v, err)
	}
	// With purge the values go too.
	must(t, s.SetDeclarations(c, "notes", map[string][]byte{"notes.a": decl("notes.a", "A")}))
	must(t, s.ForgetDeclarations(c, "notes", true))
	if v, err := s.Values(c, "notes", nil, []settings.At{{Scope: settings.ScopeGlobal}}); err != nil || len(v) != 0 {
		t.Fatalf("a purged value: %v %v", v, err)
	}
}

// putValue sets a value at a layer, replacing it there.
func putValue(t *testing.T, b Backend) {
	c := ctx(t)
	s := b.Storage
	at := settings.At{Scope: settings.ScopeUser, Principal: "user:ada"}
	first := settings.Stored{Value: []byte(`1`)}
	must(t, s.PutValue(c, "notes", "notes.a", at.Scope, at.Subject(), first, "user:ada"))
	must(t, s.PutValue(c, "notes", "notes.a", at.Scope, at.Subject(), settings.Stored{Value: []byte(`2`)}, "user:bob"))
	got, err := s.Values(c, "notes", nil, []settings.At{at})
	must(t, err)
	want := settings.Stored{Value: []byte(`2`)}
	if g := got["notes.a"][string(at.Scope)+"|"+at.Subject()]; string(g.Value) != string(want.Value) {
		t.Fatalf("the replaced value: %v", got)
	}
}

// values answers the values of a namespace's keys at the layers given.
func values(t *testing.T, b Backend) {
	c := ctx(t)
	s := b.Storage
	global := settings.At{Scope: settings.ScopeGlobal}
	space := settings.At{Scope: settings.ScopeSpace, Space: [16]byte{1}}
	user := settings.At{Scope: settings.ScopeUser, Principal: "user:ada"}
	member := settings.At{Scope: settings.ScopeMember, Principal: "user:ada", Space: space.Space}
	must(t, s.PutValue(c, "notes", "notes.a", global.Scope, "", settings.Stored{Value: []byte(`"g"`), Locked: true}, "user:ada"))
	must(t, s.PutValue(c, "notes", "notes.a", space.Scope, space.Subject(), settings.Stored{Value: []byte(`"s"`)}, "user:ada"))
	must(t, s.PutValue(c, "notes", "notes.a", user.Scope, user.Subject(), settings.Stored{Value: []byte(`"u"`)}, "user:ada"))
	must(t, s.PutValue(c, "notes", "notes.b", member.Scope, member.Subject(), settings.Stored{Sealed: []byte{1, 2, 3}}, "user:ada"))
	must(t, s.PutValue(c, "tasks", "tasks.a", global.Scope, "", settings.Stored{Value: []byte(`"t"`)}, "user:ada"))
	got, err := s.Values(c, "notes", nil, []settings.At{global, space, user, member})
	must(t, err)
	if len(got) != 2 {
		t.Fatalf("the values: %v", got)
	}
	if g := got["notes.a"][string(global.Scope)+"|"]; string(g.Value) != `"g"` || !g.Locked {
		t.Fatalf("the global value: %+v", g)
	}
	if u := got["notes.a"][string(user.Scope)+"|"+user.Subject()]; string(u.Value) != `"u"` {
		t.Fatalf("the user value: %+v", u)
	}
	if sb := got["notes.b"][string(member.Scope)+"|"+member.Subject()]; len(sb.Sealed) != 3 || sb.Value != nil {
		t.Fatalf("the sealed value: %+v", sb)
	}
	// One key only.
	key := "notes.a"
	got, err = s.Values(c, "notes", &key, []settings.At{global})
	must(t, err)
	if len(got) != 1 || got["notes.a"] == nil {
		t.Fatalf("one key: %v", got)
	}
	// A layer not asked for is left out.
	got, err = s.Values(c, "notes", nil, []settings.At{global})
	must(t, err)
	if len(got["notes.a"]) != 1 {
		t.Fatalf("values of other layers: %v", got)
	}
}

// deleteValue takes a value away and answers whether there was one.
func deleteValue(t *testing.T, b Backend) {
	c := ctx(t)
	s := b.Storage
	at := settings.At{Scope: settings.ScopeGlobal}
	must(t, s.PutValue(c, "notes", "notes.a", at.Scope, "", settings.Stored{Value: []byte(`1`)}, "user:ada"))
	gone, err := s.DeleteValue(c, "notes", "notes.a", at.Scope, at.Subject())
	must(t, err)
	if !gone {
		t.Fatal("deleting an existing value answered false")
	}
	if v, err := s.Values(c, "notes", nil, []settings.At{at}); err != nil || len(v) != 0 {
		t.Fatalf("after deleting: %v %v", v, err)
	}
	gone, err = s.DeleteValue(c, "notes", "notes.a", at.Scope, at.Subject())
	must(t, err)
	if gone {
		t.Fatal("deleting a missing value answered true")
	}
}

// ancestors answers a space and its spaces, outermost first.
func ancestors(t *testing.T, b Backend) {
	if b.NewSpace == nil {
		t.Skip("the backend gives no way to make a space")
	}
	c := ctx(t)
	root, child, grandchild := [16]byte{1}, [16]byte{2}, [16]byte{3}
	must(t, b.NewSpace(c, root, nil))
	must(t, b.NewSpace(c, child, &root))
	must(t, b.NewSpace(c, grandchild, &child))
	got, err := b.Storage.Ancestors(c, grandchild)
	must(t, err)
	if len(got) != 3 || got[0] != root || got[1] != child || got[2] != grandchild {
		t.Fatalf("the ancestors: %v", got)
	}
	if got, err := b.Storage.Ancestors(c, [16]byte{99}); err != nil || len(got) != 0 {
		t.Fatalf("a missing space: %v %v", got, err)
	}
}

// restart keeps the declarations and values when the backend opens again
// (storage.conformance.restart_checks).
func restart(t *testing.T, open func() Backend) {
	c := ctx(t)
	must(t, open().Storage.SetDeclarations(c, "notes", map[string][]byte{"notes.a": decl("notes.a", "A")}))
	must(t, open().Storage.PutValue(c, "notes", "notes.a", settings.ScopeGlobal, "", settings.Stored{Value: []byte(`1`)}, "user:ada"))
	got, err := open().Storage.Declarations(c, "notes")
	must(t, err)
	if len(got) != 1 {
		t.Fatalf("after opening again: %v", got)
	}
	v, err := open().Storage.Values(c, "notes", nil, []settings.At{{Scope: settings.ScopeGlobal}})
	must(t, err)
	if len(v) != 1 {
		t.Fatalf("the value after opening again: %v", v)
	}
}
