package messages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/entities"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/ids"
)

// Attachment is a file attached to a message, as it was when attached.
type Attachment struct {
	Blob        [16]byte
	Name        string
	ContentType string
	Size        uint64
}

type attachmentJSON struct {
	Blob        string `json:"blob"`
	Name        string `json:"name"`
	ContentType string `json:"contentType"`
	Size        uint64 `json:"size"`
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

const msgColumns = `m.id, m.conversation, m.seq, m.thread, m.author, m.body, m.attachments, m.mentions, m.replies, m.last_reply_at,
	m.created_at, m.edited_at, m.deleted, m.version`

func scanMessage(row pgx.Row) (Message, error) {
	var x Message
	var att []byte
	err := row.Scan(&x.ID, &x.Conversation, &x.Seq, &x.Thread, &x.Author, &x.Body, &att, &x.Mentions, &x.Replies, &x.LastReplyAt,
		&x.CreatedAt, &x.EditedAt, &x.Deleted, &x.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return x, fmt.Errorf("no such message: %w", api.ErrNotFound)
	}
	if err != nil {
		return x, err
	}
	var list []attachmentJSON
	if err := json.Unmarshal(att, &list); err != nil {
		return x, err
	}
	x.Attachments = make([]Attachment, 0, len(list))
	for _, a := range list {
		id, _ := ids.Parse(a.Blob)
		x.Attachments = append(x.Attachments, Attachment{Blob: id, Name: a.Name, ContentType: a.ContentType, Size: a.Size})
	}
	return x, nil
}

func attachmentsJSON(list []Attachment) (string, error) {
	out := make([]attachmentJSON, len(list))
	for n, a := range list {
		out[n] = attachmentJSON{Blob: ids.Hex(a.Blob), Name: a.Name, ContentType: a.ContentType, Size: a.Size}
	}
	b, err := json.Marshal(out)
	return string(b), err
}

// many are messages by id with their reactions, in the order of rows.
func (m *Messages) many(ctx context.Context, rows pgx.Rows) ([]Message, error) {
	out := []Message{}
	for rows.Next() {
		x, err := scanMessage(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, m.reactions(ctx, out)
}

func (m *Messages) reactions(ctx context.Context, list []Message) error {
	if len(list) == 0 {
		return nil
	}
	at := make(map[[16]byte]int, len(list))
	idl := make([][16]byte, len(list))
	for n, x := range list {
		at[x.ID], idl[n] = n, x.ID
		list[n].Reactions = []Reaction{}
	}
	rows, err := m.q(ctx).Query(ctx, `SELECT message, emoji, array_agg(principal ORDER BY created_at, principal)
		FROM rookery.message_reactions WHERE message = ANY ($1) GROUP BY message, emoji ORDER BY min(created_at), emoji`, idl)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id [16]byte
		var r Reaction
		if err := rows.Scan(&id, &r.Emoji, &r.By); err != nil {
			return err
		}
		n := at[id]
		list[n].Reactions = append(list[n].Reactions, r)
	}
	return rows.Err()
}

// GetMessage is a message.
func (m *Messages) GetMessage(ctx context.Context, id [16]byte) (Message, error) {
	rows, err := m.q(ctx).Query(ctx, "SELECT "+msgColumns+" FROM rookery.messages m WHERE m.id = $1", id)
	if err != nil {
		return Message{}, err
	}
	list, err := m.many(ctx, rows)
	if err != nil {
		return Message{}, err
	}
	if len(list) == 0 {
		return Message{}, fmt.Errorf("no such message: %w", api.ErrNotFound)
	}
	return list[0], nil
}

func (m *Messages) messagesByID(ctx context.Context, idl [][16]byte) (map[[16]byte]Message, error) {
	rows, err := m.q(ctx).Query(ctx, "SELECT "+msgColumns+" FROM rookery.messages m WHERE m.id = ANY ($1)", idl)
	if err != nil {
		return nil, err
	}
	list, err := m.many(ctx, rows)
	if err != nil {
		return nil, err
	}
	out := make(map[[16]byte]Message, len(list))
	for _, x := range list {
		out[x.ID] = x
	}
	return out, nil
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
	att, err := attachmentsJSON(p.Attachments)
	if err != nil {
		return Message{}, err
	}
	mentions := Mentions(body)
	id := ids.New()
	var c Conversation
	var root *[16]byte
	err = dbtx.Begin(ctx, m.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if c, err = lock(ctx, tx, p.Conversation); err != nil {
			return err
		}
		if c.Archived {
			return fmt.Errorf("the conversation is archived: %w", api.ErrPrecondition)
		}
		if p.Thread != nil {
			var conv [16]byte
			var parent *[16]byte
			var deleted bool
			err := tx.QueryRow(ctx, "SELECT conversation, thread, deleted FROM rookery.messages WHERE id = $1", *p.Thread).Scan(&conv, &parent, &deleted)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && conv != c.ID) {
				return fmt.Errorf("the conversation has no such message to answer: %w", api.ErrNotFound)
			}
			if err != nil {
				return err
			}
			root = p.Thread
			if parent != nil {
				root = parent
				if err := tx.QueryRow(ctx, "SELECT deleted FROM rookery.messages WHERE id = $1", *root).Scan(&deleted); err != nil {
					return err
				}
			}
			if deleted {
				return fmt.Errorf("the message was deleted, so its thread takes no answers: %w", api.ErrPrecondition)
			}
		}
		v, err := m.record(ctx, tx, c.ID, "message", &id, p.By)
		if err != nil {
			return err
		}
		seq := c.LastSeq + 1
		if _, err := tx.Exec(ctx, `INSERT INTO rookery.messages (id, conversation, seq, thread, author, body, attachments, mentions, version)
			VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8, $9)`, id, c.ID, seq, root, p.By, body, att, mentions, v); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE rookery.conversations SET last_seq = $2, last_at = now() WHERE id = $1", c.ID, seq); err != nil {
			return err
		}
		if root == nil {
			return nil
		}
		if v, err = m.record(ctx, tx, c.ID, "message", root, p.By); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE rookery.messages SET replies = replies + 1, last_reply_at = now(), version = $2 WHERE id = $1", *root, v)
		return err
	})
	if err != nil {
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

// lockMessage takes the lock of a message's conversation, then reads the
// message. Locks are always taken in that order.
func lockMessage(ctx context.Context, tx pgx.Tx, id [16]byte) (Conversation, Message, error) {
	var conv [16]byte
	err := tx.QueryRow(ctx, "SELECT conversation FROM rookery.messages WHERE id = $1", id).Scan(&conv)
	if errors.Is(err, pgx.ErrNoRows) {
		return Conversation{}, Message{}, fmt.Errorf("no such message: %w", api.ErrNotFound)
	}
	if err != nil {
		return Conversation{}, Message{}, err
	}
	c, err := lock(ctx, tx, conv)
	if err != nil {
		return c, Message{}, err
	}
	x, err := scanMessage(tx.QueryRow(ctx, "SELECT "+msgColumns+" FROM rookery.messages m WHERE m.id = $1", id))
	return c, x, err
}

// Edit changes a message's text, and tells people it newly mentions.
func (m *Messages) Edit(ctx context.Context, id [16]byte, body, by string) (Message, error) {
	var c Conversation
	var before Message
	err := dbtx.Begin(ctx, m.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if c, before, err = lockMessage(ctx, tx, id); err != nil {
			return err
		}
		switch {
		case before.Deleted:
			return fmt.Errorf("the message was deleted: %w", api.ErrPrecondition)
		case c.Archived:
			return fmt.Errorf("the conversation is archived: %w", api.ErrPrecondition)
		}
		if body, err = checkBody(body, len(before.Attachments)); err != nil {
			return err
		}
		v, err := m.record(ctx, tx, c.ID, "message", &id, by)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE rookery.messages SET body = $2, mentions = $3, edited_at = now(), version = $4 WHERE id = $1",
			id, body, Mentions(body), v)
		return err
	})
	if err != nil {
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
	var c Conversation
	err := dbtx.Begin(ctx, m.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var x Message
		var err error
		if c, x, err = lockMessage(ctx, tx, id); err != nil || x.Deleted {
			return err
		}
		v, err := m.record(ctx, tx, c.ID, "message", &id, by)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE rookery.messages SET body = '', attachments = '[]', mentions = '{}', deleted = true, version = $2
			WHERE id = $1`, id, v); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM rookery.message_reactions WHERE message = $1", id); err != nil {
			return err
		}
		if x.Thread == nil {
			return nil
		}
		if v, err = m.record(ctx, tx, c.ID, "message", x.Thread, by); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE rookery.messages SET replies = greatest(replies - 1, 0), version = $2 WHERE id = $1", *x.Thread, v)
		return err
	})
	if errors.Is(err, api.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if c.Kind == KindChannel {
		m.unindex(context.WithoutCancel(ctx), MessageURI(id))
	}
	return nil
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
	err = dbtx.Begin(ctx, m.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		c, x, err := lockMessage(ctx, tx, id)
		if err != nil {
			return err
		}
		var tag interface{ RowsAffected() int64 }
		if add {
			switch {
			case x.Deleted:
				return fmt.Errorf("the message was deleted: %w", api.ErrPrecondition)
			case c.Archived:
				return fmt.Errorf("the conversation is archived: %w", api.ErrPrecondition)
			}
			var have, same int
			if err := tx.QueryRow(ctx, `SELECT count(DISTINCT emoji), count(*) FILTER (WHERE emoji = $2)
				FROM rookery.message_reactions WHERE message = $1`, id, emoji).Scan(&have, &same); err != nil {
				return err
			}
			if same == 0 && have >= MaxReactions {
				return fmt.Errorf("a message has at most %d different reactions: %w", MaxReactions, api.ErrInvalid)
			}
			tag, err = tx.Exec(ctx, "INSERT INTO rookery.message_reactions (message, emoji, principal) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING",
				id, emoji, by)
		} else {
			tag, err = tx.Exec(ctx, "DELETE FROM rookery.message_reactions WHERE message = $1 AND emoji = $2 AND principal = $3", id, emoji, by)
		}
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		v, err := m.record(ctx, tx, c.ID, "message", &id, by)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE rookery.messages SET version = $2 WHERE id = $1", id, v)
		return err
	})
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
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultPage
	}
	limit = min(limit, MaxPage)
	var version int64
	if err := m.q(ctx).QueryRow(ctx, "SELECT version FROM rookery.conversations WHERE id = $1", q.Conversation).Scan(&version); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, 0, fmt.Errorf("no such conversation: %w", api.ErrNotFound)
		}
		return nil, false, 0, err
	}
	if q.Thread != nil {
		var conv [16]byte
		err := m.q(ctx).QueryRow(ctx, "SELECT conversation FROM rookery.messages WHERE id = $1 AND thread IS NULL", *q.Thread).Scan(&conv)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && conv != q.Conversation) {
			return nil, false, 0, fmt.Errorf("the conversation has no such thread: %w", api.ErrNotFound)
		}
		if err != nil {
			return nil, false, 0, err
		}
	}
	order := "DESC"
	if q.After > 0 {
		order = "ASC"
	}
	rows, err := m.q(ctx).Query(ctx, "SELECT "+msgColumns+` FROM rookery.messages m
		WHERE m.conversation = $1 AND (($2::uuid IS NULL AND m.thread IS NULL) OR m.thread = $2)
		  AND ($3::bigint IS NULL OR m.seq < $3) AND ($4::bigint IS NULL OR m.seq > $4)
		ORDER BY m.seq `+order+" LIMIT $5", q.Conversation, q.Thread, nullable(q.Before), nullable(q.After), limit+1)
	if err != nil {
		return nil, false, 0, err
	}
	list, err := m.many(ctx, rows)
	if err != nil {
		return nil, false, 0, err
	}
	more := len(list) > limit
	if more {
		list = list[:limit]
	}
	if order == "DESC" {
		slices.Reverse(list)
	}
	return list, more, version, nil
}

func nullable(n int64) any {
	if n <= 0 {
		return nil
	}
	return n
}

// Attached are the conversations a blob is attached to messages of, at
// most 20.
func (m *Messages) Attached(ctx context.Context, blob [16]byte) ([]Conversation, error) {
	b, err := json.Marshal([]map[string]string{{"blob": ids.Hex(blob)}})
	if err != nil {
		return nil, err
	}
	rows, err := m.q(ctx).Query(ctx, "SELECT "+convColumns+` FROM rookery.conversations c
		WHERE c.id IN (SELECT conversation FROM rookery.messages WHERE attachments @> $1::jsonb) LIMIT 20`, string(b))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Conversation{}
	for rows.Next() {
		c, err := scanConv(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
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
