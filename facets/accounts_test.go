package facets_test

import (
	"context"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/transport/mem"
	"github.com/aiviarium/sparrow/go/value"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/facets"
	"github.com/aiviarium/magpie/interfaces/conform/sval"
	"github.com/aiviarium/magpie/pg/pgtest"
	pgsignin "github.com/aiviarium/magpie/pg/signin"
	"github.com/aiviarium/magpie/pg/store"
	"github.com/aiviarium/magpie/seal"
	"github.com/aiviarium/magpie/signin"
)

const accountsIssuer = "login.example.test"

// accountsEnv serves magpie.accounts and magpie.users from Postgres with
// an issuer; a caller's groups are those of their account's role.
type accountsEnv struct {
	*env
	iss  *signin.Issuer
	pool *pgxpool.Pool
}

func newAccountsEnv(t *testing.T) *accountsEnv {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	kb := make([]byte, 32)
	_, _ = rand.Read(kb)
	key, _ := seal.NewKey(kb)
	st, err := store.Open(ctx, store.Options{URL: pgtest.URL(t), Key: key})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	iss, err := signin.New(ctx, signin.Options{Storage: pgsignin.Storage{Pool: st.Pool()}, Key: key, Audit: st.Audit(), Issuer: "https://" + accountsIssuer,
		IssuerID: accountsIssuer, Passwords: true})
	if err != nil {
		t.Fatal(err)
	}
	ae := &accountsEnv{iss: iss, pool: st.Pool()}
	caller := func(ctx context.Context, call *session.ServerCall) api.Actor {
		pr, _ := call.Principal()
		a := api.Actor{Principal: pr}
		if id, ok := iss.AccountOf(pr); ok {
			if acc, err := iss.Account(ctx, id); err == nil {
				for _, g := range acc.Role.Groups() {
					a.Groups = append(a.Groups, "group:"+g+"@"+accountsIssuer)
				}
			}
		}
		return a
	}
	fs, err := facets.Build(facets.Deps{Platform: st, Caller: caller, Accounts: iss, IssuerID: accountsIssuer,
		AdminGroups: []string{"group:admin@" + accountsIssuer}})
	if err != nil {
		t.Fatal(err)
	}
	srv := node.New(node.Options{ID: "magpie"})
	for _, f := range fs {
		if _, err := srv.Add(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	c, s := mem.Pipe(mem.Options{})
	go func() { _ = srv.Serve(ctx, s, nil) }()
	client := node.New(node.Options{})
	if err := client.Connect(ctx, c, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	ae.env = &env{t: t, ctx: ctx, client: client, types: map[string]*sval.Types{}}
	for _, f := range fs {
		ae.types[f.Def.Name] = sval.New(&f.Def)
	}
	return ae
}

// active makes an account that has used its invite with a password; the
// pages that do that are signin's to test.
func (e *accountsEnv) active(role signin.Role, login string) (signin.Account, string) {
	e.t.Helper()
	in, err := e.iss.Invite(e.ctx, signin.Invitation{Name: login, Role: role, By: "local"})
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.pool.Exec(e.ctx, `UPDATE magpie.accounts SET active = true, login = $2 WHERE id = $1`, in.Account.ID, login); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.pool.Exec(e.ctx, `INSERT INTO magpie.passwords (account, hash) VALUES ($1, $2)`, in.Account.ID, signin.HashPassword("a long test password")); err != nil {
		e.t.Fatal(err)
	}
	return in.Account, e.iss.Principal(in.Account.ID)
}

// Administrators list, invite and change accounts; the last active
// administrator stays, members are refused, and people manage their own
// credentials.
func TestAccounts(t *testing.T) {
	e := newAccountsEnv(t)
	at := e.ty("magpie.accounts")
	adm, admP := e.active(signin.Admin, "ada")
	mem_, memP := e.active(signin.Member, "mo")
	id := func(a signin.Account) value.UUID { return value.UUID(a.ID) }

	_, err := e.call(memP, "magpie.accounts", "Accounts.list", at.MustStruct("AccountQuery", map[string]any{"includeInactive": false}))
	wantCode(t, "a member listing", err, status.PermissionDenied)

	inv := e.fields("magpie.accounts", "Invited", e.must(admP, "magpie.accounts", "Accounts.invite",
		at.MustStruct("AccountInvite", map[string]any{"name": "Pat", "role": at.Enum("Role.member"), "hours": uint64(48)})))
	if !strings.HasPrefix(inv["link"].(string), "https://"+accountsIssuer+"/invite#") {
		t.Fatalf("the invite: %v", inv)
	}
	invited := e.fields("magpie.accounts", "Account", inv["account"])
	_, err = e.call(admP, "magpie.accounts", "Accounts.invite", at.MustStruct("AccountInvite", map[string]any{"role": at.Enum("Role.member"), "hours": uint64(10000)}))
	wantCode(t, "an invite of a year", err, status.InvalidArgument)

	page := e.fields("magpie.accounts", "AccountPage", e.must(admP, "magpie.accounts", "Accounts.list", at.MustStruct("AccountQuery", map[string]any{"includeInactive": false})))
	if n := len(page["accounts"].([]any)); n != 2 {
		t.Fatalf("active accounts: %d", n)
	}
	page = e.fields("magpie.accounts", "AccountPage", e.must(admP, "magpie.accounts", "Accounts.list",
		at.MustStruct("AccountQuery", map[string]any{"includeInactive": true, "limit": uint64(2)})))
	if n := len(page["accounts"].([]any)); n != 2 || page["next"] == nil {
		t.Fatalf("the first page: %v", page)
	}
	page = e.fields("magpie.accounts", "AccountPage", e.must(admP, "magpie.accounts", "Accounts.list",
		at.MustStruct("AccountQuery", map[string]any{"includeInactive": true, "after": page["next"]})))
	if as := page["accounts"].([]any); len(as) != 1 || e.fields("magpie.accounts", "Account", as[0])["name"] != "Pat" {
		t.Fatalf("the second page: %v", page)
	}

	// The last active administrator stays one.
	_, err = e.call(admP, "magpie.accounts", "Accounts.setRole", at.MustStruct("SetRole", map[string]any{"id": id(adm), "role": at.Enum("Role.member")}))
	wantCode(t, "demoting the last administrator", err, status.FailedPrecondition)
	_, err = e.call(admP, "magpie.accounts", "Accounts.setActive", at.MustStruct("SetActive", map[string]any{"id": id(adm), "active": false}))
	wantCode(t, "deactivating the last administrator", err, status.FailedPrecondition)
	_, err = e.call(admP, "magpie.accounts", "Accounts.remove", id(adm))
	wantCode(t, "removing the last administrator", err, status.FailedPrecondition)
	e.must(admP, "magpie.accounts", "Accounts.setRole", at.MustStruct("SetRole", map[string]any{"id": id(mem_), "role": at.Enum("Role.admin")}))
	off := e.fields("magpie.accounts", "Account", e.must(memP, "magpie.accounts", "Accounts.setActive",
		at.MustStruct("SetActive", map[string]any{"id": id(adm), "active": false})))
	if off["active"] != false {
		t.Fatalf("deactivated: %v", off)
	}
	_, err = e.call(memP, "magpie.accounts", "Accounts.setRole", at.MustStruct("SetRole", map[string]any{"id": id(mem_), "role": at.Enum("Role.member")}))
	wantCode(t, "demoting the last active administrator", err, status.FailedPrecondition)

	// An invite not used yet has no way to sign in.
	_, err = e.call(memP, "magpie.accounts", "Accounts.setActive", at.MustStruct("SetActive", map[string]any{"id": invited["id"], "active": true}))
	wantCode(t, "activating an unused invite", err, status.FailedPrecondition)
	_, err = e.call(memP, "magpie.accounts", "Accounts.get", value.UUID{0x01, 0x90})
	wantCode(t, "an unknown account", err, status.NotFound)
	e.must(memP, "magpie.accounts", "Accounts.unlock", id(adm))
	if r := e.fields("magpie.accounts", "Invited", e.must(memP, "magpie.accounts", "Accounts.resetSignIn", id(adm))); !strings.Contains(r["link"].(string), "/invite#") {
		t.Fatalf("the reset: %v", r)
	}

	// Removing keeps the user record, disabled.
	e.must(memP, "magpie.accounts", "Accounts.remove", invited["id"])
	u := e.fields("magpie.users", "User", e.must(memP, "magpie.users", "Users.get", invited["id"]))
	if u["disabled"] != true {
		t.Fatalf("the removed account's record: %v", u)
	}
	_, err = e.call(memP, "magpie.accounts", "Accounts.get", invited["id"])
	wantCode(t, "a removed account", err, status.NotFound)

	// One's own credentials: the last stays.
	cs := e.must(memP, "magpie.accounts", "Me.credentials", nil).([]any)
	if len(cs) != 1 || e.fields("magpie.accounts", "Credential", cs[0])["id"] != "password" {
		t.Fatalf("credentials: %v", cs)
	}
	_, err = e.call(memP, "magpie.accounts", "Me.removeCredential", "password")
	wantCode(t, "removing the last credential", err, status.FailedPrecondition)
	_, err = e.call(memP, "magpie.accounts", "Me.removeCredential", "AAAA")
	wantCode(t, "an unknown credential", err, status.NotFound)
	l := e.fields("magpie.accounts", "CredentialLink", e.must(memP, "magpie.accounts", "Me.addCredentialLink", nil))
	if !strings.Contains(l["link"].(string), "/invite#") {
		t.Fatalf("the credential link: %v", l)
	}
	_, err = e.call("user:someone@elsewhere.example", "magpie.accounts", "Me.credentials", nil)
	wantCode(t, "a person of another issuer", err, status.NotFound)
}
