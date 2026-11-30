package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// rookery.spaces@1: spaces, the shared places rows, documents and entities
// live in. A person's personal space is made at first sign-in.
func spacesDef(b *Builder) {
	ref := b.Union(128, "SpaceRef", "A space, by id, by slug, or the caller's personal one.",
		V("id", SpaceId, "By id."),
		V("slug", String, "By slug."),
		V("personal", Unit, "The caller's personal space."))
	info := b.Struct(129, "SpaceInfo", "A space.",
		F("id", SpaceId, "Its id."),
		F("slug", String, "Its slug, unique in the installation."),
		F("name", String, "Its name."),
		F("kind", String, "Its kind, which a plugin contributes."),
		F("owner", Principal, "Who owns it."),
		F("personal", Bool, "Whether it is its owner's personal space."),
		F("createdAt", Time, "When it was made."),
		F("level", LevelT, "The caller's level on it."),
		O("parent", SpaceId, "The space it sits in, whose members and settings it inherits."),
		O("description", String, "What it is for."),
		O("archived", Bool, "Whether it is put away: kept, but out of the way."),
		O("key", String, "Its key, short, unique and never changed, which references such as ROOK-12 start with. Personal spaces have none."))
	create := b.Struct(130, "CreateSpace", "A space to make, owned by the caller.",
		F("name", String, "Its name."),
		O("slug", String, "Its slug. Made from the name by default."),
		F("kind", String, "Its kind."),
		O("parent", SpaceId, "The space to make it in. Needs manage there."),
		O("description", String, "What it is for."),
		O("key", String, "Its key: 2 to 10 uppercase letters and digits, starting with a letter. Made from the name by default; it never changes."))
	update := b.Struct(131, "UpdateSpace", "Changes to a space. Absent fields stay.",
		F("id", SpaceId, "The space."),
		O("name", String, "A new name."),
		O("slug", String, "A new slug."),
		O("description", String, "A new description."),
		O("archived", Bool, "Put it away, or bring it back."),
		O("parent", SpaceId, "Move it into this space. Needs manage there."),
		O("topLevel", Bool, "Move it out of its parent, to the top. Needs manage on the installation."))
	kind := b.Struct(132, "SpaceKind", "A kind of space a plugin contributes.",
		F("kind", String, "Its id."),
		F("plugin", PluginId, "The plugin."),
		F("label", String, "Its name for people."),
		O("description", String, "What it is for."))
	b.Service(0, "Spaces", "Spaces.").
		Method(0, "list", Unit, List(info), "The spaces the caller may view, their personal space first.", idem).
		Method(1, "get", ref, info, "One space, with the caller's level on it.", idem, errs(notFound)).
		Method(2, "create", create, info, "Makes a space owned by the caller.", errs(invalid, exists)).
		Method(3, "update", update, info, "Changes a space, or moves it. Needs manage on it.", errs(notFound, exists, denied)).
		Method(4, "kinds", Unit, List(kind), "The kinds of space plugins contribute.", idem)
}
