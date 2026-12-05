package facets

import (
	"context"
	"errors"
	"slices"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/ids"
	"github.com/aiviarium/rookery/platform/messages"
)

// rookery.messages: a channel's access is its space's. View reads and
// watches it; use makes channels, posts and reacts; manage changes and
// deletes channels and deletes others' messages. A direct or group
// conversation is its members' alone, administrators included: members
// hold use, and who made a group holds manage. Only a message's author
// edits it. messages.Messages keeps the records.
type messagesFacet struct{ base }

func buildMessages(d Deps) (*node.Facet, error) {
	if d.Messages == nil {
		return nil, nil
	}
	f := &messagesFacet{newBase(d, interfaces.Messages, "rookery.messages")}
	return f.bind(interfaces.Messages, "rookery.messages", map[string]handler{
		"Conversations.createChannel":      f.createChannel,
		"Conversations.open":               f.open,
		"Conversations.conversation":       f.conversation,
		"Conversations.conversations":      f.conversations,
		"Conversations.updateConversation": f.updateConversation,
		"Conversations.addMembers":         f.addMembers,
		"Conversations.removeMembers":      f.removeMembers,
		"Conversations.markRead":           f.markRead,
		"Conversations.deleteConversation": f.deleteConversation,
		"Messages.post":                    f.post,
		"Messages.editMessage":             f.editMessage,
		"Messages.deleteMessage":           f.deleteMessage,
		"Messages.react": func(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
			return f.react(ctx, call, c, true)
		},
		"Messages.unreact": func(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
			return f.react(ctx, call, c, false)
		},
		"Messages.messages": f.messages,
		"Messages.message":  f.message,
		"Messages.watch":    f.watch,
		"Messages.inbox":    f.inbox,
	})
}

// ---- access

// conversationLevel is the caller's level on a conversation. On a channel
// it is theirs on its space; on a direct or group conversation it comes
// from the members alone.
func (b base) conversationLevel(ctx context.Context, c caller, conv messages.Conversation) (api.Level, error) {
	if conv.Kind == messages.KindChannel {
		return b.level(ctx, c, messages.SpaceURI(*conv.Space))
	}
	return b.d.Messages.Level(ctx, c.by(), conv)
}

// attachedReadable reports whether a blob is attached to a message the
// caller may read.
func (b base) attachedReadable(ctx context.Context, c caller, blob [16]byte) bool {
	if b.d.Messages == nil {
		return false
	}
	convs, err := b.d.Messages.Attached(ctx, blob)
	if err != nil {
		b.d.Log.Warn("cannot read which messages a blob is attached to", "blob", ids.Hex(blob), "err", err)
		return false
	}
	for _, conv := range convs {
		if l, err := b.conversationLevel(ctx, c, conv); err == nil && l >= api.LevelView {
			return true
		}
	}
	return false
}

// conv is a conversation the caller holds at least need on, with their
// level; one they may not read is not found.
func (f *messagesFacet) conv(ctx context.Context, c caller, id [16]byte, need api.Level) (messages.Conversation, api.Level, error) {
	conv, err := f.d.Messages.Get(ctx, id)
	if errors.Is(err, api.ErrNotFound) {
		return conv, 0, f.t.NotFound("conversation", ids.Hex(id))
	}
	if err != nil {
		return conv, 0, err
	}
	l, err := f.conversationLevel(ctx, c, conv)
	if err != nil {
		return conv, 0, err
	}
	if l < api.LevelView {
		return conv, 0, f.t.NotFound("conversation", ids.Hex(id))
	}
	if l < need {
		return conv, l, f.denied(conv.URI(), need)
	}
	return conv, l, nil
}

func (f *messagesFacet) convIn(ctx context.Context, c caller, v any, need api.Level) (messages.Conversation, api.Level, error) {
	id, ok := uuidIn(v)
	if !ok {
		return messages.Conversation{}, 0, invalid("a conversation's id is a UUID")
	}
	return f.conv(ctx, c, id, need)
}

// msg is a message, with its conversation and the caller's level on it.
func (f *messagesFacet) msg(ctx context.Context, c caller, v any, need api.Level) (messages.Message, messages.Conversation, api.Level, error) {
	id, ok := uuidIn(v)
	if !ok {
		return messages.Message{}, messages.Conversation{}, 0, invalid("a message's id is a UUID")
	}
	x, err := f.d.Messages.GetMessage(ctx, id)
	if errors.Is(err, api.ErrNotFound) {
		return x, messages.Conversation{}, 0, f.t.NotFound("message", ids.Hex(id))
	}
	if err != nil {
		return x, messages.Conversation{}, 0, err
	}
	conv, l, err := f.conv(ctx, c, x.Conversation, need)
	if err != nil && l < api.LevelView {
		return x, conv, 0, f.t.NotFound("message", ids.Hex(id))
	}
	return x, conv, l, err
}

