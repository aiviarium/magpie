package interfaces

import . "github.com/aiviarium/magpie/interfaces/idl"

// magpie.apps@1: apps declare what they keep in Magpie: their collections
// and kinds of space, and their settings, in one declaration with a
// version. A node declares its own namespace (node:<id> declares <id>);
// an administrator may declare any but magpie's. A declaration is whole
// and idempotent: what it leaves out stays unless it asks to prune.
func appsDef(b *Builder) {
	kind := b.Struct(128, "AppSpaceKind", "A kind of space an app brings.",
		F("id", String, "Its id, unique within the app."),
		F("title", String, "Its name for people."),
		O("description", String, "What it is for."))
	app := b.Struct(129, "App", "An app as it declared itself.",
		F("namespace", String, "Its namespace, the app's id."),
		F("version", String, "The version it declared."),
		F("declaredBy", Principal, "Who declared it last."),
		F("declaredAt", Time, "When."),
		F("collections", List(String), "Its collections, by name."),
		F("spaceKinds", List(String), "The kinds of space it brings, by id."),
		F("settings", List(String), "Its settings, by key."))
	decl := b.Struct(130, "AppDeclaration", "What an app declares.",
		O("namespace", String, "The app. Absent: the caller's own, node:<id> declaring <id>."),
		F("version", String, "Its version, such as 1.4.0: 1 to 100 characters."),
		O("collections", Bytes, "Its collections, as a JSON list of collection definitions (magpie.data's reference)."),
		O("spaceKinds", List(kind), "The kinds of space it brings. Absent: none."),
		O("settings", Bytes, "Its settings, as a JSON list of declarations: key <app>.<name>, title, type, and optionally description, default, enum, scopes, category, unit, minimum and maximum."),
		O("prune", Bool, "Also remove the collections and settings it no longer lists. A collection that still holds rows fails the declaration with failed_precondition."))
	remove := b.Struct(131, "RemoveApp", "An app to remove.",
		F("namespace", String, "The app."),
		O("purge", Bool, "Also drop its rows and setting values. Absent: they stay, and declaring it again brings them back."))
	b.Service(0, "Apps", "Apps.").
		Method(0, "declare", decl, app, "Applies a declaration: new collections, fields, indexes and settings are added, and a change that would lose data fails with failed_precondition naming it. Running it again changes nothing.", idem, errs(invalid, precondition, denied)).
		Method(1, "list", Unit, List(app), "Every app that declared itself.", idem).
		Method(2, "get", String, app, "One app, by namespace.", idem, errs(notFound)).
		Method(3, "remove", remove, Unit, "Removes an app: its collections stop being served and its settings declared.", manage, idem, errs(invalid, denied))
}
