package facets_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pgblobs "github.com/aiviarium/magpie/pg/blobs"
	pgentities "github.com/aiviarium/magpie/pg/entities"
	pgsettings "github.com/aiviarium/magpie/pg/settings"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/transport/mem"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/api/apitest"
	"github.com/aiviarium/magpie/blobs"
	"github.com/aiviarium/magpie/data"
	"github.com/aiviarium/magpie/entities"
	"github.com/aiviarium/magpie/facets"
	"github.com/aiviarium/magpie/interfaces"
	"github.com/aiviarium/magpie/interfaces/conform"
	"github.com/aiviarium/magpie/interfaces/conform/sval"
	"github.com/aiviarium/magpie/messages"
	pgdata "github.com/aiviarium/magpie/pg/data"
	"github.com/aiviarium/magpie/pg/pgtest"
	"github.com/aiviarium/magpie/pg/store"
	"github.com/aiviarium/magpie/seal"
	"github.com/aiviarium/magpie/settings"
)

// nopData is a data.Storage that only installs: the interface test builds
// the facet without a database.
type nopData struct{ data.Storage }

func (nopData) Install(context.Context, string, data.Declarations) error { return nil }

func TestMessagesImplementsInterface(t *testing.T) {
	ms, err := messages.New(messages.Options{Data: nopData{}, Platform: apitest.NewFake().Open()})
	if err != nil {
		t.Fatal(err)
	}
	fs, err := facets.Build(facets.Deps{Platform: apitest.NewFake().Open(), Messages: ms,
		Caller: func(context.Context, *session.ServerCall) api.Actor { return api.System }})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fs {
		if f.Def.Name != "magpie.messages" {
			continue
		}
		conform.AssertImplements(t, f, interfaces.Messages)
		hs := map[string]session.Handler{}
		for _, s := range f.Def.Services {
			for _, m := range s.Methods {
				hs[s.Name+"."+m.Name] = nil
			}
		}
		if miss := conform.Missing(interfaces.Messages, hs); len(miss) > 0 {
			t.Fatalf("magpie.messages lacks %v", miss)
		}
		return
	}
	t.Fatal("no magpie.messages")
}

// kit and lu are people with no grants.
const (
	kit = "user:kit"
	lu  = "user:lu"
)

// messageEnv serves magpie.messages and magpie.blobs on a store. ada is
// the administrator; mo holds use on the project ROOK.
type messageEnv struct {
	*env
	st      *store.Store
	ms      *messages.Messages
	set     *settings.Settings
	ents    *entities.Entities
	bl      *blobs.Blobs
	mt      *sval.Types
	project [16]byte
}

