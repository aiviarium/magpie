package issues

import (
	"context"
	"slices"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/plain"
)

// The kinds of notification issues send, which people can mute.
const (
	KindAssigned = "rookery.issues.assigned"
	KindMention  = "rookery.issues.mention"
	KindState    = "rookery.issues.state"
	KindComment  = "rookery.issues.comment"
)

// tell sends a notification about an issue to each person who may still
// view it, other than who caused it.
func (s *Issues) tell(ctx context.Context, i Issue, kind, by, title, body string, to []string, data api.Values) {
	if data == nil {
		data = api.Values{}
	}
	data["issue"] = i.URI()
	data["key"] = i.Key()
	acc := s.o.Platform.Access()
	sent := []string{}
	for _, p := range to {
		if p == by || slices.Contains(sent, p) {
			continue
		}
		sent = append(sent, p)
		if l, err := acc.Level(ctx, p, i.URI()); err != nil || l < api.LevelView {
			continue
		}
		if _, err := s.o.Platform.Notify().Send(ctx, api.Notification{To: p, Kind: kind, Title: title, Body: body, Link: i.URI(),
			From: by, Data: data}); err != nil {
			s.log.Warn("cannot tell a person of an issue", "issue", i.URI(), "to", p, "kind", kind, "err", err)
		}
	}
}

// name is what a notification calls a person: their name, else their
// principal.
func (s *Issues) name(ctx context.Context, principal string) string {
	if u, err := s.o.Platform.Users().GetByPrincipal(ctx, principal); err == nil && u.Name != "" {
		return u.Name
	}
	return principal
}

func (s *Issues) tellAssigned(ctx context.Context, i Issue, by string, people []string) {
	if len(people) == 0 {
		return
	}
	s.tell(ctx, i, KindAssigned, by, s.name(ctx, by)+" assigned you "+i.Key(), i.Title, people, nil)
}

func (s *Issues) tellState(ctx context.Context, i Issue, by string, states []State) {
	name := i.State
	if st, ok := stateIn(states, i.State); ok {
		name = st.Name
	}
	s.tell(ctx, i, KindState, by, i.Key()+" moved to "+name, i.Title, i.Subscribers, api.Values{"state": i.State})
}

func (s *Issues) tellMentioned(ctx context.Context, i Issue, c Comment, people []string) {
	s.tell(ctx, i, KindMention, c.CreatedBy, s.name(ctx, c.CreatedBy)+" mentioned you on "+i.Key(), plain.FromMarkdown(c.Body), people,
		api.Values{"comment": uuidText(c.ID)})
}

// tellComment tells those it mentions that they were, and the other
// subscribers that there is a comment.
func (s *Issues) tellComment(ctx context.Context, i Issue, c Comment, mentioned []string) {
	s.tellMentioned(ctx, i, c, mentioned)
	var rest []string
	for _, p := range i.Subscribers {
		if !slices.Contains(mentioned, p) {
			rest = append(rest, p)
		}
	}
	s.tell(ctx, i, KindComment, c.CreatedBy, s.name(ctx, c.CreatedBy)+" commented on "+i.Key(), plain.FromMarkdown(c.Body), rest,
		api.Values{"comment": uuidText(c.ID)})
}
