package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// rookery.events@1: events delivered at most once to whoever listens now.
// Nothing is kept: use rookery.topics when delivery matters.
func eventsDef(b *Builder) {
	audience := b.Union(128, "Audience", "Who may receive an event.",
		V("everyone", Unit, "Every subscriber."),
		V("principals", List(Principal), "Only these people or nodes."),
		V("space", SpaceId, "Only those who may view this space."))
	publish := b.Struct(129, "EventPublish", "An event to send.",
		F("name", String, "Its name, in the caller's namespace, such as notes.changed."),
		F("payload", ValueT, "What it says."),
		F("audience", audience, "Who may receive it."))
	delivered := b.Struct(130, "Delivered", "How far an event got.",
		F("delivered", Uint, "Subscribers it was sent to."),
		F("dropped", Uint, "Subscribers too far behind to take it."))
	subscribe := b.Struct(131, "EventSubscribe", "Which events.",
		F("names", List(String), "Names, or prefixes ending in *."))
	event := b.Struct(132, "Event", "An event.",
		F("name", String, "Its name."),
		F("at", Time, "When it was sent."),
		F("source", Principal, "Who sent it."),
		F("payload", ValueT, "What it says."))
	b.Service(0, "Events", "Events, at most once.").
		Method(0, "publish", publish, delivered, "Sends an event to those subscribed now.", errs(invalid, denied)).
		Method(1, "subscribe", subscribe, Stream(event), "Events by name as they are sent, those the caller may receive, until the caller ends the call.", errs(invalid))
}
