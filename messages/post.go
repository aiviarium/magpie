package messages

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/data"
	"github.com/aiviarium/magpie/entities"
	"github.com/aiviarium/magpie/internal/ids"
)

// Attachment is a file attached to a message, as it was when attached.
type Attachment struct {
	Blob        [16]byte
	Name        string
	ContentType string
	Size        uint64
}

// Reaction is who reacted to a message the same way, the first first.
type Reaction struct {
	Emoji string
	By    []string
}

// Message is a message's record.
type Message struct {
	ID           [16]byte
	Conversation [16]byte
	Seq          int64
	// Thread is the message whose thread it answers.
	Thread      *[16]byte
	Author      string
	Body        string
	Attachments []Attachment
	Reactions   []Reaction
	Mentions    []string
	Replies     int64
	LastReplyAt *time.Time
	CreatedAt   time.Time
	EditedAt    *time.Time
	Deleted     bool
	Version     int64
}

// URI is the message's URI.
func (m Message) URI() string { return MessageURI(m.ID) }

// many are messages by id with their reactions, in the order asked.
func (m *Messages) many(ctx context.Context, idl [][16]byte) ([]Message, error) {
	if len(idl) == 0 {
		return []Message{}, nil
	}
	rs, err := m.o.Data.Get(ctx, actor, messagesRef, idl, false)
	if err != nil {
		return nil, err
	}
	out := make([]Message, len(rs))
	for i, r := range rs {
		out[i] = messageOf(r)
	}
	if err := m.reactions(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

// reactions fills each message's reactions, grouped from the reactions rows.
func (m *Messages) reactions(ctx context.Context, list []Message) error {
	var idl []any
	for i := range list {
		list[i].Reactions = []Reaction{}
		if !list[i].Deleted {
			idl = append(idl, MessageURI(list[i].ID))
		}
	}
	if len(idl) == 0 {
		return nil
	}
	at := make(map[[16]byte]int, len(list))
	for i := range list {
		at[list[i].ID] = i
	}
	type key struct {
		msg   [16]byte
		emoji string
	}
	seen := map[key]int{}
	return m.all(ctx, data.Query{Collection: reactionsRef, Where: map[string]any{"message": map[string]any{"in": idl}},
		OrderBy: []data.Order{{Field: "createdAt"}, {Field: "principal"}}}, func(r data.Row) error {
		id := msgID(r.Values["message"])
		emoji := str(r.Values["emoji"])
		n := at[id]
		k := key{id, emoji}
		i, ok := seen[k]
		if !ok {
			list[n].Reactions = append(list[n].Reactions, Reaction{Emoji: emoji})
			i = len(list[n].Reactions) - 1
			seen[k] = i
		}
		list[n].Reactions[i].By = append(list[n].Reactions[i].By, str(r.Values["principal"]))
		return nil
	})
}

// GetMessage is a message.
func (m *Messages) GetMessage(ctx context.Context, id [16]byte) (Message, error) {
	list, err := m.many(ctx, [][16]byte{id})
	if err != nil {
		return Message{}, err
	}
	if len(list) == 0 {
		return Message{}, fmt.Errorf("no such message: %w", api.ErrNotFound)
	}
	return list[0], nil
}

// mention is a link's target that names an entity: scheme://id, other than
// the web's schemes.
var mention = regexp.MustCompile("[a-z][a-z0-9.+-]*://[^\\s()<>\\[\\]\"'`]+")

var webSchemes = map[string]bool{"http": true, "https": true, "ftp": true, "ws": true, "wss": true, "file": true}

// Mentions are the entities a text links to, such as user://, issue:// and
// document://, in order, each once.
func Mentions(text string) []string {
	out := []string{}
	for _, u := range mention.FindAllString(text, -1) {
		u = strings.TrimRight(u, ".,;:!?")
		scheme, _, err := entities.ParseURI(u)
		if err != nil || webSchemes[scheme] || slices.Contains(out, u) {
			continue
		}
		out = append(out, u)
		if len(out) == MaxMentions {
			break
		}
	}
	return out
}

func checkBody(body string, attachments int) (string, error) {
	body = strings.TrimRightFunc(body, unicode.IsSpace)
	switch {
	case !utf8.ValidString(body):
		return "", fmt.Errorf("the text is not UTF-8: %w", api.ErrInvalid)
	case len(body) > MaxBody:
		return "", fmt.Errorf("a message is at most %d bytes: %w", MaxBody, api.ErrInvalid)
	case strings.TrimSpace(body) == "" && attachments == 0:
		return "", fmt.Errorf("a message has text or a file: %w", api.ErrInvalid)
	}
	return body, nil
}

// Post is a message to post.
type Post struct {
	Conversation [16]byte
	// Thread is a message to answer in its thread; an answer to an answer
	// joins the same thread.
	Thread      *[16]byte
	Body        string
	Attachments []Attachment
	By          string
}

// Post posts a message, and tells the people it concerns.
func (m *Messages) Post(ctx context.Context, p Post) (Message, error) {
	body, err := checkBody(p.Body, len(p.Attachments))
	if err != nil {
		return Message{}, err
	}
	if len(p.Attachments) > MaxAttachments {
		return Message{}, fmt.Errorf("a message has at most %d files: %w", MaxAttachments, api.ErrInvalid)
	}
	att, err := jsonValue(attachmentsValue(p.Attachments))
	if err != nil {
		return Message{}, err
	}
	mentions := Mentions(body)
	c, err := m.getConversation(ctx, p.Conversation)
	if err != nil {
		return Message{}, err
	}
	if c.Archived {
		return Message{}, fmt.Errorf("the conversation is archived: %w", api.ErrPrecondition)
	}
	var root *[16]byte
	if p.Thread != nil {
		x, err := m.GetMessage(ctx, *p.Thread)
		if errors.Is(err, api.ErrNotFound) || (err == nil && x.Conversation != c.ID) {
			return Message{}, fmt.Errorf("the conversation has no such message to answer: %w", api.ErrNotFound)
		}
		if err != nil {
			return Message{}, err
		}
		root = p.Thread
		if x.Thread != nil {
			root = x.Thread
			if r, err := m.GetMessage(ctx, *root); err != nil {
				return Message{}, err
			} else if r.Deleted {
				return Message{}, fmt.Errorf("the message was deleted, so its thread takes no answers: %w", api.ErrPrecondition)
			}
		} else if x.Deleted {
			return Message{}, fmt.Errorf("the message was deleted, so its thread takes no answers: %w", api.ErrPrecondition)
		}
	}
	vals := api.Values{"conversation": conversationURI(c.ID), "author": p.By, "body": body, "attachments": att,
		"attach": attachmentRefs(p.Attachments), "mentions": mentionsValue(mentions)}
	if root != nil {
		vals["thread"] = MessageURI(*root)
	}
	r, err := m.o.Data.Insert(ctx, actor, data.Insert{Collection: messagesRef, Values: vals}, "")
	if err != nil {
		return Message{}, err
	}
	id := r.ID
	seq, _ := r.Values["number"].(int64)
	now := time.Now()
	ops := []data.Op{
		{Update: &data.Update{Collection: conversationsRef, ID: c.ID, Ops: []data.FieldOp{
			{Field: "lastSeq", Op: "max", Value: seq},
			{Field: "lastAt", Op: "max", Value: now}}}},
	}
	if root != nil {
		ops = append(ops, data.Op{Update: &data.Update{Collection: messagesRef, ID: *root, Ops: []data.FieldOp{
			{Field: "replies", Op: "increment", Value: int64(1)},
			{Field: "lastReplyAt", Op: "max", Value: now}}}})
	}
	cr := changeRow(c.ID, ChangeMessage, &id, p.By)
	ops = append(ops, data.Op{Insert: &cr})
	if root != nil {
		rr := changeRow(c.ID, ChangeMessage, root, p.By)
		ops = append(ops, data.Op{Insert: &rr})
	}
	if _, err := m.o.Data.Batch(ctx, actor, ops, ""); err != nil {
		return Message{}, err
	}
	x, err := m.GetMessage(ctx, id)
	if err != nil {
		return Message{}, err
	}
	m.indexMessage(ctx, c, x)
	m.tellPost(ctx, c, x)
	return x, nil
}

// lockMessage takes a message's conversation and reads the message.
func (m *Messages) lockMessage(ctx context.Context, id [16]byte) (Conversation, Message, error) {
	x, err := m.GetMessage(ctx, id)
	if err != nil {
		return Conversation{}, Message{}, err
	}
	c, err := m.getConversation(ctx, x.Conversation)
	return c, x, err
}

// Edit changes a message's text, and tells people it newly mentions.
func (m *Messages) Edit(ctx context.Context, id [16]byte, body, by string) (Message, error) {
	c, before, err := m.lockMessage(ctx, id)
	if err != nil {
		return Message{}, err
	}
	switch {
	case before.Deleted:
		return Message{}, fmt.Errorf("the message was deleted: %w", api.ErrPrecondition)
	case c.Archived:
		return Message{}, fmt.Errorf("the conversation is archived: %w", api.ErrPrecondition)
	}
	if body, err = checkBody(body, len(before.Attachments)); err != nil {
		return Message{}, err
	}
	up := data.Update{Collection: messagesRef, ID: id, Patch: api.Values{"body": body, "mentions": mentionsValue(Mentions(body)), "editedAt": time.Now()}}
	cr := changeRow(c.ID, ChangeMessage, &id, by)
	if _, err := m.o.Data.Batch(ctx, actor, []data.Op{{Update: &up}, {Insert: &cr}}, ""); err != nil {
		return Message{}, err
	}
	x, err := m.GetMessage(ctx, id)
	if err != nil {
		return Message{}, err
	}
	m.indexMessage(ctx, c, x)
	var added []string
	for _, u := range x.Mentions {
		if !slices.Contains(before.Mentions, u) {
			added = append(added, u)
		}
	}
	m.tellMentions(ctx, c, x, added, map[string]bool{})
	return x, nil
}

// DeleteMessage deletes a message. Its place stays, empty, for its thread
// and the conversation's order.
func (m *Messages) DeleteMessage(ctx context.Context, id [16]byte, by string) error {
	c, x, err := m.lockMessage(ctx, id)
	if errors.Is(err, api.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if x.Deleted {
		return nil
	}
	ops := []data.Op{
		{Update: &data.Update{Collection: messagesRef, ID: id, Patch: api.Values{
			"body": "", "attachments": []any{}, "attach": []any{}, "mentions": []any{}, "deleted": true}}},
	}
	cr := changeRow(c.ID, ChangeMessage, &id, by)
	ops = append(ops, data.Op{Insert: &cr})
	if x.Thread != nil {
		ops = append(ops, data.Op{Update: &data.Update{Collection: messagesRef, ID: *x.Thread,
			Ops: []data.FieldOp{{Field: "replies", Op: "increment", Value: int64(-1)}}}})
		rr := changeRow(c.ID, ChangeMessage, x.Thread, by)
		ops = append(ops, data.Op{Insert: &rr})
	}
	_, err = m.o.Data.Batch(ctx, actor, ops, "")
	return err
}

func checkEmoji(e string) (string, error) {
	e = strings.TrimSpace(e)
	if e == "" || len(e) > MaxEmoji || !utf8.ValidString(e) || strings.IndexFunc(e, unicode.IsSpace) >= 0 {
		return "", fmt.Errorf("a reaction is an emoji or a short name such as :ship:, at most %d bytes: %w", MaxEmoji, api.ErrInvalid)
	}
	return e, nil
}

// React adds or takes away a principal's reaction.
func (m *Messages) React(ctx context.Context, id [16]byte, emoji, by string, add bool) (Message, error) {
	emoji, err := checkEmoji(emoji)
	if err != nil {
		return Message{}, err
	}
	c, x, err := m.lockMessage(ctx, id)
	if err != nil {
		return Message{}, err
	}
	cr := changeRow(c.ID, ChangeMessage, &id, by)
	if !add {
		var row data.Row
		e := m.all(ctx, data.Query{Collection: reactionsRef, Where: map[string]any{"message": MessageURI(id), "emoji": emoji, "principal": by}},
			func(r data.Row) error { row = r; return errStop })
		if e != nil && !errors.Is(e, errStop) {
			return Message{}, e
		}
		if row.ID == ([16]byte{}) {
			return m.GetMessage(ctx, id)
		}
		del := data.Delete{Collection: reactionsRef, ID: row.ID, Purge: true}
		if _, err := m.o.Data.Batch(ctx, actor, []data.Op{{Delete: &del}, {Insert: &cr}}, ""); err != nil {
			return Message{}, err
		}
		return m.GetMessage(ctx, id)
	}
	switch {
	case x.Deleted:
		return Message{}, fmt.Errorf("the message was deleted: %w", api.ErrPrecondition)
	case c.Archived:
		return Message{}, fmt.Errorf("the conversation is archived: %w", api.ErrPrecondition)
	}
	g, err := m.o.Data.Aggregate(ctx, actor, data.Aggregate{Collection: reactionsRef,
		Where: map[string]any{"message": MessageURI(id)}, GroupBy: []string{"emoji"}, Measures: []data.Measure{{Op: "count", As: "n"}}})
	if err != nil {
		return Message{}, err
	}
	have, same := 0, false
	for _, grp := range g {
		have++
		if grp.Group["emoji"] == emoji {
			same = true
		}
	}
	if !same && have >= MaxReactions {
		return Message{}, fmt.Errorf("a message has at most %d different reactions: %w", MaxReactions, api.ErrInvalid)
	}
	in := data.Insert{Collection: reactionsRef, Values: api.Values{"message": MessageURI(id), "emoji": emoji, "principal": by}}
	_, err = m.o.Data.Batch(ctx, actor, []data.Op{{Insert: &in}, {Insert: &cr}}, "")
	if errors.Is(err, api.ErrExists) {
		return m.GetMessage(ctx, id)
	}
	if err != nil {
		return Message{}, err
	}
	return m.GetMessage(ctx, id)
}

// Query selects a page of a conversation's messages.
type Query struct {
	Conversation [16]byte
	// Thread selects its answers; nil selects the messages outside
	// threads.
	Thread *[16]byte
	// Before and After bound the seqs, 0 for no bound. With After the
	// page starts there; otherwise it ends at Before, or the last.
	Before, After int64
	Limit         int
}

// Page is a page of messages, oldest first, whether there are more beyond
// it, and the conversation's version from before it was read: a watch from
// there misses nothing.
func (m *Messages) Page(ctx context.Context, q Query) ([]Message, bool, int64, error) {
	version, err := m.head(ctx)
	if err != nil {
		return nil, false, 0, err
	}
	if _, err := m.getConversation(ctx, q.Conversation); err != nil {
		return nil, false, 0, err
	}
	if q.Thread != nil {
		x, err := m.GetMessage(ctx, *q.Thread)
		if errors.Is(err, api.ErrNotFound) || (err == nil && (x.Conversation != q.Conversation || x.Thread != nil)) {
			return nil, false, 0, fmt.Errorf("the conversation has no such thread: %w", api.ErrNotFound)
		}
		if err != nil {
			return nil, false, 0, err
		}
	}
	where := map[string]any{"conversation": conversationURI(q.Conversation)}
	if q.Thread == nil {
		where["thread"] = map[string]any{"eq": nil}
	} else {
		where["thread"] = MessageURI(*q.Thread)
	}
	var bounds []any
	if q.Before > 0 {
		bounds = append(bounds, map[string]any{"number": map[string]any{"lt": q.Before}})
	}
	if q.After > 0 {
		bounds = append(bounds, map[string]any{"number": map[string]any{"gt": q.After}})
	}
	if len(bounds) > 0 {
		where["and"] = bounds
	}
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultPage
	}
	limit = min(limit, MaxPage)
	order := data.Order{Field: "number", Descending: true}
	if q.After > 0 {
		order.Descending = false
	}
	p, err := m.o.Data.Find(ctx, actor, data.Query{Collection: messagesRef, Where: where, OrderBy: []data.Order{order}, Limit: limit + 1})
	if err != nil {
		return nil, false, 0, err
	}
	list := make([]Message, len(p.Rows))
	for i, r := range p.Rows {
		list[i] = messageOf(r)
	}
	more := len(list) > limit
	if more {
		list = list[:limit]
	}
	if err := m.reactions(ctx, list); err != nil {
		return nil, false, 0, err
	}
	if order.Descending {
		slices.Reverse(list)
	}
	return list, more, version, nil
}

// Attached are the conversations a blob is attached to messages of, at
// most 20.
func (m *Messages) Attached(ctx context.Context, blob [16]byte) ([]Conversation, error) {
	uri := "blob://" + ids.Hex(blob)
	var ids [][16]byte
	seen := map[[16]byte]bool{}
	err := m.all(ctx, data.Query{Collection: messagesRef, Where: map[string]any{"attach": map[string]any{"contains": []any{uri}}}}, func(r data.Row) error {
		id := convID(r.Values["conversation"])
		if !seen[id] && len(ids) < 20 {
			seen[id] = true
			ids = append(ids, id)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]Conversation, 0, len(ids))
	for _, id := range ids {
		c, err := m.getConversation(ctx, id)
		if err != nil {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

// ---- the index

// excerpt is a text's first line, cut to n characters.
func excerpt(s string, n int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:n-1])) + "…"
}

func (m *Messages) indexMessage(ctx context.Context, c Conversation, x Message) {
	if m.o.Entities == nil || c.Kind != KindChannel {
		return
	}
	title := excerpt(x.Body, 80)
	text := x.Body
	for _, a := range x.Attachments {
		if title == "" {
			title = a.Name
		}
		text += "\n" + a.Name
	}
	if _, err := m.o.Entities.Register(context.WithoutCancel(ctx), "", entities.Record{URI: x.URI(), Title: title, Subtitle: "#" + c.Name,
		Icon: "message", Space: c.Space, Parent: c.URI(), SearchText: text, Refs: x.Mentions}); err != nil {
		m.log.Warn("cannot index a message", "message", x.URI(), "err", err)
	}
}