func newMessageEnv(t *testing.T) *messageEnv {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	t.Cleanup(cancel)
	kb := make([]byte, 32)
	_, _ = rand.Read(kb)
	key, _ := seal.NewKey(kb)
	st, err := store.Open(ctx, store.Options{URL: pgtest.URL(t), Key: key})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	d, err := pgdata.New(pgdata.Options{Pool: st.Pool(), Platform: st, Signals: st})
	if err != nil {
		t.Fatal(err)
	}
	set, err := settings.New(settings.Options{Storage: pgsettings.Storage{Pool: st.Pool()}, Key: key, Builtin: []settings.Declaration{messages.Setting}})
	if err != nil {
		t.Fatal(err)
	}
	ents, err := entities.New(entities.Options{Storage: pgentities.Storage{Pool: st.Pool()}, Platform: st})
	if err != nil {
		t.Fatal(err)
	}
	bl, err := blobs.Open(blobs.Options{Storage: pgblobs.Storage{Pool: st.Pool()}, Dir: t.TempDir(), MaxSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	ms, err := messages.New(messages.Options{Data: d, Platform: st, Settings: set, Entities: ents, Signals: st, Poll: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	fs, err := facets.Build(facets.Deps{Platform: st, Data: d, Entities: ents, Settings: set, Blobs: bl, Messages: ms, Caller: testCaller})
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
	e := &env{t: t, ctx: ctx, client: client, types: map[string]*sval.Types{}}
	for _, f := range fs {
		e.types[f.Def.Name] = sval.New(&f.Def)
	}
	e.seen()
	for _, p := range []string{kit, lu} {
		e.must(p, "magpie.users", "Users.me", nil)
	}
	me := &messageEnv{env: e, st: st, ms: ms, set: set, ents: ents, bl: bl, mt: e.ty("magpie.messages")}
	project, err := d.CreateSpace(ctx, api.Actor{Principal: ada}, data.NewSpace{Name: "Rook", Kind: "project", Key: "ROOK"})
	if err != nil {
		t.Fatal(err)
	}
	me.project = project.ID
	if _, err := st.Access().Grant(ctx, api.ResourceGrant{Resource: messages.SpaceURI(project.ID), Principal: mo, Level: api.LevelUse,
		CreatedBy: ada}); err != nil {
		t.Fatal(err)
	}
	return me
}

func (e *messageEnv) conv(v any) map[string]any {
	e.t.Helper()
	return e.fields("magpie.messages", "Conversation", v)
}

func (e *messageEnv) msg(v any) map[string]any {
	e.t.Helper()
	return e.fields("magpie.messages", "Message", v)
}

func (e *messageEnv) post(as string, conv any, body string, more map[string]any) (map[string]any, error) {
	e.t.Helper()
	m := map[string]any{"conversation": conv, "body": body, "attachments": []any{}}
	for k, v := range more {
		m[k] = v
	}
	out, err := e.call(as, "magpie.messages", "Messages.post", e.mt.MustStruct("PostMessage", m))
	if err != nil {
		return nil, err
	}
	return e.msg(out), nil
}

func (e *messageEnv) mustPost(as string, conv any, body string, more map[string]any) map[string]any {
	e.t.Helper()
	x, err := e.post(as, conv, body, more)
	if err != nil {
		e.t.Fatalf("post as %s: %v", as, err)
	}
	return x
}

func (e *messageEnv) get(as string, id any) (map[string]any, error) {
	e.t.Helper()
	out, err := e.call(as, "magpie.messages", "Conversations.conversation", id)
	if err != nil {
		return nil, err
	}
	return e.conv(out), nil
}

func (e *messageEnv) open(as string, name string, people ...string) map[string]any {
	e.t.Helper()
	members := make([]any, len(people))
	for n, p := range people {
		members[n] = p
	}
	m := map[string]any{"members": members}
	if name != "" {
		m["name"] = name
	}
	return e.conv(e.must(as, "magpie.messages", "Conversations.open", e.mt.MustStruct("OpenConversation", m)))
}

func (e *messageEnv) page(as string, conv any, more map[string]any) map[string]any {
	e.t.Helper()
	m := map[string]any{"conversation": conv}
	for k, v := range more {
		m[k] = v
	}
	return e.fields("magpie.messages", "MessagePage", e.must(as, "magpie.messages", "Messages.messages", e.mt.MustStruct("MessageQuery", m)))
}

func (e *messageEnv) bodies(as string, conv any, more map[string]any) []string {
	e.t.Helper()
	var out []string
	for _, x := range e.page(as, conv, more)["messages"].([]any) {
		out = append(out, e.msg(x)["body"].(string))
	}
	return out
}

func (e *messageEnv) userURI(principal string) string {
	e.t.Helper()
	u, err := e.st.Users().GetByPrincipal(e.ctx, principal)
	if err != nil {
		e.t.Fatal(err)
	}
	return "user://" + hex.EncodeToString(u.ID[:])
}

// told are the kinds of notification a person has, newest first.
func (e *messageEnv) told(person string) []string {
	e.t.Helper()
	page, err := e.st.Notify().List(e.ctx, person, api.NotifyQuery{Limit: 100})
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, n := range page.Notifications {
		out = append(out, n.Kind)
	}
	return out
}

func (e *messageEnv) names(as string, q map[string]any) []string {
	e.t.Helper()
	m := map[string]any{"kinds": []any{}, "spaces": []any{}, "archived": false}
	for k, v := range q {
		m[k] = v
	}
	var out []string
	for _, x := range e.must(as, "magpie.messages", "Conversations.conversations", e.mt.MustStruct("ConversationQuery", m)).([]any) {
		c := e.conv(x)
		out = append(out, c["name"].(string))
	}
	return out
}

func TestMessagesChannels(t *testing.T) {
	e := newMessageEnv(t)
	mt := e.mt
	mk := func(as, name string) (any, error) {
		return e.call(as, "magpie.messages", "Conversations.createChannel",
			mt.MustStruct("CreateChannel", map[string]any{"space": value.UUID(e.project), "name": name, "topic": "Everything"}))
	}
	out, err := mk(mo, "#general")
	if err != nil {
		t.Fatal(err)
	}
	general := e.conv(out)
	if general["name"] != "general" || general["kind"] != mt.Enum("ConversationKind.channel") || general["level"] != e.ty("magpie.messages").Enum("Level.use") {
		t.Fatalf("the channel: %v", general)
	}
	_, err = mk(ada, "General")
	wantCode(t, "a second channel of the name", err, status.AlreadyExists)
	_, err = mk(kit, "kits")
	wantCode(t, "a channel in a space one doesn't see", err, status.NotFound)
	if got := e.names(mo, nil); !slices.Equal(got, []string{"general"}) {
		t.Fatalf("mo's conversations: %v", got)
	}
	if got := e.names(kit, nil); len(got) != 0 {
		t.Fatalf("kit's conversations: %v", got)
	}
	id := general["id"]

	// Posting: kit is mentioned but can't read the channel, so kit isn't
	// told; ada is.
	first := e.mustPost(mo, id, "Hello [Ada]("+e.userURI(ada)+") and [Kit]("+e.userURI(kit)+"), see issue://ROOK-1 or https://example.com.", nil)
	if m := first["mentions"].([]any); len(m) != 3 || m[2] != "issue://ROOK-1" || first["seq"] != uint64(1) {
		t.Fatalf("the first message: %v", first)
	}
	if got := e.told(ada); !slices.Equal(got, []string{messages.TellMention}) {
		t.Fatalf("ada was told %v", got)
	}
	// What the notification says is plain text: the message's links read as their words.
	if page, err := e.st.Notify().List(e.ctx, ada, api.NotifyQuery{Limit: 1}); err != nil || len(page.Notifications) != 1 ||
		page.Notifications[0].Body != "Hello @Ada and @Kit, see issue://ROOK-1 or https://example.com." {
		t.Fatalf("what ada's notification says: %v, %v", page.Notifications, err)
	}
	if got := e.told(kit); len(got) != 0 {
		t.Fatalf("kit was told %v", got)
	}
	_, err = e.post(kit, id, "Let me in", nil)
	wantCode(t, "kit posting", err, status.NotFound)
	_, err = e.post(mo, id, "   ", nil)
	wantCode(t, "an empty message", err, status.InvalidArgument)

	// Unread counts are of others' messages.
	second := e.mustPost(ada, id, "Welcome, [Mo]("+e.userURI(mo)+")", nil)
	c, _ := e.get(mo, id)
	if c["unread"] != uint64(1) || c["mentions"] != uint64(1) || c["lastSeq"] != uint64(2) {
		t.Fatalf("mo's channel before reading: %v", c)
	}
	e.must(mo, "magpie.messages", "Conversations.markRead", mt.MustStruct("MarkRead", map[string]any{"conversation": id, "seq": uint64(99)}))
	c, _ = e.get(mo, id)
	if c["unread"] != uint64(0) || c["mentions"] != uint64(0) || c["readSeq"] != uint64(2) {
		t.Fatalf("mo's channel after reading: %v", c)
	}
	// Read state only moves forward.
	e.must(mo, "magpie.messages", "Conversations.markRead", mt.MustStruct("MarkRead", map[string]any{"conversation": id, "seq": uint64(1)}))
	if c, _ = e.get(mo, id); c["readSeq"] != uint64(2) {
		t.Fatalf("read state went back: %v", c)
	}

	// Threads: an answer to an answer joins the thread.
	r1 := e.mustPost(mo, id, "An answer", map[string]any{"thread": second["id"]})
	r2 := e.mustPost(ada, id, "Another", map[string]any{"thread": r1["id"]})
	if r2["thread"] != second["id"] {
		t.Fatalf("an answer to an answer: %v", r2)
	}
	if got := e.bodies(mo, id, nil); len(got) != 2 {
		t.Fatalf("the messages outside threads: %v", got)
	}
	if got := e.bodies(mo, id, map[string]any{"thread": second["id"]}); !slices.Equal(got, []string{"An answer", "Another"}) {
		t.Fatalf("the thread: %v", got)
	}
	x := e.msg(e.must(mo, "magpie.messages", "Messages.message", second["id"]))
	if x["replies"] != uint64(2) || x["lastReplyAt"] == nil {
		t.Fatalf("the thread's first message: %v", x)
	}
	if got := e.told(mo); !slices.Contains(got, messages.TellReply) {
		t.Fatalf("mo, in the thread, was told %v", got)
	}
	// Threads stay out of unread counts.
	if c, _ = e.get(mo, id); c["unread"] != uint64(0) {
		t.Fatalf("a thread counted as unread: %v", c)
	}

	// Paging.
	for n := range 5 {
		e.mustPost(ada, id, "Filler "+string(rune('a'+n)), nil)
	}
	p := e.page(mo, id, map[string]any{"limit": uint64(3)})
	if len(p["messages"].([]any)) != 3 || p["more"] != true {
		t.Fatalf("the last page: %v", p)
	}
	last := e.msg(p["messages"].([]any)[0])
	if got := e.bodies(mo, id, map[string]any{"before": last["seq"]}); len(got) != 4 || got[0] != first["body"] {
		t.Fatalf("the page before: %v", got)
	}
	if got := e.bodies(mo, id, map[string]any{"after": second["seq"], "limit": uint64(2)}); !slices.Equal(got, []string{"Filler a", "Filler b"}) {
		t.Fatalf("the page after: %v", got)
	}

	// Edits: only the author.
	ed := func(as string, id any, body string) (any, error) {
		return e.call(as, "magpie.messages", "Messages.editMessage", mt.MustStruct("EditMessage", map[string]any{"id": id, "body": body}))
	}
	_, err = ed(ada, first["id"], "Changed by ada")
	wantCode(t, "ada editing mo's message", err, status.PermissionDenied)
	out, err = ed(mo, first["id"], "Hello all")
	if err != nil {
		t.Fatal(err)
	}
	if x := e.msg(out); x["body"] != "Hello all" || x["editedAt"] == nil || len(x["mentions"].([]any)) != 0 {
		t.Fatalf("the edited message: %v", x)
	}

	// Reactions.
	react := func(as, method string, id any, emoji string) map[string]any {
		return e.msg(e.must(as, "magpie.messages", "Messages."+method, mt.MustStruct("React", map[string]any{"message": id, "emoji": emoji})))
	}
	react(mo, "react", second["id"], ":ship:")
	react(mo, "react", second["id"], ":ship:")
	x = react(ada, "react", second["id"], ":ship:")
	rs := x["reactions"].([]any)
	if len(rs) != 1 {
		t.Fatalf("reactions: %v", rs)
	}
	r := e.fields("magpie.messages", "Reaction", rs[0])
	if r["count"] != uint64(2) || r["mine"] != true {
		t.Fatalf("ada's view of the reaction: %v", r)
	}
	x = react(mo, "unreact", second["id"], ":ship:")
	r = e.fields("magpie.messages", "Reaction", x["reactions"].([]any)[0])
	if r["count"] != uint64(1) || r["mine"] != false {
		t.Fatalf("mo's view after unreacting: %v", r)
	}

	// Search finds channel messages for who may read the channel.
	search := func(as string) int {
		res, err := e.ents.Search(e.ctx, entities.Viewer{Principal: as}, entities.Search{Text: "Welcome", Schemes: []string{"message"}})
		if err != nil {
			t.Fatal(err)
		}
		return len(res.Hits)
	}
	if search(mo) != 1 || search(kit) != 0 {
		t.Fatalf("search: mo %d, kit %d", search(mo), search(kit))
	}

	// Deletes: the author, or manage on the space.
	_, err = e.call(kit, "magpie.messages", "Messages.deleteMessage", second["id"])
	if err != nil {
		t.Fatalf("a delete one may not see is a no-op: %v", err)
	}
	_, err = e.call(mo, "magpie.messages", "Messages.deleteMessage", second["id"])
	wantCode(t, "mo deleting ada's message", err, status.PermissionDenied)
	e.must(ada, "magpie.messages", "Messages.deleteMessage", r1["id"])
	x = e.msg(e.must(mo, "magpie.messages", "Messages.message", r1["id"]))
	if x["deleted"] != true || x["body"] != "" {
		t.Fatalf("the deleted message: %v", x)
	}
	if x = e.msg(e.must(mo, "magpie.messages", "Messages.message", second["id"])); x["replies"] != uint64(1) {
		t.Fatalf("the thread after a delete: %v", x)
	}
	_, err = ed(mo, r1["id"], "Back")
	wantCode(t, "editing a deleted message", err, status.FailedPrecondition)

	// Channels: manage changes them.
	upd := func(as string, more map[string]any) (any, error) {
		m := map[string]any{"id": id}
		for k, v := range more {
			m[k] = v
		}
		return e.call(as, "magpie.messages", "Conversations.updateConversation", mt.MustStruct("UpdateConversation", m))
	}
	_, err = upd(mo, map[string]any{"topic": "Mine"})
	wantCode(t, "mo changing the channel", err, status.PermissionDenied)
	if _, err = upd(ada, map[string]any{"archived": true}); err != nil {
		t.Fatal(err)
	}
	_, err = e.post(mo, id, "Into the archive", nil)
	wantCode(t, "posting in an archived channel", err, status.FailedPrecondition)
	if got := e.names(mo, nil); len(got) != 0 {
		t.Fatalf("archived channels are listed: %v", got)
	}
	if got := e.names(mo, map[string]any{"archived": true}); len(got) != 1 {
		t.Fatalf("archived channels asked for: %v", got)
	}

	_, err = e.call(mo, "magpie.messages", "Conversations.deleteConversation", id)
	wantCode(t, "mo deleting the channel", err, status.PermissionDenied)
	e.must(ada, "magpie.messages", "Conversations.deleteConversation", id)
	e.must(ada, "magpie.messages", "Conversations.deleteConversation", id)
	if _, err := e.get(mo, id); code(err) != status.NotFound {
		t.Fatalf("the deleted channel: %v", err)
	}
	if search(mo) != 0 {
		t.Fatal("a deleted channel's messages are still found")
	}
}

func TestMessagesDirect(t *testing.T) {
	e := newMessageEnv(t)
	mt := e.mt
	dm := e.open(mo, "", kit)
	if dm["kind"] != mt.Enum("ConversationKind.direct") || len(dm["members"].([]any)) != 2 {
		t.Fatalf("the direct conversation: %v", dm)
	}
	if again := e.open(kit, "", mo); again["id"] != dm["id"] {
		t.Fatalf("a second direct conversation: %v", again)
	}
	self := e.open(mo, "")
	if self["id"] == dm["id"] || len(self["members"].([]any)) != 1 {
		t.Fatalf("one's own: %v", self)
	}
	// Not even an administrator reads it.
	if _, err := e.get(ada, dm["id"]); code(err) != status.NotFound {
		t.Fatalf("ada reading mo and kit's conversation: %v", err)
	}
	_, err := e.post(ada, dm["id"], "Hi", nil)
	wantCode(t, "ada posting there", err, status.NotFound)

	e.mustPost(kit, dm["id"], "Hi mo", nil)
	if got := e.told(mo); !slices.Equal(got, []string{messages.TellDirect}) {
		t.Fatalf("mo was told %v", got)
	}
	if c, _ := e.get(mo, dm["id"]); c["unread"] != uint64(1) {
		t.Fatalf("mo's unread: %v", c)
	}

	// Attachments: kit's file, which whoever reads the message reads.
	b, err := e.bl.Put(e.ctx, blobs.Put{Name: "plan.txt", ContentType: "text/plain", By: kit}, strings.NewReader("the plan"))
	if err != nil {
		t.Fatal(err)
	}
	readable := func(as string) bool {
		_, err := e.call(as, "magpie.blobs", "Blobs.get", value.UUID(b.ID))
		return err == nil
	}
	if readable(mo) {
		t.Fatal("mo reads kit's file before it is attached")
	}
	_, err = e.post(mo, dm["id"], "", map[string]any{"attachments": []any{value.UUID(b.ID)}})
	wantCode(t, "mo attaching kit's file", err, status.NotFound)
	x := e.mustPost(kit, dm["id"], "", map[string]any{"attachments": []any{value.UUID(b.ID)}})
	a := e.fields("magpie.messages", "Attachment", x["attachments"].([]any)[0])
	if a["name"] != "plan.txt" || a["size"] != uint64(8) {
		t.Fatalf("the attachment: %v", a)
	}
	if !readable(mo) || readable(lu) {
		t.Fatalf("after attaching: mo %v, lu %v", readable(mo), readable(lu))
	}
	// The direct conversation is mo's and kit's alone: ada, the
	// administrator, doesn't read its files either.
	if readable(ada) {
		t.Fatal("ada reads a file of a direct conversation she isn't in")
	}

	// Groups: the unnamed one of the same people is the same; a name makes
	// a new one.
	g := e.open(mo, "", kit, lu)
	if g["kind"] != mt.Enum("ConversationKind.group") {
		t.Fatalf("the group: %v", g)
	}
	if again := e.open(lu, "", mo, kit); again["id"] != g["id"] {
		t.Fatalf("the same people's group: %v", again)
	}
	if named := e.open(mo, "Plans", kit, lu); named["id"] == g["id"] || named["name"] != "Plans" {
		t.Fatalf("a named group: %v", named)
	}
	rm := func(as string, people ...any) (any, error) {
		return e.call(as, "magpie.messages", "Conversations.removeMembers",
			mt.MustStruct("Members", map[string]any{"conversation": g["id"], "members": people}))
	}
	_, err = rm(kit, lu)
	wantCode(t, "kit taking lu out", err, status.PermissionDenied)
	if _, err := rm(lu, lu); err != nil {
		t.Fatalf("lu leaving: %v", err)
	}
	if _, err := e.get(lu, g["id"]); code(err) != status.NotFound {
		t.Fatalf("lu after leaving: %v", err)
	}
	out := e.conv(e.must(kit, "magpie.messages", "Conversations.addMembers",
		mt.MustStruct("Members", map[string]any{"conversation": g["id"], "members": []any{lu, ada}})))
	if len(out["members"].([]any)) != 4 {
		t.Fatalf("the group after adding: %v", out)
	}
	_, err = e.call(mo, "magpie.messages", "Conversations.addMembers",
		mt.MustStruct("Members", map[string]any{"conversation": dm["id"], "members": []any{lu}}))
	wantCode(t, "adding to a direct conversation", err, status.FailedPrecondition)
	if got := e.names(kit, map[string]any{"kinds": []any{mt.Enum("ConversationKind.group")}}); len(got) != 2 {
		t.Fatalf("kit's groups: %v", got)
	}

	// Direct conversations take the installation's retention, and keep
	// everything by default.
	if n, err := e.ms.Prune(e.ctx, time.Now().Add(72*time.Hour)); err != nil || n != 0 {
		t.Fatalf("prune with no retention: %d, %v", n, err)
	}
	if err := e.set.Set(e.ctx, "magpie", messages.RetentionKey, settings.At{Scope: settings.ScopeGlobal}, int64(1), false, ada); err != nil {
		t.Fatal(err)
	}
	if n, err := e.ms.Prune(e.ctx, time.Now().Add(72*time.Hour)); err != nil || n != 2 {
		t.Fatalf("prune after a day: %d, %v", n, err)
	}
	if got := e.bodies(mo, dm["id"], nil); len(got) != 0 {
		t.Fatalf("after retention: %v", got)
	}
}

func TestMessagesWatch(t *testing.T) {
	e := newMessageEnv(t)
	mt := e.mt
	general := e.conv(e.must(ada, "magpie.messages", "Conversations.createChannel",
		mt.MustStruct("CreateChannel", map[string]any{"space": value.UUID(e.project), "name": "general"})))
	id := general["id"]
	e.mustPost(ada, id, "Before", nil)
	p := e.page(mo, id, nil)
	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()
	cc := e.env.open(mo, "magpie.messages", "Messages.watch",
		[]any{mt.MustStruct("WatchFrom", map[string]any{"conversation": id, "version": p["version"]})})
	next := func() (string, any) {
		t.Helper()
		v, err := cc.Recv(ctx)
		if err != nil {
			t.Fatalf("the watch: %v", err)
		}
		return mt.Variant("ConversationEvent", v)
	}
	x := e.mustPost(ada, id, "While watched", nil)
	if kind, v := next(); kind != "message" || e.msg(v)["body"] != "While watched" {
		t.Fatalf("after a post: %s %v", kind, v)
	}
	e.must(mo, "magpie.messages", "Conversations.markRead", mt.MustStruct("MarkRead", map[string]any{"conversation": id, "seq": x["seq"]}))
	if kind, v := next(); kind != "conversation" || e.conv(v)["readSeq"] != x["seq"] {
		t.Fatalf("after reading: %s %v", kind, v)
	}
	// Another's read state is theirs.
	e.must(ada, "magpie.messages", "Conversations.markRead", mt.MustStruct("MarkRead", map[string]any{"conversation": id, "seq": x["seq"]}))
	e.must(ada, "magpie.messages", "Messages.react", mt.MustStruct("React", map[string]any{"message": x["id"], "emoji": "👍"}))
	if kind, v := next(); kind != "message" || len(e.msg(v)["reactions"].([]any)) != 1 {
		t.Fatalf("after a reaction: %s %v", kind, v)
	}
	// Retention removes for good.
	if err := e.set.Set(e.ctx, "magpie", messages.RetentionKey, settings.At{Scope: settings.ScopeSpace, Space: e.project}, int64(1), false, ada); err != nil {
		t.Fatal(err)
	}
	if n, err := e.ms.Prune(e.ctx, time.Now().Add(48*time.Hour)); err != nil || n != 2 {
		t.Fatalf("prune: %d, %v", n, err)
	}
	for range 2 {
		if kind, _ := next(); kind != "removed" {
			t.Fatalf("after retention: %s", kind)
		}
	}
	// Losing access drops the conversation at the next change, and the watch ends, as it has no other.
	if err := e.st.Access().Revoke(e.ctx, messages.SpaceURI(e.project), mo); err != nil {
		t.Fatal(err)
	}
	e.mustPost(ada, id, "After the revoke", nil)
	if kind, v := next(); kind != "dropped" || v != id {
		t.Fatalf("the watch after the revoke: %s %v", kind, v)
	}
	if _, err := cc.Recv(ctx); err != io.EOF {
		t.Fatalf("the watch after its last conversation is dropped: %v", err)
	}
}

// One conversation that is gone or forbidden is dropped and reported, and the others keep streaming.
func TestMessagesWatchDrops(t *testing.T) {
	e := newMessageEnv(t)
	mt := e.mt
	mk := func(name string) any {
		return e.conv(e.must(ada, "magpie.messages", "Conversations.createChannel",
			mt.MustStruct("CreateChannel", map[string]any{"space": value.UUID(e.project), "name": name})))["id"]
	}
	keep, doomed := mk("keep"), mk("doomed")
	missing := value.UUID{0xde, 0xad}
	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()
	from := func(c any) any { return mt.MustStruct("WatchFrom", map[string]any{"conversation": c}) }
	cc := e.env.open(mo, "magpie.messages", "Messages.watch", []any{from(missing), from(keep), from(doomed)})
	next := func() (string, any) {
		t.Helper()
		v, err := cc.Recv(ctx)
		if err != nil {
			t.Fatalf("the watch: %v", err)
		}
		return mt.Variant("ConversationEvent", v)
	}
	// A conversation that is not there is dropped at once.
	if kind, v := next(); kind != "dropped" || v != missing {
		t.Fatalf("a missing conversation: %s %v", kind, v)
	}
	e.mustPost(ada, keep, "Still here", nil)
	if kind, v := next(); kind != "message" || e.msg(v)["body"] != "Still here" {
		t.Fatalf("after the drop: %s %v", kind, v)
	}
	// One deleted meanwhile is dropped too, and the other goes on.
	e.must(ada, "magpie.messages", "Conversations.deleteConversation", doomed)
	e.mustPost(ada, keep, "And here", nil)
	var kinds []string
	for len(kinds) < 2 {
		kind, v := next()
		if kind == "message" && e.msg(v)["body"] != "And here" {
			t.Fatalf("a message of the deleted conversation: %v", v)
		}
		kinds = append(kinds, kind)
	}
	slices.Sort(kinds)
	if !slices.Equal(kinds, []string{"dropped", "message"}) {
		t.Fatalf("after the delete: %v", kinds)
	}
	// The one left carries on.
	e.mustPost(ada, keep, "Last", nil)
	if kind, v := next(); kind != "message" || e.msg(v)["body"] != "Last" {
		t.Fatalf("at the end: %s %v", kind, v)
	}
}

// Catch-up reads in the order of changes across conversations, in more than one batch.
func TestMessagesWatchCatchUpOrder(t *testing.T) {
	e := newMessageEnv(t)
	mt := e.mt
	mk := func(name string) [16]byte {
		return [16]byte(e.conv(e.must(ada, "magpie.messages", "Conversations.createChannel",
			mt.MustStruct("CreateChannel", map[string]any{"space": value.UUID(e.project), "name": name})))["id"].(value.UUID))
	}
	a, b := mk("alpha"), mk("beta")
	var order [][16]byte
	for n := range 530 {
		// Runs of different lengths, so that a batch ends in the middle of one.
		c := a
		if (n/7)%2 == 1 {
			c = b
		}
		if _, err := e.ms.Post(e.ctx, messages.Post{Conversation: c, Body: fmt.Sprint(n), By: ada}); err != nil {
			t.Fatal(err)
		}
		order = append(order, c)
	}
	var got [][16]byte
	var bodies []string
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	check := func(context.Context, [16]byte) error { return nil }
	err := e.ms.Watch(ctx, []messages.Cursor{{Conversation: a}, {Conversation: b}}, mo, check, func(ev messages.Event) error {
		if ev.Message == nil {
			return nil
		}
		got = append(got, ev.Message.Conversation)
		bodies = append(bodies, ev.Message.Body)
		if len(got) == len(order) {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the watch: %v", err)
	}
	for n, body := range bodies {
		if body != fmt.Sprint(n) || got[n] != order[n] {
			t.Fatalf("change %d came as %q in %x", n, body, got[n])
		}
	}
	if len(bodies) != len(order) {
		t.Fatalf("%d of %d changes", len(bodies), len(order))
	}
}

func TestMessagesInbox(t *testing.T) {
	e := newMessageEnv(t)
	mt := e.mt

	mkChannel := func(name string) map[string]any {
		return e.conv(e.must(ada, "magpie.messages", "Conversations.createChannel",
			mt.MustStruct("CreateChannel", map[string]any{"space": value.UUID(e.project), "name": name})))
	}
	general := mkChannel("general")
	archived := mkChannel("archived")
	e.must(ada, "magpie.messages", "Conversations.updateConversation",
		mt.MustStruct("UpdateConversation", map[string]any{"id": archived["id"], "archived": true}))

	firstMsg := e.mustPost(ada, general["id"], "Welcome [Mo]("+e.userURI(mo)+")", nil)
	dm := e.open(mo, "", kit)
	secretDM := e.open(ada, "", lu)

	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()

	moInbox := e.env.open(mo, "magpie.messages", "Messages.inbox", nil)
	kitInbox := e.env.open(kit, "magpie.messages", "Messages.inbox", nil)

	recv := func(cc *session.ClientCall) (string, any) {
		t.Helper()
		v, err := cc.Recv(ctx)
		if err != nil {
			t.Fatalf("inbox recv: %v", err)
		}
		return mt.Variant("InboxEvent", v)
	}
	byID := func(list []any) map[any]map[string]any {
		out := make(map[any]map[string]any, len(list))
		for _, x := range list {
			c := e.conv(x)
			out[c["id"]] = c
		}
		return out
	}

	// Initial snapshots: mo sees general, archived (as archived), and dm;
	// kit sees only dm; neither sees secretDM.
	kind, v := recv(moInbox)
	if kind != "snapshot" {
		t.Fatalf("mo first event = %s, want snapshot", kind)
	}
	moSnap := byID(v.([]any))
	if len(moSnap) != 3 {
		t.Fatalf("mo snapshot count = %d, want 3: %v", len(moSnap), moSnap)
	}
	if moSnap[general["id"]]["unread"] != uint64(1) || moSnap[general["id"]]["mentions"] != uint64(1) {
		t.Fatalf("mo general in snapshot: %v", moSnap[general["id"]])
	}
	if moSnap[archived["id"]]["archived"] != true {
		t.Fatalf("archived channel in snapshot: %v", moSnap[archived["id"]])
	}
	if _, ok := moSnap[secretDM["id"]]; ok {
		t.Fatal("mo snapshot leaked ada-lu DM")
	}

	kind, v = recv(kitInbox)
	if kind != "snapshot" {
		t.Fatalf("kit first event = %s, want snapshot", kind)
	}
	kitSnap := byID(v.([]any))
	if len(kitSnap) != 1 || kitSnap[dm["id"]] == nil {
		t.Fatalf("kit snapshot = %v, want only dm", kitSnap)
	}

	// Someone else posts in a DM: both members get the updated summary.
	e.mustPost(kit, dm["id"], "Hi Mo", nil)
	if k, ev := recv(moInbox); k != "changed" {
		t.Fatalf("mo after dm post = %s", k)
	} else if c := e.conv(ev); c["id"] != dm["id"] || c["lastSeq"] != uint64(1) || c["lastMessageAt"] == nil || c["unread"] != uint64(1) {
		t.Fatalf("mo dm summary: %v", c)
	}
	if k, ev := recv(kitInbox); k != "changed" {
		t.Fatalf("kit after dm post = %s", k)
	} else if c := e.conv(ev); c["id"] != dm["id"] || c["lastSeq"] != uint64(1) || c["unread"] != uint64(0) {
		t.Fatalf("kit dm summary: %v", c)
	}

	// Non-member never sees posts in conversations they can't view, even if mentioned.
	e.mustPost(ada, secretDM["id"], "Private", nil)
	e.mustPost(ada, general["id"], "Ping [Mo]("+e.userURI(mo)+") and [Kit]("+e.userURI(kit)+")", nil)
	if k, ev := recv(moInbox); k != "changed" {
		t.Fatalf("mo after channel mention = %s", k)
	} else if c := e.conv(ev); c["id"] != general["id"] || c["lastSeq"] != uint64(2) || c["unread"] != uint64(2) || c["mentions"] != uint64(2) {
		t.Fatalf("mo channel after mention: %v", c)
	}

	// Thread mention increases mentions without increasing unread.
	e.mustPost(ada, general["id"], "Thread ping [Mo]("+e.userURI(mo)+")", map[string]any{"thread": firstMsg["id"]})
	if k, ev := recv(moInbox); k != "changed" {
		t.Fatalf("mo after thread mention = %s", k)
	} else if c := e.conv(ev); c["id"] != general["id"] || c["lastSeq"] != uint64(3) || c["unread"] != uint64(2) || c["mentions"] != uint64(3) {
		t.Fatalf("mo channel after thread mention: %v", c)
	}

	// Post in dm next: kit's very next event must be dm, proving kit never
	// received secretDM or general before it.
	e.mustPost(mo, dm["id"], "Got it", nil)
	if k, ev := recv(moInbox); k != "changed" || e.conv(ev)["id"] != dm["id"] {
		t.Fatalf("mo after reply in dm: %s %v", k, ev)
	}
	if k, ev := recv(kitInbox); k != "changed" {
		t.Fatalf("kit after mo reply = %s", k)
	} else if c := e.conv(ev); c["id"] != dm["id"] || c["lastSeq"] != uint64(2) || c["unread"] != uint64(1) {
		t.Fatalf("kit next event was %v, want dm unread=1", c)
	}

	// markRead drops unread and mentions for the caller only.
	e.must(ada, "magpie.messages", "Conversations.markRead", mt.MustStruct("MarkRead", map[string]any{"conversation": general["id"], "seq": uint64(3)}))
	e.must(mo, "magpie.messages", "Conversations.markRead", mt.MustStruct("MarkRead", map[string]any{"conversation": general["id"], "seq": uint64(3)}))
	if k, ev := recv(moInbox); k != "changed" {
		t.Fatalf("mo after markRead = %s", k)
	} else if c := e.conv(ev); c["id"] != general["id"] || c["readSeq"] != uint64(3) || c["unread"] != uint64(0) || c["mentions"] != uint64(0) {
		t.Fatalf("mo channel after markRead: %v", c)
	}

	// Archiving shows up as archived=true.
	e.must(ada, "magpie.messages", "Conversations.updateConversation",
		mt.MustStruct("UpdateConversation", map[string]any{"id": general["id"], "archived": true}))
	if k, ev := recv(moInbox); k != "changed" {
		t.Fatalf("mo after archive = %s", k)
	} else if c := e.conv(ev); c["id"] != general["id"] || c["archived"] != true {
		t.Fatalf("mo channel after archive: %v", c)
	}

	// Losing access to a space sends removed for its channels and stops further events.
	if err := e.st.Access().Revoke(e.ctx, messages.SpaceURI(e.project), mo); err != nil {
		t.Fatal(err)
	}
	// The inbox may send the archived channel's state once more before
	// it notices the revoke: a repeat of what mo already saw is fine.
	removed := map[any]bool{}
	for len(removed) < 2 {
		k, ev := recv(moInbox)
		if k == "changed" {
			if c := e.conv(ev); c["id"] == general["id"] && c["archived"] == true {
				continue
			}
		}
		if k != "removed" {
			t.Fatalf("mo after revoke = %s %v, want removed", k, ev)
		}
		removed[ev] = true
	}
	if !removed[general["id"]] || !removed[archived["id"]] {
		t.Fatalf("mo removed = %v, want general and archived", removed)
	}

	// Posts in the revoked space never reach mo; confirm by observing the next group event.
	e.must(ada, "magpie.messages", "Conversations.updateConversation",
		mt.MustStruct("UpdateConversation", map[string]any{"id": general["id"], "archived": false}))
	e.mustPost(ada, general["id"], "Secret after revoke", nil)

	grp := e.open(mo, "Team", kit)
	if k, ev := recv(moInbox); k != "changed" || e.conv(ev)["id"] != grp["id"] {
		t.Fatalf("mo after opening group = %s %v, want group", k, ev)
	}
	if k, ev := recv(kitInbox); k != "changed" || e.conv(ev)["id"] != grp["id"] {
		t.Fatalf("kit after opening group = %s %v, want group", k, ev)
	}

	// Removing a member from a group sends removed to them.
	e.must(mo, "magpie.messages", "Conversations.removeMembers",
		mt.MustStruct("Members", map[string]any{"conversation": grp["id"], "members": []any{kit}}))
	if k, ev := recv(moInbox); k != "changed" || len(e.conv(ev)["members"].([]any)) != 1 {
		t.Fatalf("mo after removing kit = %s %v", k, ev)
	}
	if k, ev := recv(kitInbox); k != "removed" || ev != grp["id"] {
		t.Fatalf("kit after removal = %s %v, want removed group", k, ev)
	}

	// Deleting a conversation sends removed to remaining members.
	e.must(mo, "magpie.messages", "Conversations.deleteConversation", grp["id"])
	if k, ev := recv(moInbox); k != "removed" || ev != grp["id"] {
		t.Fatalf("mo after delete = %s %v, want removed group", k, ev)
	}

	// Granting access to a space sends changed for its channels.
	if _, err := e.st.Access().Grant(e.ctx, api.ResourceGrant{
		Resource: messages.SpaceURI(e.project), Principal: kit, Level: api.LevelView, CreatedBy: ada,
	}); err != nil {
		t.Fatal(err)
	}
	seenGranted := map[any]bool{}
	for range 2 {
		k, ev := recv(kitInbox)
		if k != "changed" {
			t.Fatalf("kit after grant = %s %v, want changed", k, ev)
		}
		seenGranted[e.conv(ev)["id"]] = true
	}
	if !seenGranted[general["id"]] || !seenGranted[archived["id"]] {
		t.Fatalf("kit granted channels = %v, want general and archived", seenGranted)
	}
}

func TestMessagesInboxFanout(t *testing.T) {
	e := newMessageEnv(t)
	mt := e.mt

	// Create many conversations and three subscribers; a post in one DM
	// must only fan out one event per affected member, never O(conversations^2).
	for i := range 25 {
		e.must(ada, "magpie.messages", "Conversations.createChannel",
			mt.MustStruct("CreateChannel", map[string]any{"space": value.UUID(e.project), "name": "chan-" + string(rune('a'+i))}))
	}
	dm := e.open(mo, "", kit)
	_ = e.open(ada, "", lu)

	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	var spaceCalls atomic.Int64
	var moEvents, kitEvents, luEvents []messages.InboxEvent
	moReady, kitReady, luReady := make(chan struct{}), make(chan struct{}), make(chan struct{})
	moChanged, kitChanged := make(chan messages.InboxEvent, 4), make(chan messages.InboxEvent, 4)

	runInbox := func(who string, ready chan struct{}, out *[]messages.InboxEvent, changed chan messages.InboxEvent) {
		viewable := func(ctx context.Context) ([][16]byte, error) {
			spaceCalls.Add(1)
			all, err := e.ms.ChannelSpaces(ctx)
			if err != nil {
				return nil, err
			}
			var okSpaces [][16]byte
			for _, sp := range all {
				l, err := e.st.Access().Level(ctx, who, messages.SpaceURI(sp))
				if err != nil {
					return nil, err
				}
				if l >= api.LevelView {
					okSpaces = append(okSpaces, sp)
				}
			}
			return okSpaces, nil
		}
		spaceLevel := func(ctx context.Context, sp [16]byte) (api.Level, error) {
			spaceCalls.Add(1)
			return e.st.Access().Level(ctx, who, messages.SpaceURI(sp))
		}
		first := true
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = e.ms.Inbox(ctx, who, viewable, spaceLevel, func(ev messages.InboxEvent) error {
				*out = append(*out, ev)
				if first && ev.Snapshot != nil {
					first = false
					close(ready)
					return nil
				}
				if changed != nil {
					changed <- ev
				}
				return nil
			})
		}()
	}

	runInbox(mo, moReady, &moEvents, moChanged)
	runInbox(kit, kitReady, &kitEvents, kitChanged)
	runInbox(lu, luReady, &luEvents, nil)
	<-moReady
	<-kitReady
	<-luReady

	beforePost := spaceCalls.Load()
	e.mustPost(mo, dm["id"], "Hello Kit", nil)

	select {
	case ev := <-moChanged:
		if ev.Changed == nil || ev.Changed.Seen.Unread != 0 || ev.Changed.LastSeq != 1 {
			t.Fatalf("mo event: %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("mo did not receive dm event")
	}
	select {
	case ev := <-kitChanged:
		if ev.Changed == nil || ev.Changed.Seen.Unread != 1 || ev.Changed.LastSeq != 1 {
			t.Fatalf("kit event: %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("kit did not receive dm event")
	}

	// One snapshot + one changed for mo and kit; only snapshot for lu, and
	// zero extra space access calls on a DM post.
	cancel()
	wg.Wait()
	if got := spaceCalls.Load() - beforePost; got != 0 {
		t.Fatalf("space access calls during dm post = %d, want 0", got)
	}
	if len(moEvents) != 2 || len(kitEvents) != 2 || len(luEvents) != 1 {
		t.Fatalf("event counts mo=%d kit=%d lu=%d, want 2, 2, 1", len(moEvents), len(kitEvents), len(luEvents))
	}
}