// ---- values

func (f *messagesFacet) convOut(conv messages.Conversation, seen messages.Seen, l api.Level) value.Struct {
	members := make([]any, len(conv.Members))
	for n, p := range conv.Members {
		members[n] = p
	}
	m := map[string]any{"id": value.UUID(conv.ID), "uri": conv.URI(), "kind": f.t.Enum("ConversationKind." + conv.Kind),
		"name": conv.Name, "topic": conv.Topic, "members": members, "archived": conv.Archived, "createdAt": conv.CreatedAt,
		"createdBy": conv.CreatedBy, "lastMessageAt": optTime(conv.LastAt), "lastSeq": uint64(conv.LastSeq),
		"readSeq": uint64(seen.ReadSeq), "unread": uint64(seen.Unread), "mentions": uint64(seen.Mentions),
		"version": uint64(conv.Version), "level": f.levelOut(l)}
	if conv.Space != nil {
		m["space"] = value.UUID(*conv.Space)
	}
	return f.mustStruct("Conversation", m)
}

// out is a conversation as the caller sees it.
func (f *messagesFacet) out(ctx context.Context, c caller, conv messages.Conversation, l api.Level) (value.Struct, error) {
	seen, err := f.d.Messages.Seen(ctx, c.by(), [][16]byte{conv.ID})
	if err != nil {
		return value.Struct{}, err
	}
	return f.convOut(conv, seen[conv.ID], l), nil
}

// shownReactors is how many of those who reacted a Reaction names.
const shownReactors = 20

func (f *messagesFacet) messageOut(x messages.Message, me string) value.Struct {
	att := make([]any, len(x.Attachments))
	for n, a := range x.Attachments {
		att[n] = f.mustStruct("Attachment", map[string]any{"blob": value.UUID(a.Blob), "name": a.Name, "contentType": a.ContentType,
			"size": a.Size})
	}
	reactions := make([]any, len(x.Reactions))
	for n, r := range x.Reactions {
		by := make([]any, 0, min(len(r.By), shownReactors))
		for _, p := range r.By[:min(len(r.By), shownReactors)] {
			by = append(by, p)
		}
		reactions[n] = f.mustStruct("Reaction", map[string]any{"emoji": r.Emoji, "count": uint64(len(r.By)),
			"mine": slices.Contains(r.By, me), "by": by})
	}
	mentions := make([]any, len(x.Mentions))
	for n, u := range x.Mentions {
		mentions[n] = u
	}
	m := map[string]any{"id": value.UUID(x.ID), "uri": x.URI(), "conversation": value.UUID(x.Conversation), "seq": uint64(x.Seq),
		"author": x.Author, "body": x.Body, "attachments": att, "reactions": reactions, "mentions": mentions,
		"replies": uint64(x.Replies), "lastReplyAt": optTime(x.LastReplyAt), "createdAt": x.CreatedAt, "editedAt": optTime(x.EditedAt),
		"deleted": x.Deleted, "version": uint64(x.Version)}
	if x.Thread != nil {
		m["thread"] = value.UUID(*x.Thread)
	}
	return f.mustStruct("Message", m)
}

func optUUID(v any) (*[16]byte, error) {
	if v == nil {
		return nil, nil
	}
	id, ok := uuidIn(v)
	if !ok {
		return nil, invalid("an id is a UUID")
	}
	return &id, nil
}

func optString(m map[string]any, k string) *string {
	s, ok := m[k].(string)
	if !ok {
		return nil
	}
	return &s
}

// ---- Conversations

func (f *messagesFacet) createChannel(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "CreateChannel")
	if err != nil {
		return nil, err
	}
	space, ok := uuidIn(in["space"])
	if !ok {
		return nil, invalid("a space id is a UUID")
	}
	uri := messages.SpaceURI(space)
	l, err := f.level(ctx, c, uri)
	if err != nil {
		return nil, err
	}
	if l < api.LevelView {
		return nil, f.t.NotFound("space", ids.Hex(space))
	}
	if l < api.LevelUse {
		return nil, f.denied(uri, api.LevelUse)
	}
	conv, err := f.d.Messages.CreateChannel(ctx, space, sval.String(in, "name"), sval.String(in, "topic"), c.by())
	if err != nil {
		return nil, err
	}
	return f.out(ctx, c, conv, l)
}

