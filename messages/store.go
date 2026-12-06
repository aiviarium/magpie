package messages

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/data"
	"github.com/aiviarium/magpie/internal/ids"
)

// App is the namespace of the messages app's collections.
const App = "messages"

// Ref names one of the app's collections.
func Ref(name string) data.Ref { return data.Ref{Namespace: App, Name: name} }

var (
	conversationsRef = Ref("conversations")
	membersRef       = Ref("members")
	messagesRef      = Ref("messages")
	reactionsRef     = Ref("reactions")
	readsRef         = Ref("reads")
	changesRef       = Ref("changes")
)

// actor is Magpie's own work. It is trusted, which the collections' admin
// access needs; the app's own Level rule decides who may see what.
var actor = api.System

// Declarations are the collections of the messages app.
var Declarations = mustDeclarations(`{"collections": [
  {"name": "conversations", "scope": "global", "access": {"admin": true},
   "unique": [["pair"], ["membersKey"]],
   "fields": [
    {"name": "kind", "type": "enum", "values": ["channel", "direct", "group"], "required": true},
    {"name": "space", "type": "text"},
    {"name": "name", "type": "text"},
    {"name": "topic", "type": "longtext"},
    {"name": "madeBy", "type": "text"},
    {"name": "pair", "type": "text"},
    {"name": "membersKey", "type": "text"},
    {"name": "archived", "type": "boolean", "default": false},
    {"name": "lastSeq", "type": "integer", "default": 0},
    {"name": "lastAt", "type": "datetime"}]},
  {"name": "members", "scope": "global", "access": {"admin": true},
   "unique": [["conversation", "principal"]],
   "fields": [
    {"name": "conversation", "type": "ref", "collection": "conversations", "to": "conversation", "onDelete": "cascade", "required": true},
    {"name": "principal", "type": "text", "required": true},
    {"name": "joinedAt", "type": "datetime"}]},
  {"name": "messages", "scope": "global", "access": {"admin": true},
   "indexes": [["conversation", "number"], ["thread"]],
   "fields": [
    {"name": "conversation", "type": "ref", "collection": "conversations", "to": "conversation", "onDelete": "cascade", "required": true},
    {"name": "number", "type": "sequence", "group": "conversation"},
    {"name": "thread", "type": "ref", "collection": "messages", "to": "message", "onDelete": "cascade"},
    {"name": "author", "type": "text", "required": true},
    {"name": "body", "type": "longtext"},
    {"name": "attachments", "type": "json"},
    {"name": "mentions", "type": "json"},
    {"name": "attach", "type": "refs", "to": "blob"},
    {"name": "replies", "type": "integer", "default": 0},
    {"name": "lastReplyAt", "type": "datetime"},
    {"name": "editedAt", "type": "datetime"},
    {"name": "deleted", "type": "boolean", "default": false}]},
  {"name": "reactions", "scope": "global", "access": {"admin": true},
   "unique": [["message", "emoji", "principal"]],
   "fields": [
    {"name": "message", "type": "ref", "collection": "messages", "to": "message", "onDelete": "cascade", "required": true},
    {"name": "emoji", "type": "text", "required": true},
    {"name": "principal", "type": "text", "required": true}]},
  {"name": "reads", "scope": "global", "access": {"admin": true},
   "unique": [["conversation", "principal"]],
   "fields": [
    {"name": "conversation", "type": "ref", "collection": "conversations", "to": "conversation", "onDelete": "cascade", "required": true},
    {"name": "principal", "type": "text", "required": true},
    {"name": "readSeq", "type": "integer", "default": 0}]},
  {"name": "changes", "scope": "global", "kind": "log", "retention": {"days": 30}, "access": {"admin": true},
   "fields": [
    {"name": "conversation", "type": "text"},
    {"name": "kind", "type": "enum", "values": ["message", "removed", "conversation", "read"]},
    {"name": "message", "type": "text"},
    {"name": "principal", "type": "text"}]}
]}`)

func mustDeclarations(s string) data.Declarations {
	d, err := data.ParseDeclarations([]byte(s))
	if err != nil {
		panic("messages: " + err.Error())
	}
	return d
}

// ChangeKind is a kind of entry in the changes log.
const (
	ChangeMessage      = "message"
	ChangeRemoved      = "removed"
	ChangeConversation = "conversation"
	ChangeRead         = "read"
)

// changeRow is a change of a conversation, a message or a read, to append to
// the changes log.
func changeRow(conv [16]byte, kind string, msg *[16]byte, principal string) data.Insert {
	vals := api.Values{"conversation": ids.Hex(conv), "kind": kind}
	if msg != nil {
		vals["message"] = ids.Hex(*msg)
	}
	if principal != "" {
		vals["principal"] = principal
	}
	return data.Insert{Collection: changesRef, Values: vals}
}

