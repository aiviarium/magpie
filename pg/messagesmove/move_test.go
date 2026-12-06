package messagesmove_test

import (
	"context"
	"encoding/hex"
	"testing"
	"time"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/data"
	"github.com/aiviarium/magpie/internal/ids"
	"github.com/aiviarium/magpie/messages"
	pgdata "github.com/aiviarium/magpie/pg/data"
	"github.com/aiviarium/magpie/pg/messagesmove"
	"github.com/aiviarium/magpie/pg/pgtest"
)

// oldTables is the messages tables as migration 0001 made them (its lines
// 164-523), which the move reads.
var oldTables = []string{
	`CREATE TABLE magpie.conversation_members (
    conversation uuid NOT NULL,
    principal text NOT NULL,
    joined_at timestamp with time zone DEFAULT now() NOT NULL
)`,
	`CREATE TABLE magpie.conversations (
    id uuid NOT NULL,
    kind text NOT NULL,
    space_id uuid,
    name text DEFAULT ''::text NOT NULL,
    topic text DEFAULT ''::text NOT NULL,
    pair text,
    archived boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    created_by text NOT NULL,
    last_seq bigint DEFAULT 0 NOT NULL,
    last_at timestamp with time zone,
    version bigint DEFAULT 0 NOT NULL
)`,
	`CREATE SEQUENCE magpie.message_change_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1`,
	`CREATE TABLE magpie.message_changes (
    conversation uuid NOT NULL,
    seq bigint NOT NULL,
    kind text NOT NULL,
    message uuid,
    principal text,
    at timestamp with time zone DEFAULT now() NOT NULL
)`,
	`CREATE TABLE magpie.message_reactions (
    message uuid NOT NULL,
    emoji text NOT NULL,
    principal text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
)`,
	`CREATE TABLE magpie.message_reads (
    conversation uuid NOT NULL,
    principal text NOT NULL,
    read_seq bigint DEFAULT 0 NOT NULL
)`,
	`CREATE TABLE magpie.messages (
    id uuid NOT NULL,
    conversation uuid NOT NULL,
    seq bigint NOT NULL,
    thread uuid,
    author text NOT NULL,
    body text NOT NULL,
    attachments jsonb DEFAULT '[]'::jsonb NOT NULL,
    mentions text[] DEFAULT '{}'::text[] NOT NULL,
    replies integer DEFAULT 0 NOT NULL,
    last_reply_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    edited_at timestamp with time zone,
    deleted boolean DEFAULT false NOT NULL,
    version bigint NOT NULL
)`,
}

func TestMove(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	url, key := pgtest.URL(t), pgtest.Key(t)
	st := pgtest.StoreKey(t, url, key)
	d, err := pgdata.New(pgdata.Options{Pool: st.Pool(), Platform: st})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Install(ctx, "messages", messages.Declarations); err != nil {
		t.Fatal(err)
	}
	// The migration drops empty old tables, so the test makes them again.
	for _, q := range oldTables {
		if _, err := st.Pool().Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	conv, dm, space := ids.New(), ids.New(), ids.New()
	m1, m2, m3 := ids.New(), ids.New(), ids.New()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO magpie.conversations (id, kind, space_id, name, topic, archived, created_at, created_by, last_seq, last_at, version)
		  VALUES ($1, 'channel', $2, 'general', 'Everything', false, now() - interval '1 hour', 'user:ann', 3, now(), 3)`, []any{conv, space}},
		{`INSERT INTO magpie.conversations (id, kind, name, pair, created_at, created_by, last_seq, version)
		  VALUES ($1, 'direct', '', 'user:ann user:kit', now(), 'user:ann', 0, 0)`, []any{dm}},
		{`INSERT INTO magpie.conversation_members (conversation, principal) VALUES ($1, 'user:ann'), ($1, 'user:kit')`, []any{dm}},
		{`INSERT INTO magpie.messages (id, conversation, seq, author, body, attachments, mentions, replies, created_at, deleted, version)
		  VALUES ($1, $4, 1, 'user:ann', 'one', '[{"blob":"aaaa","name":"a.txt","contentType":"text/plain","size":3}]', '{}', 0, now(), false, 1),
		         ($2, $4, 2, 'user:kit', 'two', '[]', '{"user://bbbb"}', 0, now(), false, 2),
		         ($3, $4, 3, 'user:ann', 'three', '[]', '{}', 0, now(), false, 3)`, []any{m1, m2, m3, conv}},
		{`INSERT INTO magpie.message_reactions (message, emoji, principal) VALUES ($1, ':ship:', 'user:kit')`, []any{m1}},
		{`INSERT INTO magpie.message_reads (conversation, principal, read_seq) VALUES ($1, 'user:kit', 2)`, []any{dm}},
		{`INSERT INTO magpie.message_changes (conversation, seq, kind, message, principal) VALUES ($1, 1, 'message', $2, 'user:ann')`, []any{conv, m1}},
	} {
		if _, err := st.Pool().Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}

	if err := messagesmove.Move(ctx, st.Pool(), d); err != nil {
		t.Fatal(err)
	}

	// The rows are in the collections, with their ids and values.
	got, err := d.Get(ctx, api.System, messages.Ref("conversations"), [][16]byte{conv}, false)
	if err != nil || len(got) != 1 || got[0].Values["kind"] != "channel" ||
		got[0].Values["space"] != hex.EncodeToString(space[:]) {
		t.Fatalf("the channel: %+v %v", got, err)
	}
	ms, err := d.Find(ctx, api.System, data.Query{Collection: messages.Ref("members"), Where: map[string]any{"conversation": messages.ConversationURI(dm)}})
	if err != nil || len(ms.Rows) != 2 {
		t.Fatalf("the members: %+v %v", ms.Rows, err)
	}
	xs, err := d.Find(ctx, api.System, data.Query{Collection: messages.Ref("messages"), Where: map[string]any{"conversation": messages.ConversationURI(conv)},
		OrderBy: []data.Order{{Field: "number"}}})
	if err != nil || len(xs.Rows) != 3 || xs.Rows[0].Values["number"] != int64(1) || xs.Rows[2].Values["number"] != int64(3) {
		t.Fatalf("the messages: %+v %v", xs.Rows, err)
	}
	if att := xs.Rows[0].Values["attach"].([]any); len(att) != 1 || att[0] != "blob://aaaa" {
		t.Fatalf("the attachment references: %v", att)
	}
	cs, err := d.Find(ctx, api.System, data.Query{Collection: messages.Ref("changes")})
	if err != nil || len(cs.Rows) != 1 || cs.Rows[0].Values["kind"] != "message" {
		t.Fatalf("the changes: %+v %v", cs.Rows, err)
	}

	// The tables are gone, and a second run does nothing.
	var name *string
	if err := st.Pool().QueryRow(ctx, "SELECT to_regclass('magpie.conversations')::text").Scan(&name); err != nil || name != nil {
		t.Fatalf("the table is still there: %v %v", name, err)
	}
	if err := messagesmove.Move(ctx, st.Pool(), d); err != nil {
		t.Fatal(err)
	}

	// A new message goes on from the old last seq.
	app, err := messages.New(messages.Options{Data: d, Platform: st})
	if err != nil {
		t.Fatal(err)
	}
	x, err := app.Post(ctx, messages.Post{Conversation: conv, Body: "new", By: "user:ann"})
	if err != nil {
		t.Fatal(err)
	}
	if x.Seq != 4 {
		t.Fatalf("the next message's seq: %d", x.Seq)
	}
}