func (f *messagesFacet) open(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "OpenConversation")
	if err != nil {
		return nil, err
	}
	me, err := c.person()
	if err != nil {
		return nil, err
	}
	conv, err := f.d.Messages.Open(ctx, me, strings_(sval.List(in, "members")), sval.String(in, "name"))
	if err != nil {
		return nil, err
	}
	l, err := f.conversationLevel(ctx, c, conv)
	if err != nil {
		return nil, err
	}
	return f.out(ctx, c, conv, l)
}

func (f *messagesFacet) conversation(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	conv, l, err := f.convIn(ctx, c, in, api.LevelView)
	if err != nil {
		return nil, err
	}
	return f.out(ctx, c, conv, l)
}

// viewable are the spaces with channels among want (all of them, when
// want is empty) that the caller may view.
func (f *messagesFacet) viewable(ctx context.Context, c caller, want [][16]byte) ([][16]byte, error) {
	all, err := f.d.Messages.ChannelSpaces(ctx)
	if err != nil {
		return nil, err
	}
	if len(want) > 0 {
		all = slices.DeleteFunc(all, func(id [16]byte) bool { return !slices.Contains(want, id) })
	}
	if c.admin || len(all) == 0 {
		return all, nil
	}
	uris := make([]string, len(all))
	for n, id := range all {
		uris[n] = messages.SpaceURI(id)
	}
	ok, err := f.d.Platform.Access().Filter(ctx, c.by(), uris, api.LevelView)
	if err != nil {
		return nil, err
	}
	out := make([][16]byte, 0, len(ok))
	for n, u := range uris {
		if slices.Contains(ok, u) {
			out = append(out, all[n])
		}
	}
	return out, nil
}

func (f *messagesFacet) conversations(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "ConversationQuery")
	if err != nil {
		return nil, err
	}
	q := messages.Filter{Member: c.by()}
	q.Archived, _ = in["archived"].(bool)
	for _, k := range sval.List(in, "kinds") {
		q.Kinds = append(q.Kinds, f.t.EnumName(k))
	}
	var want [][16]byte
	for _, s := range sval.List(in, "spaces") {
		id, ok := uuidIn(s)
		if !ok {
			return nil, invalid("a space id is a UUID")
		}
		want = append(want, id)
	}
	if len(want) > 0 {
		q.Member = ""
	}
	if q.Spaces, err = f.viewable(ctx, c, want); err != nil {
		return nil, err
	}
	list, err := f.d.Messages.List(ctx, q)
	if err != nil {
		return nil, err
	}
	idl := make([][16]byte, len(list))
	for n, conv := range list {
		idl[n] = conv.ID
	}
	seen, err := f.d.Messages.Seen(ctx, c.by(), idl)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(list))
	for _, conv := range list {
		l, err := f.conversationLevel(ctx, c, conv)
		if err != nil {
			return nil, err
		}
		out = append(out, f.convOut(conv, seen[conv.ID], l))
	}
	return out, nil
}

func (f *messagesFacet) updateConversation(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "UpdateConversation")
	if err != nil {
		return nil, err
	}
	conv, _, err := f.convIn(ctx, c, in["id"], api.LevelView)
	if err != nil {
		return nil, err
	}
	need := api.LevelUse
	if conv.Kind == messages.KindChannel {
		need = api.LevelManage
	}
	conv, l, err := f.conv(ctx, c, conv.ID, need)
	if err != nil {
		return nil, err
	}
	ch := messages.Change{Name: optString(in, "name"), Topic: optString(in, "topic")}
	if a, ok := in["archived"].(bool); ok {
		ch.Archived = &a
	}
	conv, err = f.d.Messages.Update(ctx, conv.ID, ch, c.by())
	if err != nil {
		return nil, err
	}
	return f.out(ctx, c, conv, l)
}

func (f *messagesFacet) members(ctx context.Context, call *session.ServerCall, c caller, add bool) (any, error) {
	in, err := f.input(call, "Members")
	if err != nil {
		return nil, err
	}
	conv, l, err := f.convIn(ctx, c, in["conversation"], api.LevelUse)
	if err != nil {
		return nil, err
	}
	people := strings_(sval.List(in, "members"))
	if add {
		conv, err = f.d.Messages.AddMembers(ctx, conv.ID, people, c.by())
	} else {
		// One leaves; who made the group takes anyone out.
		for _, p := range people {
			if p != c.by() && l < api.LevelManage {
				return nil, f.denied(conv.URI(), api.LevelManage)
			}
		}
		conv, err = f.d.Messages.RemoveMembers(ctx, conv.ID, people, c.by())
	}
	if err != nil {
		return nil, err
	}
	if l, err = f.conversationLevel(ctx, c, conv); err != nil {
		return nil, err
	}
	return f.out(ctx, c, conv, l)
}