// change is one entry of the changes log, as the watches read it.
type change struct {
	conv      [16]byte
	seq       int64
	kind      string
	msg       *[16]byte
	principal *string
}

func changeOf(r data.Row) change {
	c := change{seq: int64(r.Seq), kind: str(r.Values["kind"])}
	if id, ok := ids.Parse(str(r.Values["conversation"])); ok {
		c.conv = id
	}
	if s := str(r.Values["message"]); s != "" {
		if id, ok := ids.Parse(s); ok {
			c.msg = &id
		}
	}
	if s, ok := r.Values["principal"].(string); ok && s != "" {
		c.principal = &s
	}
	return c
}

// changesAfter reads the changes log after a position, oldest first.
func (m *Messages) changesAfter(ctx context.Context, after int64, limit int) ([]change, error) {
	p, err := m.o.Data.Find(ctx, actor, data.Query{
		Collection: changesRef,
		Where:      map[string]any{"seq": map[string]any{"gt": after}},
		OrderBy:    []data.Order{{Field: "seq"}},
		Limit:      limit,
	})
	if err != nil {
		return nil, err
	}
	out := make([]change, len(p.Rows))
	for i, r := range p.Rows {
		out[i] = changeOf(r)
	}
	return out, nil
}

// head is the position of the newest entry in the changes log.
func (m *Messages) head(ctx context.Context) (int64, error) {
	g, err := m.o.Data.Aggregate(ctx, actor, data.Aggregate{Collection: changesRef,
		Measures: []data.Measure{{Op: "max", Field: "seq", As: "seq"}}})
	if err != nil || len(g) == 0 {
		return 0, err
	}
	n, _ := g[0].Values["seq"].(int64)
	return n, nil
}

