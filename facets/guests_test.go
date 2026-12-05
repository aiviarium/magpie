package facets_test

import (
	"encoding/hex"
	"testing"

	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/facets"
)

// A guest from another hub, let into one space: they find its people and
// no one else, reach only what guests may call, and show up in the
// searches of those who can see that space, with their hub.
func TestGuests(t *testing.T) {
	e, _ := newDataEnv(t)
	const guest = "peer:otherhub/user:g1"
	ut, sp, xt := e.ty("rookery.users"), e.ty("rookery.spaces"), e.ty("rookery.access")
	s := e.fields("rookery.spaces", "SpaceInfo", e.must(ada, "rookery.spaces", "Spaces.create",
		sp.MustStruct("CreateSpace", map[string]any{"name": "Launch", "kind": "board"})))
	resource := "space://" + hexOf(t, s["id"])
	e.must(ada, "rookery.access", "Access.grant", xt.MustStruct("GrantRequest", map[string]any{"resource": resource, "principal": guest, "level": xt.Enum("Level.view")}))

	search := func(as, text string) []map[string]any {
		t.Helper()
		var out []map[string]any
		for _, u := range e.must(as, "rookery.users", "Users.search", ut.MustStruct("UserSearch", map[string]any{"text": text})).([]any) {
			out = append(out, e.fields("rookery.users", "User", u))
		}
		return out
	}
	principals := func(us []map[string]any) (out []string) {
		for _, u := range us {
			out = append(out, u["principal"].(string))
		}
		return out
	}
	if got := principals(search(guest, "ada")); len(got) != 1 || got[0] != ada {
		t.Fatalf("the guest finds %v, want ada, who owns their space", got)
	}
	if got := principals(search(guest, "mo")); len(got) != 0 {
		t.Fatalf("the guest finds %v, want no one: mo is not in their space", got)
	}
	if got := principals(search(mo, "mo")); len(got) != 1 {
		t.Fatalf("mo finds %v, want them: a member of the server finds everyone", got)
	}
	if got := principals(search(mo, "g1")); len(got) != 0 {
		t.Fatalf("mo, who cannot see the space, finds %v", got)
	}
	found := search(ada, "g1")
	if len(found) != 1 || found[0]["principal"] != guest || found[0]["hub"] != "otherhub" || found[0]["name"] != "g1" {
		t.Fatalf("ada finds %v, want the guest with their hub", found)
	}
	if id := hexOf(t, found[0]["id"]); id != hexOf(t, facets.GuestID(guest)) {
		t.Fatalf("the guest's id %s", id)
	}
	if l := sval.List(map[string]any{"l": e.must(guest, "rookery.spaces", "Spaces.list", nil)}, "l"); len(l) != 1 {
		t.Fatalf("the guest's spaces: %v", l)
	}
	_, err := e.call(guest, "rookery.users", "Users.list", ut.MustStruct("UserQuery", map[string]any{"includeDisabled": false}))
	wantCode(t, "a guest lists the server's people", err, status.PermissionDenied)
	_, err = e.call(guest, "rookery.spaces", "Spaces.create", sp.MustStruct("CreateSpace", map[string]any{"name": "Mine", "kind": "board"}))
	wantCode(t, "a guest makes a space", err, status.PermissionDenied)
	_, err = e.call("peer:otherhub/node:x", "rookery.users", "Users.search", ut.MustStruct("UserSearch", map[string]any{"text": ""}))
	wantCode(t, "a peer's node", err, status.Unauthenticated)
}

func hexOf(t *testing.T, v any) string {
	t.Helper()
	switch x := v.(type) {
	case value.UUID:
		return hex.EncodeToString(x[:])
	case [16]byte:
		return hex.EncodeToString(x[:])
	}
	t.Fatalf("not a UUID: %T", v)
	return ""
}
