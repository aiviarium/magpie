package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// rookery.secrets@1: secrets sealed at rest, globally for a namespace or
// for one person. Values are only ever returned by get, never listed.
func secretsDef(b *Builder) {
	scope := b.Enum(128, "SecretScope", "Whose a secret is.",
		E(128, "global", "The namespace's, for the installation."),
		E(129, "user", "The caller's own."))
	key := b.Struct(129, "SecretKey", "A secret.",
		F("namespace", String, "The plugin, or rookery for the installation's own, such as host passwords and registry logins."),
		F("name", String, "Its name."),
		F("scope", scope, "Whose."))
	info := b.Struct(130, "SecretInfo", "A secret, without its value.",
		F("key", key, "Which."),
		F("updatedAt", Time, "When it was set."),
		F("updatedBy", Principal, "Who set it."))
	query := b.Struct(131, "SecretQuery", "Which secrets.",
		O("namespace", String, "Only this namespace's."),
		O("scope", scope, "Only this scope's."))
	set := b.Struct(132, "SetSecret", "A secret to set, new or changed.",
		F("key", key, "Which."),
		F("value", Bytes, "Its value."))
	rename := b.Struct(133, "RenameSecret", "A secret to rename.",
		F("key", key, "Which."),
		F("name", String, "Its new name."))
	b.Service(0, "Secrets", "Secrets.").
		Method(0, "list", query, List(info), "The secrets the caller may see, without their values.", idem).
		Method(1, "get", key, Bytes, "A secret's value: a global one for its namespace's owner or an administrator, a person's for that person.", idem, errs(notFound, denied)).
		Method(2, "set", set, Unit, "Sets a secret. Its value is sealed.", errs(invalid, denied)).
		Method(3, "delete", key, Unit, "Removes a secret.", idem, errs(denied)).
		Method(4, "rename", rename, Unit, "Gives a secret another name.", errs(notFound, exists, denied))
}