func (f *messagesFacet) addMembers(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	return f.members(ctx, call, c, true)
}

func (f *messagesFacet) removeMembers(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	return f.members(ctx, call, c, false)
}

func (f *messagesFacet) markRead(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "MarkRead")
	if err != nil {
		return nil, err
	}
	conv, l, err := f.convIn(ctx, c, in["conversation"], api.LevelView)
	if err != nil {
		return nil, err
	}
	if err := f.d.Messages.MarkRead(ctx, conv.ID, c.by(), int64(min(sval.Uint(in, "seq"), 1<<62))); err != nil {
		return nil, err
	}
	if conv, err = f.d.Messages.Get(ctx, conv.ID); err != nil {
		return nil, err
	}
	return f.out(ctx, c, conv, l)
}

func (f *messagesFacet) deleteConversation(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	conv, _, err := f.convIn(ctx, c, in, api.LevelManage)
	if isNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if conv.Kind == messages.KindDirect {
		return nil, f.denied(conv.URI(), api.LevelManage)
	}
	return nil, f.d.Messages.Delete(ctx, conv.ID)
}

// ---- Messages

func (f *messagesFacet) post(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "PostMessage")
	if err != nil {
		return nil, err
	}
	conv, _, err := f.convIn(ctx, c, in["conversation"], api.LevelUse)
	if err != nil {
		return nil, err
	}
	thread, err := optUUID(in["thread"])
	if err != nil {
		return nil, err
	}
	p := messages.Post{Conversation: conv.ID, Thread: thread, Body: sval.String(in, "body"), By: c.by()}
	blobIDs := sval.List(in, "attachments")
	if len(blobIDs) > messages.MaxAttachments {
		return nil, invalid("a message has at most %d files", messages.MaxAttachments)
	}
	if len(blobIDs) > 0 && f.d.Blobs == nil {
		return nil, invalid("this server keeps no files")
	}
	for _, v := range blobIDs {
		id, ok := uuidIn(v)
		if !ok {
			return nil, invalid("a blob's id is a UUID")
		}
		b, err := f.d.Blobs.Get(ctx, id)
		if errors.Is(err, api.ErrNotFound) || (err == nil && !f.mayRead(ctx, c, b)) {
			return nil, f.t.NotFound("blob", ids.Hex(id))
		}
		if err != nil {
			return nil, err
		}
		p.Attachments = append(p.Attachments, messages.Attachment{Blob: b.ID, Name: b.Name, ContentType: b.ContentType, Size: b.Size})
	}
	x, err := f.d.Messages.Post(ctx, p)
	if err != nil {
		return nil, err
	}
	return f.messageOut(x, c.by()), nil
}

func (f *messagesFacet) editMessage(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "EditMessage")
	if err != nil {
		return nil, err
	}
	x, _, _, err := f.msg(ctx, c, in["id"], api.LevelUse)
	if err != nil {
		return nil, err
	}
	if x.Author != c.by() {
		return nil, f.denied(x.URI(), api.LevelManage)
	}
	if x, err = f.d.Messages.Edit(ctx, x.ID, sval.String(in, "body"), c.by()); err != nil {
		return nil, err
	}
	return f.messageOut(x, c.by()), nil
}

func (f *messagesFacet) deleteMessage(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	x, conv, l, err := f.msg(ctx, c, in, api.LevelView)
	if isNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if (x.Author != c.by() || l < api.LevelUse) && l < api.LevelManage {
		return nil, f.denied(conv.URI(), api.LevelManage)
	}
	return nil, f.d.Messages.DeleteMessage(ctx, x.ID, c.by())
}

func (f *messagesFacet) react(ctx context.Context, call *session.ServerCall, c caller, add bool) (any, error) {
	in, err := f.input(call, "React")
	if err != nil {
		return nil, err
	}
	need := api.LevelView
	if add {
		need = api.LevelUse
	}
	x, _, _, err := f.msg(ctx, c, in["message"], need)
	if err != nil {
		return nil, err
	}
	if x, err = f.d.Messages.React(ctx, x.ID, sval.String(in, "emoji"), c.by(), add); err != nil {
		return nil, err
	}
	return f.messageOut(x, c.by()), nil
}

