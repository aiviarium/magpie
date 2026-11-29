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
		F("level", LevelT, "The caller's level on it."))
	create := b.Struct(130, "CreateSpace", "A space to make, owned by the caller.",
		F("name", String, "Its name."),
		O("slug", String, "Its slug. Made from the name by default."),
		F("kind", String, "Its kind."))
	update := b.Struct(131, "UpdateSpace", "Changes to a space. Absent fields stay.",
		F("id", SpaceId, "The space."),
		O("name", String, "A new name."),
		O("slug", String, "A new slug."))
	kind := b.Struct(132, "SpaceKind", "A kind of space a plugin contributes.",
		F("kind", String, "Its id."),
		F("plugin", PluginId, "The plugin."),
		F("label", String, "Its name for people."),
		O("description", String, "What it is for."))
	b.Service(0, "Spaces", "Spaces.").
		Method(0, "list", Unit, List(info), "The spaces the caller may view, their personal space first.", idem).
		Method(1, "get", ref, info, "One space, with the caller's level on it.", idem, errs(notFound)).
		Method(2, "create", create, info, "Makes a space owned by the caller.", errs(invalid, exists)).
		Method(3, "update", update, info, "Renames a space or changes its slug. Needs manage on it.", errs(notFound, exists, denied)).
		Method(4, "kinds", Unit, List(kind), "The kinds of space plugins contribute.", idem)
}
