// Package messages keeps the conversations people write in
// (rookery.messages): channels of spaces, and direct and group
// conversations, with threads, reactions, read state, a log of changes
// that watches follow, and retention.
//
// A channel's access is its space's. Its resource conversation://<32 hex>
// sits in the space, and each message's message://<32 hex> sits in the
// channel, so both show in search for whoever may view the space. A direct
// or group conversation belongs to its members alone, whatever grants a
// principal holds: Level answers from its members, and neither it nor its
// messages are entities, so no one else's search finds them.
//
// The caller (the facet) checks the actor's level with Level; this package
// keeps the records and their side effects in step: the change log, the
// entities, and the notifications.
package messages

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/entities"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/ids"
	"github.com/aiviarium/rookery/platform/settings"
)

// The URI schemes of conversations and messages.
const (
	ConversationScheme = "conversation"
	MessageScheme      = "message"
)

// ConversationURI is a conversation's resource and entity URI.
func ConversationURI(id [16]byte) string { return ConversationScheme + "://" + ids.Hex(id) }

// MessageURI is a message's resource and entity URI.
func MessageURI(id [16]byte) string { return MessageScheme + "://" + ids.Hex(id) }

// SpaceURI is a space's resource.
func SpaceURI(id [16]byte) string { return "space://" + ids.Hex(id) }

// The kinds of conversation.
const (
	KindChannel = "channel"
	KindDirect  = "direct"
	KindGroup   = "group"
)

// Limits.
const (
	MaxName        = 80
	MaxTopic       = 1000
	MaxBody        = 40000
	MaxAttachments = 10
	// MaxMembers is the most people a group holds, its maker included.
	MaxMembers  = 50
	MaxMentions = 50
	MaxEmoji    = 64
	// MaxReactions is the most different reactions a message has.
	MaxReactions = 50
	MaxWatch     = 50
	DefaultPage  = 50
	MaxPage      = 200
	// MaxList is the most conversations List answers.
	MaxList = 500
)

// Signals tells of changes by key, as the store's listener hears them.
type Signals interface {
	Signal(ctx context.Context, key string) <-chan struct{}
}

// Changes tells of changes to what a person may see.
type Changes interface {
	// Subscribe returns a channel that receives a value, coalesced, after
	// each change, until ctx ends.
	Subscribe(ctx context.Context) <-chan struct{}
}

// Options configure New.
type Options struct {
	Pool     *pgxpool.Pool
	Platform api.Facilities
	// Settings resolves retention; nil keeps every message.
	Settings *settings.Settings
	// Entities indexes channels and their messages; nil leaves them out
	// of search.
	Entities *entities.Entities
	// Signals wakes watches; nil polls.
	Signals Signals
	// Changes wakes inbox streams when access changes; when nil and
	// Platform has Subscribe, that is used.
	Changes Changes
	// Poll is how often a watch looks for changes without a signal
	// (default 2 s; 200 ms without Signals).
	Poll time.Duration
	// PruneEvery is how often Run applies retention (default an hour).
	PruneEvery time.Duration
	Log        *slog.Logger
}

// Messages are the conversations on Postgres.
type Messages struct {
	o     Options
	log   *slog.Logger
	inbox inboxHub
}

// New makes the conversations. It starts nothing; Run is their
// background work.
func New(o Options) (*Messages, error) {
	if o.Pool == nil || o.Platform == nil {
		return nil, errors.New("messages: a pool and the facilities are required")
	}
	log := o.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Messages{o: o, log: log}, nil
}

func (m *Messages) q(ctx context.Context) dbtx.Querier { return dbtx.On(ctx, m.o.Pool) }

// Conversation is a conversation's record.
type Conversation struct {
	ID        [16]byte
	Kind      string
	Space     *[16]byte
	Name      string
	Topic     string
	Members   []string // in the order they joined; none for a channel
	Archived  bool
	CreatedAt time.Time
	CreatedBy string
	LastSeq   int64
	LastAt    *time.Time
	Version   int64
}

