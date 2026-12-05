package facets_test

import (
	"testing"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/interfaces/conform/sval"
)

const users = "magpie.users"

func TestUsersPrivacyForMembers(t *testing.T) {
	e := newEnv(t)
	e.seen()
	for p, prof := range map[string]api.Profile{
		ada:        {Name: "Ada Lovelace", Login: "ada@secret.example", Email: "ada@secret.example"},
		mo:         {Name: "Mo Example", Login: "mo@secret.example", Email: "mo@secret.example"},
		"user:zed": {Name: "Zed Hidden", Login: "zed@secret.example", Email: "zed@secret.example"},
	} {
		if _, err := e.p.Users().Record(e.ctx, p, prof); err != nil {
			t.Fatal(err)
		}
	}
	ut := e.ty(users)
	// Give ada a handle and disable zed after recording them.
	e.must(ada, users, "Users.updateMe", ut.MustStruct("ProfileUpdate", map[string]any{"handle": "ada"}))
	zedMe := e.fields(users, "Me", e.must("user:zed", users, "Users.me", nil))
	zedID := e.fields(users, "User", zedMe["user"])["id"]
	e.must(ada, users, "Users.setDisabled", ut.MustStruct("SetDisabled", map[string]any{"id": zedID, "disabled": true}))

	// A member sees their own private fields on Users.me.
	moMe := e.fields(users, "Me", e.must(mo, users, "Users.me", nil))
	moUser := e.fields(users, "User", moMe["user"])
	if moUser["email"] != "mo@secret.example" || moUser["login"] != "mo@secret.example" {
		t.Fatalf("Users.me lost caller's own email/login: %v", moUser)
	}

	// Search by public name finds ada, without private fields.
	found := e.must(mo, users, "Users.search", ut.MustStruct("UserSearch", map[string]any{"text": "Ada"})).([]any)
	if len(found) != 1 {
		t.Fatalf("member search by name: %v", found)
	}
	adaView := e.fields(users, "User", found[0])
	if adaView["name"] != "Ada Lovelace" || adaView["handle"] != "ada" || adaView["principal"] != ada {
		t.Fatalf("member search public fields: %v", adaView)
	}
	if adaView["email"] != nil || adaView["login"] != nil || adaView["lastSeenAt"] != nil || len(sval.List(adaView, "groups")) != 0 {
		t.Fatalf("member search leaked private fields: %v", adaView)
	}

	// Search by someone else's email/login returns nothing for a member.
	byEmail := e.must(mo, users, "Users.search", ut.MustStruct("UserSearch", map[string]any{"text": "ada@secret.example"})).([]any)
	if len(byEmail) != 0 {
		t.Fatalf("member matched another user by email: %v", byEmail)
	}

	// List as a member omits private fields of others and omits disabled users.
	page := e.fields(users, "UserPage", e.must(mo, users, "Users.list", ut.MustStruct("UserQuery", map[string]any{"includeDisabled": true})))
	listed := sval.List(page, "users")
	if len(listed) != 2 {
		t.Fatalf("member list should omit disabled users, got %d", len(listed))
	}
	for _, item := range listed {
		u := e.fields(users, "User", item)
		if u["principal"] == ada && (u["email"] != nil || u["login"] != nil || u["lastSeenAt"] != nil || len(sval.List(u, "groups")) != 0) {
			t.Fatalf("member list leaked ada's private fields: %v", u)
		}
	}

	// Get and Groups.members omit private fields for a member.
	adaGot := e.fields(users, "User", e.must(mo, users, "Users.get", adaView["id"]))
	if adaGot["email"] != nil || adaGot["login"] != nil || adaGot["lastSeenAt"] != nil || len(sval.List(adaGot, "groups")) != 0 {
		t.Fatalf("member get leaked private fields: %v", adaGot)
	}
	gs := e.must(mo, users, "Groups.groups", nil).([]any)
	adminsID := e.fields(users, "Group", gs[0])["id"]
	members := e.must(mo, users, "Groups.members", adminsID).([]any)
	if len(members) != 1 {
		t.Fatalf("admins members: %v", members)
	}
	if m := e.fields(users, "User", members[0]); m["email"] != nil || m["login"] != nil || m["lastSeenAt"] != nil || len(sval.List(m, "groups")) != 0 {
		t.Fatalf("member Groups.members leaked private fields: %v", m)
	}

	// An admin still searches by email and sees full fields and disabled users.
	adminSearch := e.must(ada, users, "Users.search", ut.MustStruct("UserSearch", map[string]any{"text": "mo@secret.example"})).([]any)
	if len(adminSearch) != 1 || e.fields(users, "User", adminSearch[0])["email"] != "mo@secret.example" {
		t.Fatalf("admin search by email: %v", adminSearch)
	}
	adminPage := e.fields(users, "UserPage", e.must(ada, users, "Users.list", ut.MustStruct("UserQuery", map[string]any{"includeDisabled": true})))
	if len(sval.List(adminPage, "users")) != 3 {
		t.Fatalf("admin list with includeDisabled: %v", adminPage)
	}
}