// all runs a find to its end, a page at a time.
func (m *Messages) all(ctx context.Context, q data.Query, fn func(data.Row) error) error {
	q.Limit = data.MaxLimit
	for {
		p, err := m.o.Data.Find(ctx, actor, q)
		if err != nil {
			return err
		}
		for _, r := range p.Rows {
			if err := fn(r); err != nil {
				return err
			}
		}
		if p.Next == "" {
			return nil
		}
		q.After = p.Next
	}
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func convID(v any) [16]byte {
	s := str(v)
	s = s[len("conversation://"):]
	id, _ := ids.Parse(s)
	return id
}

func msgID(v any) [16]byte {
	s := str(v)
	s = s[len("message://"):]
	id, _ := ids.Parse(s)
	return id
}

// conversationOf is a stored conversation row.
func conversationOf(r data.Row) Conversation {
	// The collections are written by the app's node, so the system
	// createdBy is the node; madeBy is the person.
	madeBy := str(r.Values["madeBy"])
	if madeBy == "" {
		madeBy = r.CreatedBy
	}
	c := Conversation{ID: r.ID, CreatedAt: r.CreatedAt, CreatedBy: madeBy, Version: int64(r.Rev), Members: []string{}}
	c.Kind = str(r.Values["kind"])
	if s := str(r.Values["space"]); s != "" {
		if id, ok := ids.Parse(s); ok {
			c.Space = &id
		}
	}
	c.Name = str(r.Values["name"])
	c.Topic = str(r.Values["topic"])
	c.Archived, _ = r.Values["archived"].(bool)
	c.LastSeq, _ = r.Values["lastSeq"].(int64)
	if at, ok := r.Values["lastAt"].(time.Time); ok && c.LastSeq > 0 {
		c.LastAt = &at
	}
	return c
}

// messageOf is a stored message row.
func messageOf(r data.Row) Message {
	x := Message{ID: r.ID, CreatedAt: r.CreatedAt, Version: int64(r.Rev), Mentions: []string{}}
	x.Conversation = convID(r.Values["conversation"])
	x.Seq, _ = r.Values["number"].(int64)
	if s := str(r.Values["thread"]); s != "" {
		id := msgID(s)
		x.Thread = &id
	}
	x.Author = str(r.Values["author"])
	x.Body = str(r.Values["body"])
	x.Attachments = attachmentsOf(r.Values["attachments"])
	for _, v := range listOf(r.Values["mentions"]) {
		if s, ok := v.(string); ok {
			x.Mentions = append(x.Mentions, s)
		}
	}
	x.Replies, _ = r.Values["replies"].(int64)
	if at, ok := r.Values["lastReplyAt"].(time.Time); ok {
		x.LastReplyAt = &at
	}
	if at, ok := r.Values["editedAt"].(time.Time); ok {
		x.EditedAt = &at
	}
	x.Deleted, _ = r.Values["deleted"].(bool)
	return x
}

func listOf(v any) []any {
	l, _ := v.([]any)
	return l
}

func attachmentsOf(v any) []Attachment {
	l := listOf(v)
	out := make([]Attachment, 0, len(l))
	for _, e := range l {
		m, _ := e.(map[string]any)
		var a Attachment
		if id, ok := ids.Parse(str(m["blob"])); ok {
			a.Blob = id
		}
		a.Name = str(m["name"])
		a.ContentType = str(m["contentType"])
		switch n := m["size"].(type) {
		case int64:
			a.Size = uint64(n)
		case float64:
			a.Size = uint64(n)
		case uint64:
			a.Size = n
		}
		out = append(out, a)
	}
	return out
}

func attachmentsValue(list []Attachment) []any {
	out := make([]any, len(list))
	for i, a := range list {
		out[i] = map[string]any{"blob": ids.Hex(a.Blob), "name": a.Name, "contentType": a.ContentType, "size": a.Size}
	}
	return out
}

func attachmentRefs(list []Attachment) []any {
	out := make([]any, len(list))
	for i, a := range list {
		out[i] = "blob://" + ids.Hex(a.Blob)
	}
	return out
}

func mentionsValue(list []string) []any {
	out := make([]any, len(list))
	for i, s := range list {
		out[i] = s
	}
	return out
}

// jsonValue is a JSON-shaped value for a write.
func jsonValue(v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// membersOf answers the members of some conversations, in the order they
// joined.
func (m *Messages) membersOf(ctx context.Context, convs [][16]byte) (map[[16]byte][]string, error) {
	out := map[[16]byte][]string{}
	if len(convs) == 0 {
		return out, nil
	}
	uris := make([]any, len(convs))
	for i, id := range convs {
		uris[i] = ConversationURI(id)
	}
	err := m.all(ctx, data.Query{Collection: membersRef,
		Where:   map[string]any{"conversation": map[string]any{"in": uris}},
		OrderBy: []data.Order{{Field: "joinedAt"}, {Field: "principal"}}}, func(r data.Row) error {
		id := convID(r.Values["conversation"])
		out[id] = append(out[id], str(r.Values["principal"]))
		return nil
	})
	return out, err
}

// getConversation reads one conversation row.
func (m *Messages) getConversation(ctx context.Context, id [16]byte) (Conversation, error) {
	rs, err := m.o.Data.Get(ctx, actor, conversationsRef, [][16]byte{id}, false)
	if err != nil {
		return Conversation{}, err
	}
	if len(rs) == 0 {
		return Conversation{}, fmt.Errorf("no such conversation: %w", api.ErrNotFound)
	}
	c := conversationOf(rs[0])
	ms, err := m.membersOf(ctx, [][16]byte{id})
	if err != nil {
		return c, err
	}
	c.Members = ms[id]
	if c.Members == nil {
		c.Members = []string{}
	}
	return c, nil
}

// getMany reads some conversations, by id, with their members.
func (m *Messages) getMany(ctx context.Context, idl [][16]byte) (map[[16]byte]Conversation, error) {
	out := make(map[[16]byte]Conversation, len(idl))
	if len(idl) == 0 {
		return out, nil
	}
	rs, err := m.o.Data.Get(ctx, actor, conversationsRef, idl, false)
	if err != nil {
		return nil, err
	}
	ids := make([][16]byte, len(rs))
	for i, r := range rs {
		out[r.ID], ids[i] = conversationOf(r), r.ID
	}
	ms, err := m.membersOf(ctx, ids)
	if err != nil {
		return nil, err
	}
	for id, c := range out {
		c.Members = ms[id]
		if c.Members == nil {
			c.Members = []string{}
		}
		out[id] = c
	}
	return out, nil
}

// getMessage reads one message row.
func (m *Messages) getMessage(ctx context.Context, id [16]byte) (Message, error) {
	rs, err := m.o.Data.Get(ctx, actor, messagesRef, [][16]byte{id}, false)
	if err != nil {
		return Message{}, err
	}
	if len(rs) == 0 {
		return Message{}, fmt.Errorf("no such message: %w", api.ErrNotFound)
	}
	return messageOf(rs[0]), nil
}

// conversationURI is the ref value of a conversation.
func conversationURI(id [16]byte) string { return ConversationURI(id) }

// spaceHex is a space id as the conversations keep it.
func spaceHex(id [16]byte) string { return ids.Hex(id) }