// URI is the conversation's URI.
func (c Conversation) URI() string { return ConversationURI(c.ID) }

// Member reports whether a principal is in a direct or group conversation.
func (c Conversation) Member(principal string) bool { return slices.Contains(c.Members, principal) }

const convColumns = `c.id, c.kind, c.space_id, c.name, c.topic, c.archived, c.created_at, c.created_by, c.last_seq, c.last_at, c.version,
	coalesce((SELECT array_agg(principal ORDER BY joined_at, principal) FROM rookery.conversation_members WHERE conversation = c.id), '{}')`

func scanConv(row pgx.Row) (Conversation, error) {
	var c Conversation
	err := row.Scan(&c.ID, &c.Kind, &c.Space, &c.Name, &c.Topic, &c.Archived, &c.CreatedAt, &c.CreatedBy, &c.LastSeq, &c.LastAt,
		&c.Version, &c.Members)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, fmt.Errorf("no such conversation: %w", api.ErrNotFound)
	}
	return c, err
}

// Get is a conversation.
func (m *Messages) Get(ctx context.Context, id [16]byte) (Conversation, error) {
	return scanConv(m.q(ctx).QueryRow(ctx, "SELECT "+convColumns+" FROM rookery.conversations c WHERE c.id = $1", id))
}

func (m *Messages) getMany(ctx context.Context, idl [][16]byte) (map[[16]byte]Conversation, error) {
	out := make(map[[16]byte]Conversation, len(idl))
	if len(idl) == 0 {
		return out, nil
	}
	rows, err := m.q(ctx).Query(ctx, "SELECT "+convColumns+" FROM rookery.conversations c WHERE c.id = ANY ($1)", idl)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		c, err := scanConv(rows)
		if err != nil {
			return nil, err
		}
		out[c.ID] = c
	}
	return out, rows.Err()
}

// Level is a principal's level on a conversation: on a channel, theirs on
// its space; on a direct or group conversation, use for its members,
// manage for who made a group, and none for anyone else.
func (m *Messages) Level(ctx context.Context, principal string, c Conversation) (api.Level, error) {
	if c.Kind == KindChannel {
		return m.o.Platform.Access().Level(ctx, principal, SpaceURI(*c.Space))
	}
	switch {
	case !c.Member(principal):
		return api.LevelNone, nil
	case c.Kind == KindGroup && c.CreatedBy == principal:
		return api.LevelManage, nil
	}
	return api.LevelUse, nil
}

// lock takes a conversation's row lock, which every change holds so that
// the change log's order in a conversation is the order of commits.
func lock(ctx context.Context, tx pgx.Tx, id [16]byte) (Conversation, error) {
	return scanConv(tx.QueryRow(ctx, "SELECT "+convColumns+" FROM rookery.conversations c WHERE c.id = $1 FOR UPDATE OF c", id))
}

// SignalKey is the store's signal of a change.
const SignalKey = "messages"

