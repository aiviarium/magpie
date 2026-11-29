package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// rookery.storage@1: values by key with revisions, for a namespace's own
// state, globally, per space or per person.
func storageDef(b *Builder) {
	scope := b.Enum(128, "StorageScope", "Whose a stored value is.",
		E(128, "global", "The installation's."),
		E(129, "space", "A space's."),
		E(130, "user", "The caller's own."))
	key := b.Struct(129, "StorageKey", "A stored value's key.",
		F("namespace", String, "The caller's namespace, such as its plugin."),
		F("scope", scope, "Whose it is."),
		O("space", SpaceId, "The space, for scope space."),
		F("key", String, "The key."))
	entry := b.Struct(130, "Entry", "A stored value.",
		F("key", String, "Its key."),
		F("value", ValueT, "Its value."),
		F("revision", Uint, "Its revision, from 1."),
		F("updatedAt", Time, "When it was stored."))
	set := b.Struct(131, "StorageSet", "A value to store.",
		F("key", key, "Its key."),
		F("value", ValueT, "Its value."),
		O("ifRevision", Uint, "Only while the key is at this revision; 0 for a key not there yet."))
	del := b.Struct(132, "StorageDelete", "A value to remove.",
		F("key", key, "Its key."),
		O("ifRevision", Uint, "Only while the key is at this revision."))
	list := b.Struct(133, "StorageList", "Stored values by prefix, in key order.",
		F("namespace", String, "The caller's namespace."),
		F("scope", scope, "Whose."),
		O("space", SpaceId, "The space, for scope space."),
		F("prefix", String, "Keys that start with this."),
		O("after", String, "Keys after this one."),
		O("limit", Uint, "At most this many."))
	page := b.Struct(134, "EntryPage", "Stored values, in key order.",
		F("entries", List(entry), "The values."),
		O("next", String, "The last key, to pass as after."))
	b.Service(0, "Storage", "Stored values.").
		Method(0, "get", key, Opt(entry), "A stored value and its revision, or nothing.", idem, errs(denied)).
		Method(1, "set", set, Uint, "Stores a value and answers its new revision.", errs(aborted, denied, invalid)).
		Method(2, "delete", del, Bool, "Removes a value, and answers whether there was one.", errs(aborted, denied)).
		Method(3, "list", list, page, "The stored values whose keys start with a prefix.", idem, errs(denied))
}
