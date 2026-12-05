package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// rookery.entities@1: the things plugins register so others can find,
// reference and search them, each by a URI of its plugin's scheme.
func entitiesDef(b *Builder) {
	info := b.Struct(128, "EntityInfo", "An entity.",
		F("uri", Uri, "Its URI."),
		F("scheme", String, "Its scheme."),
		F("title", String, "Its title."),
		O("subtitle", String, "Its subtitle."),
		O("icon", String, "Its icon's name."),
		O("space", SpaceId, "Its space."),
		O("parent", Uri, "What it is in."),
		F("private", Bool, "Whether only its owner sees it."),
		F("updatedAt", Time, "When it last changed."))
	register := b.Struct(129, "RegisterEntity", "An entity to register or update, of a scheme the caller declares.",
		F("uri", Uri, "Its URI."),
		F("title", String, "Its title."),
		O("subtitle", String, "Its subtitle."),
		O("icon", String, "Its icon's name."),
		O("space", SpaceId, "Its space."),
		O("parent", Uri, "What it is in."),
		F("private", Bool, "Only its owner sees it."),
		F("refs", List(Uri), "What it refers to."),
		O("searchText", String, "Text to find it by, beyond its title."))
	alias := b.Struct(130, "AliasRequest", "A URI that resolves to another entity.",
		F("uri", Uri, "The alias, of the caller's scheme."),
		F("target", Uri, "The entity."))
	search := b.Struct(131, "EntitySearch", "Entities to search.",
		F("text", String, "Words to match."),
		F("schemes", List(String), "Only these schemes. Empty: all."),
		F("spaces", List(SpaceId), "Only these spaces. Empty: all the caller may view."),
		pageLimit, pageAfter)
	hit := b.Struct(132, "Hit", "A search result.",
		F("entity", info, "The entity."),
		F("score", Float, "How well it matches; higher is better."),
		O("snippet", String, "The text that matched."))
	result := b.Struct(133, "SearchResult", "Entities that match, best first.",
		F("hits", List(hit), "The entities the caller may view."),
		F("counts", Map(String, Uint), "How many match, by scheme."),
		pageNext)
	textReq := b.Struct(134, "TextRequest", "Entities whose text to read.",
		F("uris", List(Uri), "The entities, at most 100."),
		O("maxChars", Uint, "At most this many characters each."))
	text := b.Struct(135, "EntityText", "An entity's text.",
		F("uri", Uri, "The entity."),
		F("text", String, "Its text."),
		F("truncated", Bool, "Whether it was cut."))
	textResult := b.Struct(136, "TextResult", "Entities' text.",
		F("texts", List(text), "Those the caller may read."),
		F("missing", List(Uri), "Those that are not there or the caller may not read."))
	direction := b.Enum(137, "Direction", "Which way references go.",
		E(128, "from", "What the entity refers to."),
		E(129, "to", "What refers to the entity."))
	refQuery := b.Struct(138, "ReferenceQuery", "References of an entity.",
		F("uri", Uri, "The entity."),
		F("direction", direction, "Which way."))
	reference := b.Struct(139, "Reference", "A reference between entities.",
		F("from", Uri, "The entity that refers."),
		F("to", Uri, "The entity referred to."),
		O("entity", info, "The other end, when the caller may view it."),
		F("dangling", Bool, "Whether the other end is gone."))
	b.Service(0, "Entities", "Entities.").
		Method(0, "register", register, info, "Registers or updates an entity of a scheme the caller declares.", errs(invalid, denied)).
		Method(1, "remove", Uri, Unit, "Removes an entity of the caller's scheme.", idem, errs(denied)).
		Method(2, "alias", alias, Unit, "Makes a URI of the caller's scheme resolve to another entity.", errs(invalid, denied, notFound)).
		Method(3, "resolve", List(Uri), List(info), "The entities of some URIs that the caller may view, aliases followed.", idem).
		Method(4, "search", search, result, "Entities the caller may view that match words, best first, with counts by scheme.", idem, errs(invalid)).
		Method(5, "text", textReq, textResult, "The text of entities the caller may read, to read, search or give a model.", idem, errs(invalid)).
		Method(6, "references", refQuery, List(reference), "What an entity refers to, or what refers to it, across plugins, as far as the caller may view.", idem, errs(notFound))
}