// record records a change in a conversation whose lock tx holds, and makes it
// the conversation's version. It answers the change's seq.
func (m *Messages) record(ctx context.Context, tx pgx.Tx, conv [16]byte, kind string, msg *[16]byte, principal string) (int64, error) {
	var v int64
	if err := tx.QueryRow(ctx, "SELECT nextval('rookery.message_change_seq')").Scan(&v); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO rookery.message_changes (conversation, seq, kind, message, principal)
		VALUES ($1, $2, $3, $4, nullif($5, ''))`, conv, v, kind, msg, principal); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, "UPDATE rookery.conversations SET version = $2 WHERE id = $1", conv, v); err != nil {
		return 0, err
	}
	_, err := tx.Exec(ctx, "SELECT pg_notify('rookery_signals', $1)", SignalKey)
	return v, err
}

func isUnique(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

func checkText(what, s string, limit int) (string, error) {
	s = strings.TrimSpace(s)
	switch {
	case !utf8.ValidString(s):
		return "", fmt.Errorf("the %s is not UTF-8: %w", what, api.ErrInvalid)
	case utf8.RuneCountInString(s) > limit:
		return "", fmt.Errorf("the %s is longer than %d characters: %w", what, limit, api.ErrInvalid)
	case strings.ContainsAny(s, "\n\r") && what == "name":
		return "", fmt.Errorf("a name is one line: %w", api.ErrInvalid)
	}
	return s, nil
}

// ---- channels

// CreateChannel makes a channel in a space.
func (m *Messages) CreateChannel(ctx context.Context, space [16]byte, name, topic, by string) (Conversation, error) {
	name, err := checkText("name", strings.TrimPrefix(strings.TrimSpace(name), "#"), MaxName)
	if err != nil {
		return Conversation{}, err
	}
	if name == "" {
		return Conversation{}, fmt.Errorf("a channel has a name: %w", api.ErrInvalid)
	}
	if topic, err = checkText("topic", topic, MaxTopic); err != nil {
		return Conversation{}, err
	}
	var archived bool
	err = m.q(ctx).QueryRow(ctx, "SELECT archived FROM rookery.spaces WHERE id = $1", space).Scan(&archived)
	if errors.Is(err, pgx.ErrNoRows) {
		return Conversation{}, fmt.Errorf("no such space: %w", api.ErrNotFound)
	}
	if err != nil {
		return Conversation{}, err
	}
	if archived {
		return Conversation{}, fmt.Errorf("the space is archived: %w", api.ErrPrecondition)
	}
	id := ids.New()
	err = dbtx.Begin(ctx, m.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO rookery.conversations (id, kind, space_id, name, topic, created_by)
			VALUES ($1, 'channel', $2, $3, $4, $5)`, id, space, name, topic, by); err != nil {
			if isUnique(err) {
				return fmt.Errorf("the space has a channel named %q: %w", name, api.ErrExists)
			}
			return err
		}
		_, err := m.record(ctx, tx, id, "conversation", nil, "")
		return err
	})
	if err != nil {
		return Conversation{}, err
	}
	c, err := m.Get(ctx, id)
	if err != nil {
		return Conversation{}, err
	}
	m.indexConversation(ctx, c)
	return c, nil
}

// ChannelSpaces are the spaces that have channels.
func (m *Messages) ChannelSpaces(ctx context.Context) ([][16]byte, error) {
	rows, err := m.q(ctx).Query(ctx, "SELECT DISTINCT space_id FROM rookery.conversations WHERE kind = 'channel' ORDER BY space_id")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[[16]byte])
}

// ---- direct and group conversations

// person checks that a principal is someone who signs in and is not
// disabled.
func (m *Messages) person(ctx context.Context, principal string) error {
	if !strings.HasPrefix(principal, "user:") {
		return fmt.Errorf("%s is not a person: %w", principal, api.ErrInvalid)
	}
	u, err := m.o.Platform.Users().GetByPrincipal(ctx, principal)
	if errors.Is(err, api.ErrNotFound) || (err == nil && u.Disabled) {
		return fmt.Errorf("no such person as %s: %w", principal, api.ErrNotFound)
	}
	return err
}

