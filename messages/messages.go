// Package messages keeps the conversations people write in
// (magpie.messages): channels of spaces, and direct and group
// conversations, with threads, reactions, read state, a log of changes
// that watches follow, and retention.
//
// It is an app on Magpie's collections: conversations, members, messages,
// reactions and reads, and a changes log. The collections are admin, so
// only this app's facet reaches them; the app acts as Magpie's own trusted
// work and keeps its own rule for who may see what: a channel is its
// space's, a direct or group conversation its members' alone.
//
// A channel's resource conversation://<32 hex> sits in the space, and each
// message's message://<32 hex> sits in the channel, so both show in search
// for whoever may view the space. A direct or group conversation belongs to
// its members alone, whatever grants a principal holds: Level answers from
// its members, and neither it nor its messages are entities, so no one
// else's search finds them.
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

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/data"
	"github.com/aiviarium/magpie/entities"
	"github.com/aiviarium/magpie/internal/ids"
	"github.com/aiviarium/magpie/settings"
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

// The signals the app wakes on: a write to its changes log, and a change
// to grants.
const (
	signalChanges = "data:" + App + "/changes"
	signalAccess  = "access"
)

// Options configure New.
type Options struct {
	Data     data.Storage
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

// Messages are the conversations on Magpie's collections.
type Messages struct {
	o     Options
	log   *slog.Logger
	inbox inboxHub
}

// New makes the conversations and declares the app's collections. It
// starts nothing; Run is their background work.
func New(o Options) (*Messages, error) {
	if o.Data == nil || o.Platform == nil {
		return nil, errors.New("messages: the data and the platform are required")
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if err := o.Data.Install(context.Background(), App, Declarations); err != nil {
		return nil, err
	}
	return &Messages{o: o, log: o.Log}, nil
}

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

// Get is a conversation.
func (m *Messages) Get(ctx context.Context, id [16]byte) (Conversation, error) {
	return m.getConversation(ctx, id)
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

// channelNameFree refuses a channel name another channel of the space has,
// whatever its case.
func (m *Messages) channelNameFree(ctx context.Context, space [16]byte, name string, not [16]byte) error {
	dup := false
	err := m.all(ctx, data.Query{Collection: conversationsRef,
		Where: map[string]any{"kind": KindChannel, "space": spaceHex(space)}}, func(r data.Row) error {
		if r.ID != not && strings.EqualFold(str(r.Values["name"]), name) {
			dup = true
			return errStop
		}
		return nil
	})
	if errors.Is(err, errStop) || dup {
		return fmt.Errorf("the space has a channel named %q: %w", name, api.ErrExists)
	}
	return err
}

var errStop = errors.New("stop")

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
	sp, err := m.o.Data.Space(ctx, actor, data.SpaceRef{ID: &space})
	if err != nil {
		return Conversation{}, err
	}
	if sp.Archived {
		return Conversation{}, fmt.Errorf("the space is archived: %w", api.ErrPrecondition)
	}
	if err := m.channelNameFree(ctx, space, name, [16]byte{}); err != nil {
		return Conversation{}, err
	}
	now := time.Now()
	r, err := m.o.Data.Insert(ctx, actor, data.Insert{Collection: conversationsRef, Values: api.Values{
		"kind": KindChannel, "space": spaceHex(space), "name": name, "topic": topic, "madeBy": by, "lastAt": now}}, "")
	if err != nil {
		return Conversation{}, err
	}
	cr := changeRow(r.ID, ChangeConversation, nil, "")
	if _, err := m.o.Data.Batch(ctx, actor, []data.Op{
		{Insert: &data.Insert{Collection: readsRef, Values: api.Values{"conversation": conversationURI(r.ID), "principal": by}}},
		{Insert: &cr},
	}, ""); err != nil {
		return Conversation{}, err
	}
	c, err := m.getConversation(ctx, r.ID)
	if err != nil {
		return Conversation{}, err
	}
	m.indexConversation(ctx, c)
	return c, nil
}

// ChannelSpaces are the spaces that have channels.
func (m *Messages) ChannelSpaces(ctx context.Context) ([][16]byte, error) {
	out := [][16]byte{}
	seen := map[[16]byte]bool{}
	err := m.all(ctx, data.Query{Collection: conversationsRef, Where: map[string]any{"kind": KindChannel}}, func(r data.Row) error {
		id, ok := ids.Parse(str(r.Values["space"]))
		if ok && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
		return nil
	})
	return out, err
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
	if kind == KindDirect {
		id, err = m.findConv(ctx, "pair", key)
	} else if name == "" {
		id, err = m.findConv(ctx, "membersKey", key)
	}
	if err != nil {
		return Conversation{}, err
	}
	if id == ([16]byte{}) {
		vals := api.Values{"kind": kind, "name": name, "madeBy": by, "lastAt": time.Now()}
		if kind == KindDirect {
			vals["pair"] = key
		} else if name == "" {
			vals["membersKey"] = key
		}
		r, err := m.o.Data.Insert(ctx, actor, data.Insert{Collection: conversationsRef, Values: vals}, "")
		if errors.Is(err, api.ErrExists) {
			// Another caller made it meanwhile.
			if kind == KindDirect {
				id, err = m.findConv(ctx, "pair", key)
			} else if name == "" {
				id, err = m.findConv(ctx, "membersKey", key)
			}
			if err != nil || id == ([16]byte{}) {
				return Conversation{}, err
			}
		} else if err != nil {
			return Conversation{}, err
		} else {
			id = r.ID
			ops := make([]data.Op, 0, len(people)+1)
			for _, p := range people {
				in := data.Insert{Collection: membersRef, Values: api.Values{"conversation": conversationURI(id), "principal": p, "joinedAt": time.Now()}}
				ops = append(ops, data.Op{Insert: &in})
				rd := data.Insert{Collection: readsRef, Values: api.Values{"conversation": conversationURI(id), "principal": p}}
				ops = append(ops, data.Op{Insert: &rd})
			}
			cr := changeRow(id, ChangeConversation, nil, "")
			ops = append(ops, data.Op{Insert: &cr})
			if _, err := m.o.Data.Batch(ctx, actor, ops, ""); err != nil {
				return Conversation{}, err
			}
		}
	}
	return m.getConversation(ctx, id)
}

// findConv answers the id of one conversation with a field equal to v, or
// the zero id.
func (m *Messages) findConv(ctx context.Context, field, v string) ([16]byte, error) {
	p, err := m.o.Data.Find(ctx, actor, data.Query{Collection: conversationsRef, Where: map[string]any{field: v}, Limit: 1})
	if err != nil || len(p.Rows) == 0 {
		return [16]byte{}, err
	}
	return p.Rows[0].ID, nil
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
	spaces := make([]any, len(f.Spaces))
	for i, id := range f.Spaces {
		spaces[i] = spaceHex(id)
	}
	channels := map[string]any{"kind": KindChannel, "space": map[string]any{"in": spaces}}
	memberIDs := []any{}
	if f.Member != "" {
		var err error
		if memberIDs, err = m.memberConvs(ctx, f.Member); err != nil {
			return nil, err
		}
	}
	private := map[string]any{"kind": map[string]any{"in": []any{KindDirect, KindGroup}}, "id": map[string]any{"in": memberIDs}}
	where := map[string]any{"or": []any{channels, private}}
	if len(f.Kinds) > 0 {
		kinds := make([]any, len(f.Kinds))
		for i, k := range f.Kinds {
			kinds[i] = k
		}
		where["kind"] = map[string]any{"in": kinds}
	}
	if !f.Archived {
		where["archived"] = false
	}
	p, err := m.o.Data.Find(ctx, actor, data.Query{Collection: conversationsRef, Where: where,
		OrderBy: []data.Order{{Field: "lastAt", Descending: true}, {Field: "createdAt", Descending: true}}, Limit: MaxList})
	if err != nil {
		return nil, err
	}
	out, ids := make([]Conversation, len(p.Rows)), make([][16]byte, len(p.Rows))
	for i, r := range p.Rows {
		out[i], ids[i] = conversationOf(r), r.ID
	}
	ms, err := m.membersOf(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Members = ms[out[i].ID]
		if out[i].Members == nil {
			out[i].Members = []string{}
		}
	}
	return out, nil
}

// memberConvs are the conversations a principal is a member of.
func (m *Messages) memberConvs(ctx context.Context, principal string) ([]any, error) {
	out := []any{}
	seen := map[[16]byte]bool{}
	err := m.all(ctx, data.Query{Collection: membersRef, Where: map[string]any{"principal": principal}}, func(r data.Row) error {
		id := convID(r.Values["conversation"])
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
		return nil
	})
	return out, err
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
	uris := make([]any, len(convs))
	for i, id := range convs {
		uris[i] = conversationURI(id)
		out[id] = Seen{}
	}
	read := map[[16]byte]bool{}
	err := m.all(ctx, data.Query{Collection: readsRef, Where: map[string]any{"conversation": map[string]any{"in": uris}, "principal": principal}},
		func(r data.Row) error {
			id := convID(r.Values["conversation"])
			s := out[id]
			s.ReadSeq, _ = r.Values["readSeq"].(int64)
			out[id], read[id] = s, true
			return nil
		})
	if err != nil {
		return nil, err
	}
	var have, missing []any
	for _, id := range convs {
		if read[id] {
			have = append(have, conversationURI(id))
		} else {
			missing = append(missing, conversationURI(id))
		}
	}
	base := func(list []any) map[string]any {
		return map[string]any{"conversation": map[string]any{"in": list}, "author": map[string]any{"ne": principal},
			"deleted": false, "thread": map[string]any{"eq": nil}}
	}
	counts := func(list []any, join *data.Join) error {
		if len(list) == 0 {
			return nil
		}
		g, err := m.o.Data.Aggregate(ctx, actor, data.Aggregate{Collection: messagesRef, Where: base(list), Join: join,
			GroupBy: []string{"conversation"}, Measures: []data.Measure{{Op: "count", As: "n"}}})
		if err != nil {
			return err
		}
		for _, grp := range g {
			id := convID(grp.Group["conversation"])
			n, _ := grp.Values["n"].(int64)
			s := out[id]
			s.Unread = n
			out[id] = s
		}
		return nil
	}
	if err := counts(have, &data.Join{Collection: "reads", On: [2]string{"conversation", "conversation"},
		Where: map[string]any{"principal": principal}, Against: []data.Against{{Field: "number", Op: "gt", Joined: "readSeq"}}}); err != nil {
		return nil, err
	}
	if err := counts(missing, nil); err != nil {
		return nil, err
	}
	// Mentions are counted in Go: a json field has no contains filter.
	if me := m.userURI(ctx, principal); me != "" {
		p, err := m.o.Data.Find(ctx, actor, data.Query{Collection: messagesRef,
			Where:   map[string]any{"conversation": map[string]any{"in": uris}, "author": map[string]any{"ne": principal}, "deleted": false},
			OrderBy: []data.Order{{Field: "conversation"}, {Field: "number"}}, Limit: data.MaxLimit})
		if err != nil {
			return nil, err
		}
		for _, r := range p.Rows {
			id := convID(r.Values["conversation"])
			seq, _ := r.Values["number"].(int64)
			if seq <= out[id].ReadSeq {
				continue
			}
			for _, v := range listOf(r.Values["mentions"]) {
				if v == me {
					s := out[id]
					s.Mentions++
					out[id] = s
					break
				}
			}
		}
	}
	return out, nil
}

// userURI is a person's entity URI, or "".
func (m *Messages) userURI(ctx context.Context, principal string) string {
	u, err := m.o.Platform.Users().GetByPrincipal(ctx, principal)
	if err != nil {
		return ""
	}
	return "user://" + ids.Hex(u.ID)
}

// ---- changing

// Change is what Update changes; nil leaves a field.
type Change struct {
	Name, Topic *string
	Archived    *bool
}

// Update changes a conversation's name, topic or archived state.
func (m *Messages) Update(ctx context.Context, id [16]byte, ch Change, by string) (Conversation, error) {
	c, err := m.getConversation(ctx, id)
	if err != nil {
		return Conversation{}, err
	}
	patch := api.Values{}
	if ch.Name != nil {
		name, err := checkText("name", strings.TrimPrefix(strings.TrimSpace(*ch.Name), "#"), MaxName)
		if err != nil {
			return Conversation{}, err
		}
		switch {
		case c.Kind == KindDirect:
			return Conversation{}, fmt.Errorf("a direct conversation has no name: %w", api.ErrInvalid)
		case c.Kind == KindChannel && name == "":
			return Conversation{}, fmt.Errorf("a channel has a name: %w", api.ErrInvalid)
		}
		if c.Kind == KindChannel && !strings.EqualFold(name, c.Name) {
			if err := m.channelNameFree(ctx, *c.Space, name, id); err != nil {
				return Conversation{}, err
			}
		}
		patch["name"] = name
	}
	if ch.Topic != nil {
		topic, err := checkText("topic", *ch.Topic, MaxTopic)
		if err != nil {
			return Conversation{}, err
		}
		patch["topic"] = topic
	}
	if ch.Archived != nil {
		patch["archived"] = *ch.Archived
		// An archived unnamed group no longer takes new conversations of
		// its people; the key goes until it is back.
		if c.Kind == KindGroup && c.Name == "" {
			if *ch.Archived {
				patch["membersKey"] = nil
			} else {
				key := strings.Join(slices.Sorted(slices.Values(c.Members)), " ")
				if other, err := m.findConv(ctx, "membersKey", key); err != nil {
					return Conversation{}, err
				} else if other == ([16]byte{}) {
					patch["membersKey"] = key
				}
			}
		}
	}
	up := data.Update{Collection: conversationsRef, ID: id, Patch: patch}
	cr := changeRow(id, ChangeConversation, nil, by)
	if _, err := m.o.Data.Batch(ctx, actor, []data.Op{{Update: &up}, {Insert: &cr}}, ""); err != nil {
		if errors.Is(err, api.ErrExists) {
			return Conversation{}, fmt.Errorf("the space has a channel named %q: %w", str(patch["name"]), api.ErrExists)
		}
		return Conversation{}, err
	}
	c, err = m.getConversation(ctx, id)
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
	c, err := m.getConversation(ctx, id)
	if err != nil {
		return Conversation{}, err
	}
	if c.Kind != KindGroup {
		return Conversation{}, fmt.Errorf("only a group takes more people; open a group with them: %w", api.ErrPrecondition)
	}
	if len(unique(append(slices.Clone(c.Members), people...))) > MaxMembers {
		return Conversation{}, fmt.Errorf("a group holds at most %d people: %w", MaxMembers, api.ErrInvalid)
	}
	// Reads rows the people already have stay as they are.
	have := map[string]bool{}
	err = m.all(ctx, data.Query{Collection: readsRef, Where: map[string]any{"conversation": conversationURI(id)}}, func(r data.Row) error {
		have[str(r.Values["principal"])] = true
		return nil
	})
	if err != nil {
		return Conversation{}, err
	}
	ops := []data.Op{}
	for _, p := range people {
		if slices.Contains(c.Members, p) {
			continue
		}
		in := data.Insert{Collection: membersRef, Values: api.Values{"conversation": conversationURI(id), "principal": p, "joinedAt": time.Now()}}
		ops = append(ops, data.Op{Insert: &in})
		if !have[p] {
			rd := data.Insert{Collection: readsRef, Values: api.Values{"conversation": conversationURI(id), "principal": p}}
			ops = append(ops, data.Op{Insert: &rd})
		}
	}
	cr := changeRow(id, ChangeConversation, nil, by)
	ops = append(ops, data.Op{Insert: &cr})
	if _, err := m.o.Data.Batch(ctx, actor, ops, ""); err != nil {
		return Conversation{}, err
	}
	return m.getConversation(ctx, id)
}

// RemoveMembers takes people out of a group.
func (m *Messages) RemoveMembers(ctx context.Context, id [16]byte, people []string, by string) (Conversation, error) {
	c, err := m.getConversation(ctx, id)
	if err != nil {
		return Conversation{}, err
	}
	if c.Kind != KindGroup {
		return Conversation{}, fmt.Errorf("only a group's people change: %w", api.ErrPrecondition)
	}
	want := map[string]bool{}
	for _, p := range people {
		want[p] = true
	}
	ops := []data.Op{}
	err = m.all(ctx, data.Query{Collection: membersRef, Where: map[string]any{"conversation": conversationURI(id)}}, func(r data.Row) error {
		if want[str(r.Values["principal"])] {
			op := data.Op{Delete: &data.Delete{Collection: membersRef, ID: r.ID, Purge: true}}
			ops = append(ops, op)
		}
		return nil
	})
	if err != nil {
		return Conversation{}, err
	}
	err = m.all(ctx, data.Query{Collection: readsRef, Where: map[string]any{"conversation": conversationURI(id)}}, func(r data.Row) error {
		if want[str(r.Values["principal"])] {
			op := data.Op{Delete: &data.Delete{Collection: readsRef, ID: r.ID, Purge: true}}
			ops = append(ops, op)
		}
		return nil
	})
	if err != nil {
		return Conversation{}, err
	}
	cr := changeRow(id, ChangeConversation, nil, by)
	ops = append(ops, data.Op{Insert: &cr})
	if _, err := m.o.Data.Batch(ctx, actor, ops, ""); err != nil {
		return Conversation{}, err
	}
	return m.getConversation(ctx, id)
}

// MarkRead records that a principal has read a conversation up to seq. It
// only moves forward, and never past the last message.
func (m *Messages) MarkRead(ctx context.Context, id [16]byte, principal string, seq int64) error {
	c, err := m.getConversation(ctx, id)
	if err != nil {
		return err
	}
	seq = min(seq, c.LastSeq)
	var row data.Row
	err = m.all(ctx, data.Query{Collection: readsRef, Where: map[string]any{"conversation": conversationURI(id), "principal": principal}}, func(r data.Row) error {
		row = r
		return errStop
	})
	cr := changeRow(id, ChangeRead, nil, principal)
	if errors.Is(err, errStop) || row.ID != ([16]byte{}) {
		up := data.Update{Collection: readsRef, ID: row.ID, Ops: []data.FieldOp{{Field: "readSeq", Op: "max", Value: seq}}}
		_, err := m.o.Data.Batch(ctx, actor, []data.Op{{Update: &up}, {Insert: &cr}}, "")
		return err
	}
	if err != nil {
		return err
	}
	in := data.Insert{Collection: readsRef, Values: api.Values{"conversation": conversationURI(id), "principal": principal, "readSeq": seq}}
	_, err = m.o.Data.Batch(ctx, actor, []data.Op{{Insert: &in}, {Insert: &cr}}, "")
	if errors.Is(err, api.ErrExists) {
		// Another caller made the row: raise it instead.
		var again data.Row
		e := m.all(ctx, data.Query{Collection: readsRef, Where: map[string]any{"conversation": conversationURI(id), "principal": principal}}, func(r data.Row) error {
			again = r
			return errStop
		})
		if e != nil && !errors.Is(e, errStop) {
			return e
		}
		up := data.Update{Collection: readsRef, ID: again.ID, Ops: []data.FieldOp{{Field: "readSeq", Op: "max", Value: seq}}}
		_, e = m.o.Data.Batch(ctx, actor, []data.Op{{Update: &up}, {Insert: &cr}}, "")
		return e
	}
	return err
}

// Delete deletes a conversation with its messages.
func (m *Messages) Delete(ctx context.Context, id [16]byte) error {
	c, err := m.getConversation(ctx, id)
	if err != nil {
		if errors.Is(err, api.ErrNotFound) {
			return nil
		}
		return err
	}
	var msgs [][16]byte
	if c.Kind == KindChannel {
		err = m.all(ctx, data.Query{Collection: messagesRef, Where: map[string]any{"conversation": conversationURI(id)}}, func(r data.Row) error {
			msgs = append(msgs, r.ID)
			return nil
		})
		if err != nil {
			return err
		}
	}
	del := data.Delete{Collection: conversationsRef, ID: id, Purge: true}
	cr := changeRow(id, ChangeConversation, nil, "")
	_, err = m.o.Data.Batch(ctx, actor, []data.Op{{Delete: &del}, {Insert: &cr}}, "")
	if errors.Is(err, api.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if c.Kind == KindChannel {
		for _, msg := range msgs {
			m.unindex(ctx, MessageURI(msg))
		}
		m.unindex(ctx, ConversationURI(id))
	}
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
