package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// rookery.topics@1: durable topics. A message is kept for every
// subscription until it is acknowledged; one that keeps failing becomes a
// dead letter. A caller publishes to and consumes from the topics of its
// own namespace.
func topicsDef(b *Builder) {
	publish := b.Struct(128, "PublishRequest", "Messages for a topic.",
		F("topic", String, "The topic, such as notes.indexed."),
		F("messages", List(ValueT), "The messages, in order, at most 500."))
	published := b.Struct(129, "Published", "Where the messages went.",
		F("first", Uint, "The seq of the first."),
		F("last", Uint, "The seq of the last."))
	subscribe := b.Struct(130, "Subscribe", "Where to consume from.",
		F("topic", String, "The topic."),
		F("subscription", String, "The subscription's name. It is made on first use."),
		F("fromStart", Bool, "A new subscription starts at the topic's first kept message, not at its end."),
		O("prefetch", Uint, "How many messages may be unacknowledged at once. 1 by default, for strict order."))
	nack := b.Struct(131, "Nack", "A message that could not be handled.",
		F("seq", Uint, "Its seq."),
		F("failure", Failure, "Why."),
		O("retryAfterMs", Uint, "When to deliver it again."))
	input := b.Union(132, "ConsumeInput", "What a consumer sends.",
		V("start", subscribe, "Where to consume from. Always the first item."),
		V("ack", Uint, "Done with the message of this seq."),
		V("nack", nack, "Could not handle a message; it comes again later, or becomes a dead letter."))
	message := b.Struct(133, "TopicMessage", "A message delivered to a subscription.",
		F("seq", Uint, "Its position on the topic."),
		F("publishedAt", Time, "When it was published."),
		F("publishedBy", Principal, "Who published it."),
		F("attempt", Uint, "How often it was delivered, from 1."),
		F("payload", ValueT, "The message."))
	subInfo := b.Struct(134, "SubscriptionInfo", "A subscription of a topic.",
		F("name", String, "Its name."),
		F("acked", Uint, "The seq up to which every message is acknowledged."),
		F("lag", Uint, "How many messages wait for it."),
		F("deadLetters", Uint, "How many of its messages are dead letters."))
	topicInfo := b.Struct(135, "TopicInfo", "A topic and its subscriptions.",
		F("topic", String, "The topic."),
		F("head", Uint, "The seq of its newest message."),
		F("subscriptions", List(subInfo), "Its subscriptions."))
	dlQuery := b.Struct(136, "DeadLetterQuery", "Which dead letters.",
		F("topic", String, "The topic."),
		O("subscription", String, "Only this subscription's."),
		O("after", Uint, "After this seq."),
		O("limit", Uint, "At most this many."))
	deadLetter := b.Struct(137, "DeadLetter", "A message a subscription gave up on.",
		F("subscription", String, "The subscription."),
		F("seq", Uint, "Its seq."),
		F("payload", ValueT, "The message."),
		F("failure", Failure, "Why it failed last."),
		F("attempts", Uint, "How often it was delivered."),
		F("at", Time, "When it became a dead letter."))
	dlRef := b.Struct(138, "DeadLetterRef", "One dead letter.",
		F("topic", String, "The topic."),
		F("subscription", String, "The subscription."),
		F("seq", Uint, "Its seq."))
	b.Service(0, "Topics", "Durable topics.").
		Method(0, "publish", publish, published, "Publishes messages to a topic of the caller's, kept for every subscription.", errs(invalid, denied)).
		Method(1, "consume", Stream(input), Stream(message), "Consumes a subscription: messages out, acknowledgements in, in one call.", errs(invalid, denied)).
		Method(2, "inspect", String, topicInfo, "A topic's newest message, its subscriptions and their lag.", idem, errs(notFound, denied)).
		Method(3, "deadLetters", dlQuery, List(deadLetter), "The dead letters of a topic.", idem, errs(notFound, denied)).
		Method(4, "retry", dlRef, Unit, "Delivers a dead letter to its subscription again, before newer messages.", errs(notFound, denied)).
		Method(5, "discard", dlRef, Unit, "Throws a dead letter away.", idem, errs(denied))
}