func (f *messagesFacet) messages(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "MessageQuery")
	if err != nil {
		return nil, err
	}
	conv, _, err := f.convIn(ctx, c, in["conversation"], api.LevelView)
	if err != nil {
		return nil, err
	}
	thread, err := optUUID(in["thread"])
	if err != nil {
		return nil, err
	}
	q := messages.Query{Conversation: conv.ID, Thread: thread, Before: int64(min(sval.Uint(in, "before"), 1<<62)),
		After: int64(min(sval.Uint(in, "after"), 1<<62)), Limit: int(min(sval.Uint(in, "limit"), messages.MaxPage))}
	list, more, version, err := f.d.Messages.Page(ctx, q)
	if errors.Is(err, api.ErrNotFound) && thread != nil {
		return nil, f.t.NotFound("message", ids.Hex(*thread))
	}
	if err != nil {
		return nil, err
	}
	out := make([]any, len(list))
	for n, x := range list {
		out[n] = f.messageOut(x, c.by())
	}
	return f.mustStruct("MessagePage", map[string]any{"messages": out, "more": more, "version": uint64(version)}), nil
}

func (f *messagesFacet) message(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	x, _, _, err := f.msg(ctx, c, in, api.LevelView)
	if err != nil {
		return nil, err
	}
	return f.messageOut(x, c.by()), nil
}

func (f *messagesFacet) watch(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	list, _ := in.([]any)
	if len(list) == 0 || len(list) > messages.MaxWatch {
		return nil, invalid("a watch follows 1 to %d conversations", messages.MaxWatch)
	}
	cursors := make([]messages.Cursor, 0, len(list))
	for _, v := range list {
		m, err := f.t.Fields("WatchFrom", v)
		if err != nil {
			return nil, err
		}
		// A conversation that is not there, or not readable, is dropped by the watch and reported: the check below
		// finds that out, so that the others are watched all the same.
		id, ok := uuidIn(m["conversation"])
		if !ok {
			return nil, invalid("a conversation's id is a UUID")
		}
		cur := messages.Cursor{Conversation: id, Now: true}
		if v, ok := m["version"].(uint64); ok {
			cur.After, cur.Now = int64(min(v, 1<<62)), false
		}
		cursors = append(cursors, cur)
	}
	// Each wake checks that the caller may still read each of them. One they may not is gone for the watch, and
	// only for it.
	levels := make(map[[16]byte]api.Level, len(cursors))
	check := func(ctx context.Context, id [16]byte) error {
		_, l, err := f.conv(ctx, c, id, api.LevelView)
		if code(err) == status.NotFound {
			return messages.ErrGone
		}
		if err != nil {
			return err
		}
		levels[id] = l
		return nil
	}
	err = f.d.Messages.Watch(ctx, cursors, c.by(), check, func(ev messages.Event) error {
		var out value.Union
		switch {
		case ev.Message != nil:
			out = f.t.MustUnion("ConversationEvent", "message", f.messageOut(*ev.Message, c.by()))
		case ev.Conversation != nil:
			conv, err := f.out(ctx, c, *ev.Conversation, levels[ev.Conversation.ID])
			if err != nil {
				return err
			}
			out = f.t.MustUnion("ConversationEvent", "conversation", conv)
		case ev.Dropped != nil:
			out = f.t.MustUnion("ConversationEvent", "dropped", value.UUID(*ev.Dropped))
		default:
			out = f.t.MustUnion("ConversationEvent", "removed", value.UUID(*ev.Removed))
		}
		return call.Send(ctx, out)
	})
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return nil, nil
	}
	return nil, err
}

func (f *messagesFacet) inbox(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	viewable := func(ctx context.Context) ([][16]byte, error) { return f.viewable(ctx, c, nil) }
	spaceLevel := func(ctx context.Context, space [16]byte) (api.Level, error) {
		return f.level(ctx, c, messages.SpaceURI(space))
	}
	err := f.d.Messages.Inbox(ctx, c.by(), viewable, spaceLevel, func(ev messages.InboxEvent) error {
		var out value.Union
		switch {
		case ev.Snapshot != nil:
			list := make([]any, len(ev.Snapshot))
			for n, ic := range ev.Snapshot {
				list[n] = f.convOut(ic.Conversation, ic.Seen, ic.Level)
			}
			out = f.t.MustUnion("InboxEvent", "snapshot", list)
		case ev.Changed != nil:
			out = f.t.MustUnion("InboxEvent", "changed", f.convOut(ev.Changed.Conversation, ev.Changed.Seen, ev.Changed.Level))
		default:
			out = f.t.MustUnion("InboxEvent", "removed", value.UUID(*ev.Removed))
		}
		return call.Send(ctx, out)
	})
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return nil, nil
	}
	return nil, err
}