func unique(people []string) []string {
	out := make([]string, 0, len(people))
	for _, p := range people {
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// Open is the direct or group conversation of by and others, made if it is
// new. No others is one's own; one is a direct conversation; more are a
// group. With a name, it is always a new group.
func (m *Messages) Open(ctx context.Context, by string, others []string, name string) (Conversation, error) {
	people := unique(append([]string{by}, others...))
	if len(people) > MaxMembers {
		return Conversation{}, fmt.Errorf("a group holds at most %d people: %w", MaxMembers, api.ErrInvalid)
	}
	for _, p := range people[1:] {
		if err := m.person(ctx, p); err != nil {
			return Conversation{}, err
		}
	}
	name, err := checkText("name", name, MaxName)
	if err != nil {
		return Conversation{}, err
	}
	kind := KindDirect
	if name != "" || len(people) > 2 {
		kind = KindGroup
	}
	if kind == KindGroup && len(people) < 2 {
		return Conversation{}, fmt.Errorf("a group has someone besides its maker: %w", api.ErrInvalid)
	}
	sorted := slices.Sorted(slices.Values(people))
	key := strings.Join(sorted, " ")
	var id [16]byte
	err = dbtx.Begin(ctx, m.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('rookery.messages.open:' || $1, 0))", key); err != nil {
			return err
		}
		var pair any
		switch {
		case kind == KindDirect:
			pair = key
			err := tx.QueryRow(ctx, "SELECT id FROM rookery.conversations WHERE pair = $1", key).Scan(&id)
			if err == nil {
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		case name == "":
			// The unnamed group of exactly these people.
			err := tx.QueryRow(ctx, `SELECT c.id FROM rookery.conversations c
				WHERE c.kind = 'group' AND c.name = '' AND NOT c.archived
				  AND c.id IN (SELECT conversation FROM rookery.conversation_members WHERE principal = $1)
				  AND (SELECT array_agg(principal ORDER BY principal COLLATE "C") FROM rookery.conversation_members WHERE conversation = c.id) = $2::text[]
				ORDER BY c.created_at LIMIT 1`, by, sorted).Scan(&id)
			if err == nil {
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		id = ids.New()
		if _, err := tx.Exec(ctx, `INSERT INTO rookery.conversations (id, kind, name, pair, created_by) VALUES ($1, $2, $3, $4, $5)`,
			id, kind, name, pair, by); err != nil {
			return err
		}
		if err := addMembers(ctx, tx, id, people); err != nil {
			return err
		}
		_, err := m.record(ctx, tx, id, "conversation", nil, "")
		return err
	})
	if err != nil {
		return Conversation{}, err
	}
	return m.Get(ctx, id)
}

func addMembers(ctx context.Context, tx pgx.Tx, id [16]byte, people []string) error {
	// One at a time, so joined_at keeps their order.
	for _, p := range people {
		if _, err := tx.Exec(ctx, `INSERT INTO rookery.conversation_members (conversation, principal, joined_at)
			VALUES ($1, $2, clock_timestamp()) ON CONFLICT DO NOTHING`, id, p); err != nil {
			return err
		}
	}
	return nil
}

// ---- listing

// Filter selects conversations.
type Filter struct {
	// Spaces are the spaces whose channels to list.
	Spaces [][16]byte
	// Member lists the direct and group conversations of this principal;
	// "" lists none.
	Member string
	// Kinds are the kinds to list; empty is all.
	Kinds    []string
	Archived bool
}

// List are the conversations f selects, the latest message first.
func (m *Messages) List(ctx context.Context, f Filter) ([]Conversation, error) {
	kinds := f.Kinds
	if kinds == nil {
		kinds = []string{}
	}
	spaces := f.Spaces
	if spaces == nil {
		spaces = [][16]byte{}
	}
	rows, err := m.q(ctx).Query(ctx, "SELECT "+convColumns+` FROM rookery.conversations c
		WHERE ((c.kind = 'channel' AND c.space_id = ANY ($1))
		    OR (c.kind <> 'channel' AND c.id IN (SELECT conversation FROM rookery.conversation_members WHERE principal = $2)))
		  AND (cardinality($3::text[]) = 0 OR c.kind = ANY ($3))
		  AND ($4 OR NOT c.archived)
		ORDER BY coalesce(c.last_at, c.created_at) DESC, c.id LIMIT $5`, spaces, f.Member, kinds, f.Archived, MaxList)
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

// Seen is how far a person has read a conversation.
type Seen struct {
	ReadSeq int64
	// Unread are the messages outside threads after ReadSeq, by others.
	Unread int64
	// Mentions are the messages after ReadSeq, by others, that mention
	// them.
	Mentions int64
}

// Seen answers how far a principal has read each of convs.
func (m *Messages) Seen(ctx context.Context, principal string, convs [][16]byte) (map[[16]byte]Seen, error) {
	out := make(map[[16]byte]Seen, len(convs))
	if len(convs) == 0 {
		return out, nil
	}
	me := ""
	if u, err := m.o.Platform.Users().GetByPrincipal(ctx, principal); err == nil {
		me = "user://" + ids.Hex(u.ID)
	}
	rows, err := m.q(ctx).Query(ctx, `SELECT c.id, coalesce(r.read_seq, 0),
		  (SELECT count(*) FROM rookery.messages x WHERE x.conversation = c.id AND x.seq > coalesce(r.read_seq, 0)
		     AND x.thread IS NULL AND NOT x.deleted AND x.author <> $1),
		  (SELECT count(*) FROM rookery.messages x WHERE x.conversation = c.id AND x.seq > coalesce(r.read_seq, 0)
		     AND NOT x.deleted AND x.author <> $1 AND $2 <> '' AND $2 = ANY (x.mentions))
		FROM rookery.conversations c LEFT JOIN rookery.message_reads r ON r.conversation = c.id AND r.principal = $1
		WHERE c.id = ANY ($3)`, principal, me, convs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id [16]byte
		var s Seen
		if err := rows.Scan(&id, &s.ReadSeq, &s.Unread, &s.Mentions); err != nil {
			return nil, err
		}
		out[id] = s
	}
	return out, rows.Err()
}

// ---- changing

// Change is what Update changes; nil leaves a field.
type Change struct {
	Name, Topic *string
	Archived    *bool
}

// Update changes a conversation's name, topic or archived state.
func (m *Messages) Update(ctx context.Context, id [16]byte, ch Change, by string) (Conversation, error) {
	err := dbtx.Begin(ctx, m.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		c, err := lock(ctx, tx, id)
		if err != nil {
			return err
		}
		if ch.Name != nil {
			name, err := checkText("name", strings.TrimPrefix(strings.TrimSpace(*ch.Name), "#"), MaxName)
			if err != nil {
				return err
			}
			switch {
			case c.Kind == KindDirect:
				return fmt.Errorf("a direct conversation has no name: %w", api.ErrInvalid)
			case c.Kind == KindChannel && name == "":
				return fmt.Errorf("a channel has a name: %w", api.ErrInvalid)
			}
			c.Name = name
		}
		if ch.Topic != nil {
			if c.Topic, err = checkText("topic", *ch.Topic, MaxTopic); err != nil {
				return err
			}
		}
		if ch.Archived != nil {
			c.Archived = *ch.Archived
		}
		if _, err := tx.Exec(ctx, "UPDATE rookery.conversations SET name = $2, topic = $3, archived = $4 WHERE id = $1",
			id, c.Name, c.Topic, c.Archived); err != nil {
			if isUnique(err) {
				return fmt.Errorf("the space has a channel named %q: %w", c.Name, api.ErrExists)
			}
			return err
		}
		_, err = m.record(ctx, tx, id, "conversation", nil, by)
		return err
	})
	if err != nil {
		return Conversation{}, err
	}
	c, err := m.Get(ctx, id)
	if err != nil {
		return Conversation{}, err
	}
	m.indexConversation(ctx, c)
	return c, nil
}

// AddMembers adds people to a group.
func (m *Messages) AddMembers(ctx context.Context, id [16]byte, people []string, by string) (Conversation, error) {
	people = unique(people)
	for _, p := range people {
		if err := m.person(ctx, p); err != nil {
			return Conversation{}, err
		}
	}
	err := dbtx.Begin(ctx, m.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		c, err := lock(ctx, tx, id)
		if err != nil {
			return err
		}
		if c.Kind != KindGroup {
			return fmt.Errorf("only a group takes more people; open a group with them: %w", api.ErrPrecondition)
		}
		if len(unique(append(c.Members, people...))) > MaxMembers {
			return fmt.Errorf("a group holds at most %d people: %w", MaxMembers, api.ErrInvalid)
		}
		if err := addMembers(ctx, tx, id, people); err != nil {
			return err
		}
		_, err = m.record(ctx, tx, id, "conversation", nil, by)
		return err
	})
	if err != nil {
		return Conversation{}, err
	}
	return m.Get(ctx, id)
}

// RemoveMembers takes people out of a group.
func (m *Messages) RemoveMembers(ctx context.Context, id [16]byte, people []string, by string) (Conversation, error) {
	err := dbtx.Begin(ctx, m.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		c, err := lock(ctx, tx, id)
		if err != nil {
			return err
		}
		if c.Kind != KindGroup {
			return fmt.Errorf("only a group's people change: %w", api.ErrPrecondition)
		}
		if _, err := tx.Exec(ctx, "DELETE FROM rookery.conversation_members WHERE conversation = $1 AND principal = ANY ($2)", id, people); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM rookery.message_reads WHERE conversation = $1 AND principal = ANY ($2)", id, people); err != nil {
			return err
		}
		_, err = m.record(ctx, tx, id, "conversation", nil, by)
		return err
	})
	if err != nil {
		return Conversation{}, err
	}
	return m.Get(ctx, id)
}

