package messages

import (
	"context"
	"strings"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/data"
	"github.com/aiviarium/magpie/internal/ids"
	"github.com/aiviarium/magpie/internal/plain"
)

// The kinds of notification messages send, which people can mute.
const (
	TellMention = "magpie.messages.mention"
	TellDirect  = "magpie.messages.direct"
	TellReply   = "magpie.messages.reply"
)

// tell sends a notification about a message to each of to who may still
// read the conversation, other than its author and those told already.
func (m *Messages) tell(ctx context.Context, c Conversation, x Message, kind, title string, to []string, told map[string]bool) {
	data := api.Values{"conversation": c.URI(), "message": x.URI(), "kind": c.Kind}
	if x.Thread != nil {
		data["thread"] = MessageURI(*x.Thread)
	}
	body := excerpt(plain.FromMarkdown(x.Body), 280)
	if body == "" && len(x.Attachments) > 0 {
		body = x.Attachments[0].Name
	}
	for _, p := range to {
		if p == x.Author || told[p] {
			continue
		}
		told[p] = true
		if l, err := m.Level(ctx, p, c); err != nil || l < api.LevelView {
			continue
		}
		if _, err := m.o.Platform.Notify().Send(ctx, api.Notification{To: p, Kind: kind, Title: title, Body: body, Link: c.URI(),
			From: x.Author, Data: data}); err != nil {
			m.log.Warn("cannot tell a person of a message", "message", x.URI(), "to", p, "kind", kind, "err", err)
		}
	}
}

// name is what a notification calls a person: their name, else their
// principal.
func (m *Messages) name(ctx context.Context, principal string) string {
	if u, err := m.o.Platform.Users().GetByPrincipal(ctx, principal); err == nil && u.Name != "" {
		return u.Name
	}
	return principal
}

// where is how a notification names a conversation.
func where(c Conversation) string {
	switch {
	case c.Kind == KindChannel:
		return "#" + c.Name
	case c.Name != "":
		return c.Name
	case c.Kind == KindGroup:
		return "a group conversation"
	}
	return "a direct conversation"
}

// people are the enabled people that user:// URIs name.
func (m *Messages) people(ctx context.Context, uris []string) []string {
	var out []string
	for _, u := range uris {
		hex, ok := strings.CutPrefix(u, "user://")
		if !ok {
			continue
		}
		id, ok := ids.Parse(hex)
		if !ok {
			continue
		}
		p, err := m.o.Platform.Users().Get(ctx, id)
		if err != nil || p.Disabled {
			continue
		}
		out = append(out, p.Principal)
	}
	return out
}

func (m *Messages) tellMentions(ctx context.Context, c Conversation, x Message, uris []string, told map[string]bool) {
	people := m.people(ctx, uris)
	if len(people) == 0 {
		return
	}
	m.tell(ctx, c, x, TellMention, m.name(ctx, x.Author)+" mentioned you in "+where(c), people, told)
}

// tellPost tells those a new message mentions; in a direct or group
// conversation, the other members; and those in its thread.
func (m *Messages) tellPost(ctx context.Context, c Conversation, x Message) {
	told := map[string]bool{}
	m.tellMentions(ctx, c, x, x.Mentions, told)
	if c.Kind != KindChannel {
		m.tell(ctx, c, x, TellDirect, m.name(ctx, x.Author)+" wrote in "+where(c), c.Members, told)
		return
	}
	if x.Thread == nil {
		return
	}
	people := map[string]bool{}
	if root, err := m.getMessage(ctx, *x.Thread); err == nil {
		people[root.Author] = true
	}
	err := m.all(ctx, data.Query{Collection: messagesRef, Where: map[string]any{"thread": MessageURI(*x.Thread), "deleted": false}}, func(r data.Row) error {
		people[str(r.Values["author"])] = true
		return nil
	})
	if err != nil {
		m.log.Warn("cannot read a thread's people", "message", x.URI(), "err", err)
		return
	}
	in := make([]string, 0, len(people))
	for p := range people {
		in = append(in, p)
	}
	m.tell(ctx, c, x, TellReply, m.name(ctx, x.Author)+" answered a thread in "+where(c), in, told)
}
