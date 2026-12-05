package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// rookery.notify@1: a person's inbox. Nodes and plugins send; people read
// their own notifications, by the identity of the call.
func notifyDef(b *Builder) {
	action := b.Struct(128, "NotifyAction", "An answer a notification offers.",
		F("id", String, "Its id, which answer names."),
		F("label", String, "Its label."))
	send := b.Struct(129, "Send", "A notification to send.",
		F("to", Principal, "The person."),
		F("kind", String, "Its kind, which people can mute, such as notes.mention."),
		F("title", String, "Its title."),
		O("body", String, "Its text, plain: a client shows it as it is, so a sender gives no markup."),
		O("link", Uri, "What it is about."),
		F("data", ValueMap, "Data for the sender's own client."),
		F("actions", List(action), "Answers it offers."))
	notification := b.Struct(130, "Notification", "A notification in a person's inbox.",
		F("id", UUID, "Its id."),
		F("kind", String, "Its kind."),
		F("title", String, "Its title."),
		O("body", String, "Its text, plain: there is no markup to render."),
		O("link", Uri, "What it is about."),
		F("data", ValueMap, "The sender's data."),
		F("actions", List(action), "Answers it offers."),
		F("from", Principal, "Who sent it."),
		F("createdAt", Time, "When."),
		O("readAt", Time, "When it was read."),
		O("answer", String, "The answer given."))
	sent := b.Struct(131, "Sent", "What sending gave.",
		O("notification", notification, "The notification. Absent when the person muted its kind."))
	query := b.Struct(132, "NotifyQuery", "Which of the caller's notifications, newest first.",
		F("unreadOnly", Bool, "Only unread ones."),
		pageLimit, pageAfter)
	page := b.Struct(133, "NotificationPage", "A page of the caller's notifications.",
		F("notifications", List(notification), "The notifications."),
		F("unread", Uint, "How many are unread in all."),
		pageNext)
	markRead := b.Struct(134, "MarkRead", "Notifications to mark read.",
		F("ids", List(UUID), "These. Empty: all of them."))
	answer := b.Struct(135, "Answer", "An answer to a notification.",
		F("id", UUID, "The notification."),
		F("action", String, "The answer's id."))
	pref := b.Struct(136, "Preference", "How the caller takes a kind of notification.",
		F("kind", String, "The kind."),
		F("muted", Bool, "Not at all."),
		F("native", Bool, "Also as a notification of the person's system."))
	b.Service(0, "Notify", "Notifications.").
		Method(0, "send", send, sent, "Puts a notification in a person's inbox, unless they muted its kind.", errs(invalid, notFound)).
		Method(1, "list", query, page, "The caller's notifications, newest first, and how many are unread.", idem).
		Method(2, "markRead", markRead, Uint, "Marks some of the caller's notifications read, or all of them, and answers how many changed.", idem).
		Method(3, "answer", answer, notification, "Gives one of a notification's answers, once. The sender gets an event.", errs(notFound, precondition)).
		Method(4, "setPreference", pref, Unit, "Mutes a kind for the caller, or hears it again.", idem).
		Method(5, "preferences", Unit, List(pref), "The caller's preferences.", idem).
		Method(6, "watch", Unit, Stream(notification), "The caller's new notifications as they come, until the caller ends the call.")
}
