package facets_test

import (
	"testing"

	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/api/apitest"
)

const users = "rookery.users"

func TestNamesComeFromTheProvider(t *testing.T) {
	idp := apitest.NewFakeIdentity(api.Account{Subject: "ada", Name: "Ada Lovelace", Login: "ada@example.com", Email: "ada@example.com", State: api.AccountActive})
	e := newEnvWith(t, idp)
	me := e.fields(users, "Me", e.must(ada, users, "Users.me", nil))
	u := e.fields(users, "User", me["user"])
	if u["name"] != "Ada Lovelace" || u["login"] != "ada@example.com" || u["email"] != "ada@example.com" {
		t.Fatalf("the record holds %v", u)
	}
	// One the provider does not know keeps their subject, and the call
	// goes through.
	me = e.fields(users, "Me", e.must(mo, users, "Users.me", nil))
	if u := e.fields(users, "User", me["user"]); u["name"] != "mo" {
		t.Fatalf("an unknown person: %v", u)
	}
}

func TestDirectory(t *testing.T) {
	idp := apitest.NewFakeIdentity(
		api.Account{Subject: "ada", Name: "Ada", Login: "ada@example.com", State: api.AccountActive},
		api.Account{Subject: "mo", Name: "Mo", Login: "mo@example.com", State: api.AccountActive},
		api.Account{Subject: "ci", Name: "CI", Login: "ci", State: api.AccountActive, Machine: true})
	e := newEnvWith(t, idp)
	e.seen()
	ut := e.ty(users)
	d := e.fields(users, "Directory", e.must(ada, users, "Directory.directory", nil))
	if d["available"] != true || d["provider"] != "Fake" {
		t.Fatalf("directory: %v", d)
	}
	_, err := e.call(mo, users, "Directory.accounts", ut.MustStruct("AccountQuery", nil))
	wantCode(t, "a person listing accounts", err, status.PermissionDenied)

	// Accounts, paged, with Rookery's record of those who signed in.
	var accounts []map[string]any
	for after := any(nil); ; {
		page := e.fields(users, "AccountPage", e.must(ada, users, "Directory.accounts", ut.MustStruct("AccountQuery", map[string]any{"limit": uint64(2), "after": after})))
		for _, a := range sval.List(page, "accounts") {
			accounts = append(accounts, e.fields(users, "Account", a))
		}
		if after = page["next"]; after == nil {
			break
		}
	}
	if len(accounts) != 3 || accounts[0]["subject"] != "ada" || accounts[0]["user"] == nil || accounts[1]["machine"] != true || accounts[1]["user"] != nil {
		t.Fatalf("accounts: %v", accounts)
	}

	// An invite with a group: the link comes back, and Rookery's record
	// is there before they sign in.
	g := e.fields(users, "Group", e.must(ada, users, "Groups.createGroup", ut.MustStruct("CreateGroup", map[string]any{"name": "ops"})))
	inv := e.fields(users, "Invited", e.must(ada, users, "Directory.invite", ut.MustStruct("Invite", map[string]any{
		"email": "eve@example.com", "name": "Eve", "groups": []any{g["id"]}, "mail": false})))
	acc := e.fields(users, "Account", inv["account"])
	if inv["link"] == nil || ut.EnumName(acc["state"]) != "initial" || acc["user"] == nil {
		t.Fatalf("invited: %v %v", inv, acc)
	}
	if rec := e.fields(users, "User", acc["user"]); rec["name"] != "Eve" || len(sval.List(rec, "groups")) != 1 {
		t.Fatalf("Eve's record: %v", rec)
	}
	_, err = e.call(ada, users, "Directory.invite", ut.MustStruct("Invite", map[string]any{"email": "eve@example.com", "name": "Eve", "groups": []any{}, "mail": true}))
	wantCode(t, "inviting twice", err, status.AlreadyExists)
	_, err = e.call(ada, users, "Directory.invite", ut.MustStruct("Invite", map[string]any{"email": "x@example.com", "name": "X", "groups": []any{value.UUID{9}}, "mail": true}))
	wantCode(t, "a group that is not there", err, status.NotFound)
	e.must(ada, users, "Directory.invite", ut.MustStruct("Invite", map[string]any{"email": "z@example.com", "name": "Zed", "groups": []any{}, "mail": true}))
	if idp.Mailed != 1 {
		t.Fatalf("mailed %d", idp.Mailed)
	}

	// Deactivating stops them in Rookery too; reactivating lets them in.
	setActive := func(sub string, active bool) error {
		_, err := e.call(ada, users, "Directory.setActive", ut.MustStruct("SetActive", map[string]any{"subject": sub, "active": active}))
		return err
	}
	if err := setActive("mo", false); err != nil {
		t.Fatal(err)
	}
	_, err = e.call(mo, users, "Users.me", nil)
	wantCode(t, "a deactivated person", err, status.PermissionDenied)
	if err := setActive("mo", true); err != nil {
		t.Fatal(err)
	}
	e.must(mo, users, "Users.me", nil)
	wantCode(t, "deactivating oneself", setActive("ada", false), status.FailedPrecondition)
	_, err = e.call(ada, users, "Directory.remove", "ada")
	wantCode(t, "removing oneself", err, status.FailedPrecondition)

	// A password reset hands the link back, or mails it.
	r := e.fields(users, "ResetStarted", e.must(ada, users, "Directory.resetPassword", ut.MustStruct("PasswordReset", map[string]any{"subject": "mo", "mail": false})))
	if r["link"] == nil {
		t.Fatalf("reset: %v", r)
	}
	_, err = e.call(ada, users, "Directory.resetPassword", ut.MustStruct("PasswordReset", map[string]any{"subject": "ci", "mail": false}))
	wantCode(t, "a service account's password", err, status.FailedPrecondition)

	// Removed at the provider; Rookery's record stays, disabled.
	e.must(ada, users, "Directory.remove", "mo")
	if _, err := idp.Account(e.ctx, "mo"); err == nil {
		t.Fatal("mo is still at the provider")
	}
	_, err = e.call(mo, users, "Users.me", nil)
	wantCode(t, "a removed person", err, status.PermissionDenied)
	_, err = e.call(ada, users, "Directory.remove", "nobody")
	wantCode(t, "removing someone who is not there", err, status.NotFound)
}

func TestNoDirectory(t *testing.T) {
	e := newEnv(t)
	e.seen()
	ut := e.ty(users)
	d := e.fields(users, "Directory", e.must(ada, users, "Directory.directory", nil))
	if d["available"] != false || d["reason"] == nil {
		t.Fatalf("directory: %v", d)
	}
	_, err := e.call(ada, users, "Directory.accounts", ut.MustStruct("AccountQuery", nil))
	wantCode(t, "accounts without a provider", err, status.Unavailable)
}

func TestUsersPrivacyForMembers(t *testing.T) {
	idp := apitest.NewFakeIdentity(
		api.Account{Subject: "ada", Name: "Ada Lovelace", Login: "ada@secret.example", Email: "ada@secret.example", State: api.AccountActive},
		api.Account{Subject: "mo", Name: "Mo Example", Login: "mo@secret.example", Email: "mo@secret.example", State: api.AccountActive},
		api.Account{Subject: "zed", Name: "Zed Hidden", Login: "zed@secret.example", Email: "zed@secret.example", State: api.AccountActive})
	e := newEnvWith(t, idp)
	e.seen()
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