// MarkRead records that a principal has read a conversation up to seq. It
// only moves forward, and never past the last message.
func (m *Messages) MarkRead(ctx context.Context, id [16]byte, principal string, seq int64) error {
	return dbtx.Begin(ctx, m.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		c, err := lock(ctx, tx, id)
		if err != nil {
			return err
		}
		seq = min(seq, c.LastSeq)
		tag, err := tx.Exec(ctx, `INSERT INTO rookery.message_reads (conversation, principal, read_seq) VALUES ($1, $2, $3)
			ON CONFLICT (conversation, principal) DO UPDATE SET read_seq = EXCLUDED.read_seq
			WHERE rookery.message_reads.read_seq < EXCLUDED.read_seq`, id, principal, seq)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		_, err = m.record(ctx, tx, id, "read", nil, principal)
		return err
	})
}

// Delete deletes a conversation with its messages.
func (m *Messages) Delete(ctx context.Context, id [16]byte) error {
	var msgs [][16]byte
	var channel bool
	err := dbtx.Begin(ctx, m.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		c, err := lock(ctx, tx, id)
		if err != nil {
			return err
		}
		channel = c.Kind == KindChannel
		if channel {
			rows, err := tx.Query(ctx, "SELECT id FROM rookery.messages WHERE conversation = $1", id)
			if err != nil {
				return err
			}
			if msgs, err = pgx.CollectRows(rows, pgx.RowTo[[16]byte]); err != nil {
				return err
			}
		}
		// The change wakes watches, which then find it gone.
		if _, err := m.record(ctx, tx, id, "conversation", nil, ""); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "DELETE FROM rookery.conversations WHERE id = $1", id)
		return err
	})
	if errors.Is(err, api.ErrNotFound) {
		return nil
	}
	if err != nil || !channel {
		return err
	}
	ctx = context.WithoutCancel(ctx)
	for _, msg := range msgs {
		m.unindex(ctx, MessageURI(msg))
	}
	m.unindex(ctx, ConversationURI(id))
	return nil
}

// ---- the index

func (m *Messages) indexConversation(ctx context.Context, c Conversation) {
	if m.o.Entities == nil || c.Kind != KindChannel {
		return
	}
	if _, err := m.o.Entities.Register(context.WithoutCancel(ctx), "", entities.Record{URI: c.URI(), Title: "#" + c.Name,
		Subtitle: c.Topic, Icon: "hash", Space: c.Space, SearchText: c.Topic}); err != nil {
		m.log.Warn("cannot index a channel", "conversation", c.URI(), "err", err)
	}
}

func (m *Messages) unindex(ctx context.Context, uri string) {
	if m.o.Entities == nil {
		return
	}
	if _, err := m.o.Entities.Remove(ctx, "", uri); err != nil {
		m.log.Warn("cannot take a message out of the index", "uri", uri, "err", err)
	}
}
