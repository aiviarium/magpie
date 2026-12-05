package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// rookery.messages@1: conversations people write in. A channel belongs to
// a space and follows its grants: view reads, use writes, manage
// configures. Direct and group conversations are their members' alone,
// administrators included.
func messagesDef(b *Builder) {
	convId := b.Alias(128, "ConversationId", "A conversation's id, a UUIDv7.", UUID)
	msgId := b.Alias(129, "MessageId", "A message's id, a UUIDv7.", UUID)
	kind := b.Enum(130, "ConversationKind", "What a conversation is.",
		E(128, "channel", "A space's, open to whoever its grants reach."),
		E(129, "direct", "Between two people, or one person and themselves."),
		E(130, "group", "Between the people in it, who can add others."))
	conv := b.Struct(131, "Conversation", "A conversation, as the caller sees it.",
		F("id", convId, "Its id."),
		F("uri", Uri, "Its URI, as an entity: conversation://<id>."),
		F("kind", kind, "What it is."),
		O("space", SpaceId, "A channel's space."),
		F("name", String, "Its name: a channel's, or a group's if it has one."),
		F("topic", String, "What it is for."),
		F("members", List(Principal), "Who is in a direct or group conversation, in the order they joined. Empty for a channel."),
		F("archived", Bool, "Whether it is archived: read only."),
		F("createdAt", Time, "When it was made."),
		F("createdBy", Principal, "Who made it."),
		O("lastMessageAt", Time, "When its last message was posted."),
		F("lastSeq", Uint, "The seq of its last message."),
		F("readSeq", Uint, "The seq of the last message the caller has read."),
		F("unread", Uint, "Messages outside threads after readSeq, by others."),
		F("mentions", Uint, "Messages after readSeq, in threads too, that mention the caller."),
		F("version", Uint, "Its latest change, for Messages.watch."),
		O("level", LevelT, "The caller's level on it; absent once they have left it."))
	newChannel := b.Struct(132, "CreateChannel", "A channel to make.",
		F("space", SpaceId, "Its space."),
		F("name", String, "Its name, unique in the space."),
		O("topic", String, "What it is for."))
	open := b.Struct(133, "OpenConversation", "A direct or group conversation to open: the one these people have, or a new one.",
		F("members", List(Principal), "The others: none for one with oneself, one for a direct conversation, two to 49 for a group."),
		O("name", String, "A name: with one, a new group is made, even for two people or for people who have one."))
	update := b.Struct(134, "UpdateConversation", "Changes to a conversation.",
		F("id", convId, "The conversation."),
		O("name", String, "A new name."),
		O("topic", String, "A new topic."),
		O("archived", Bool, "Archive it, or bring it back."))
	members := b.Struct(135, "Members", "People to add to a group, or to take out of it.",
		F("conversation", convId, "The group."),
		F("members", List(Principal), "The people."))
	query := b.Struct(136, "ConversationQuery", "Which conversations.",
		F("kinds", List(kind), "Only these kinds. Empty: all."),
		F("spaces", List(SpaceId), "Only channels of these spaces, with direct and group ones left out. Empty: all."),
		F("archived", Bool, "Archived ones too."))
	attachment := b.Struct(137, "Attachment", "A file attached to a message.",
		F("blob", BlobId, "The blob, which whoever may read the message may read."),
		F("name", String, "Its file name."),
		F("contentType", String, "Its media type."),
		F("size", Uint, "Its size in bytes."))
	reaction := b.Struct(138, "Reaction", "People who reacted to a message the same way.",
		F("emoji", String, "The reaction."),
		F("count", Uint, "How many reacted."),
		F("mine", Bool, "Whether the caller is one of them."),
		F("by", List(Principal), "The first of them, at most 20."))
	message := b.Struct(139, "Message", "A message.",
		F("id", msgId, "Its id."),
		F("uri", Uri, "Its URI, as an entity: message://<id>."),
		F("conversation", convId, "Its conversation."),
		F("seq", Uint, "Its place in the conversation, from 1."),
		O("thread", msgId, "The message whose thread it answers."),
		F("author", Principal, "Who wrote it."),
		F("body", String, "Its text, Markdown. Empty once deleted."),
		F("attachments", List(attachment), "Its files."),
		F("reactions", List(reaction), "Its reactions, the first first."),
		F("mentions", List(Uri), "The entities it links to, such as user://, issue:// and document://, in order."),
		F("replies", Uint, "How many answers its thread has."),
		O("lastReplyAt", Time, "When its thread was last answered."),
		F("createdAt", Time, "When it was posted."),
		O("editedAt", Time, "When it was last edited."),
		F("deleted", Bool, "Whether it was deleted: its place stays, for its thread."),
		F("version", Uint, "Its latest change."))
	post := b.Struct(140, "PostMessage", "A message to post.",
		F("conversation", convId, "Where."),
		F("body", String, "Its text, Markdown: a link to an entity, such as [Ada](user://<id>), mentions it."),
		O("thread", msgId, "A message to answer in its thread. An answer to an answer joins the same thread."),
		F("attachments", List(BlobId), "Blobs the caller put, to attach."))
	edit := b.Struct(141, "EditMessage", "A message's new text.",
		F("id", msgId, "The message."),
		F("body", String, "Its new text."))
	react := b.Struct(142, "React", "A reaction to add or take away.",
		F("message", msgId, "The message."),
		F("emoji", String, "The reaction: an emoji, or a short name such as :ship:."))
	msgQuery := b.Struct(143, "MessageQuery", "Messages of a conversation, newest first back from a point.",
		F("conversation", convId, "The conversation."),
		O("thread", msgId, "Only this thread's answers. Absent: the messages outside threads."),
		O("before", Uint, "Only those with a seq before this."),
		O("after", Uint, "Only those with a seq after this; then oldest first."),
		O("limit", Uint, "At most this many (default 50, at most 200)."))
	page := b.Struct(144, "MessagePage", "A page of messages.",
		F("messages", List(message), "The messages, oldest first."),
		F("more", Bool, "Whether there are more beyond the page."),
		F("version", Uint, "The conversation's latest change when the page was read, to watch from."))
	markRead := b.Struct(145, "MarkRead", "How far the caller has read.",
		F("conversation", convId, "The conversation."),
		F("seq", Uint, "The seq of the last message read. Read state only moves forward."))
	cursor := b.Struct(146, "WatchFrom", "A conversation to watch, and from which change.",
		F("conversation", convId, "The conversation."),
		O("version", Uint, "After this change, such as a page's version. Absent: from now."))
	event := b.Union(147, "ConversationEvent", "A change in a watched conversation.",
		V("message", message, "A message posted, edited, deleted or reacted to."),
		V("conversation", conv, "The conversation changed, or how far the caller has read it."),
		V("removed", msgId, "A message removed for good, by retention."),
		V("dropped", convId, "A conversation the watch no longer follows: it was deleted, or the caller may no longer read it. The watch goes on with the others, and ends when none is left."))
	inboxEvent := b.Union(148, "InboxEvent", "A change in the caller's conversations.",
		V("snapshot", List(conv), "Every conversation the caller may read when the stream starts."),
		V("changed", conv, "A conversation that changed, is new, or whose read state moved."),
		V("removed", convId, "A conversation that was deleted, or that the caller may no longer read."))
	b.Service(0, "Conversations", "Channels, and direct and group conversations.").
		Method(0, "createChannel", newChannel, conv, "Makes a channel in a space. Needs use on it.", errs(invalid, exists, notFound, denied)).
		Method(1, "open", open, conv, "The direct conversation, or the unnamed group, of the caller and these people, made if it is new.", errs(invalid, notFound)).
		Method(2, "conversation", convId, conv, "One conversation.", idem, errs(notFound)).
		Method(3, "conversations", query, List(conv), "The conversations the caller may read, the latest message first.", idem, errs(invalid)).
		Method(4, "updateConversation", update, conv, "Renames a conversation, sets its topic or archives it: manage on a channel's space, or a member of a direct or group conversation. A direct conversation has no name.", errs(invalid, exists, notFound, denied)).
		Method(5, "addMembers", members, conv, "Adds people to a group. Needs to be in it.", errs(invalid, notFound, denied, precondition)).
		Method(6, "removeMembers", members, conv, "Takes people out of a group: oneself, or anyone for who made it.", errs(invalid, notFound, denied, precondition)).
		Method(7, "markRead", markRead, conv, "Records how far the caller has read.", idem, errs(notFound)).
		Method(8, "deleteConversation", convId, Unit, "Deletes a channel or a group with its messages: manage on a channel's space, or who made a group.", idem, errs(denied))
	b.Service(1, "Messages", "Messages in conversations.").
		Method(20, "post", post, message, "Posts a message, and tells the people it mentions, and in a direct or group conversation the others.", errs(invalid, notFound, denied, precondition)).
		Method(21, "editMessage", edit, message, "Changes a message's text. Only its author.", errs(invalid, notFound, denied, precondition)).
		Method(22, "deleteMessage", msgId, Unit, "Deletes a message: its author, or manage on the conversation (a channel's space, or who made a group).", idem, errs(denied)).
		Method(23, "react", react, message, "Adds the caller's reaction.", idem, errs(invalid, notFound, denied, precondition)).
		Method(24, "unreact", react, message, "Takes the caller's reaction away.", idem, errs(notFound)).
		Method(25, "messages", msgQuery, page, "A conversation's messages, a page at a time.", idem, errs(invalid, notFound)).
		Method(26, "message", msgId, message, "One message.", idem, errs(notFound)).
		Method(27, "watch", List(cursor), Stream(event), "Each change in up to 50 conversations, until the caller ends the call or loses access to one of them.", errs(invalid, notFound)).
		Method(28, "inbox", Unit, Stream(inboxEvent), "Every conversation the caller may read, then each summary change and removal, until the caller ends the call.")
}
