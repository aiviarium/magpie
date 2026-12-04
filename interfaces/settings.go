package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// rookery.settings@1: settings that plugins and Rookery declare. A value
// is set at a layer: the namespace's changed default, the installation
// (global), a machine (host), a space, the caller (user), or the caller in
// one space (member). A read resolves through the layers from the weakest:
// default, the deployment's (the server config's defaults), global, the
// machine, each space from the outermost to the one named, the caller,
// the caller in that space. A value covers the ones before it, and a
// locked one ends the chain. Values the server config fixes come first,
// locked. A plugin's settings are the
// fields of the struct its definition names in settings (rookery.plugins
// PluginDefinition): the field <field> is the key <plugin>.<field>, and
// its type and rookery.ui.* annotations are its declaration.
//
// Clients keep their own values in namespace rookery under keys that
// start with client., such as client.<app>.<name>: JSON of up to 64 KiB
// at user, space and member scope, which nothing declares and Rookery
// doesn't read. List leaves them out.
func settingsDef(b *Builder) {
	scope := b.Enum(128, "Scope", "Where a setting's value is set.",
		E(128, "default", "The declared default, which the namespace's owner or an administrator may change."),
		E(129, "global", "For the installation, by an administrator."),
		E(130, "space", "For a space and the spaces in it, by those who manage it."),
		E(131, "user", "For the caller alone."),
		E(132, "host", "For one machine, by an administrator."),
		E(133, "member", "For the caller alone, in one space."),
		E(134, "deployment", "From the server's config file, just above the declared default. Not set through the API."),
		E(135, "fixed", "Fixed by the server's config file, over every other layer. Not set through the API."))
	key := b.Struct(129, "SettingKey", "A setting.",
		F("namespace", String, "The plugin, or rookery."),
		F("key", String, "The setting: <plugin>.<field> for a plugin's, or client.<app>.<name> for a client's own value in namespace rookery."),
		O("space", SpaceId, "Resolve it for this space."),
		O("host", String, "Resolve it for this machine, by the host's id."))
	layer := b.Struct(134, "SettingLayer", "One layer of the chain a setting resolves through.",
		F("scope", scope, "Its scope."),
		O("space", SpaceId, "The space, for scopes space and member."),
		O("host", String, "The machine, for scope host."),
		F("set", Bool, "Whether a value is set here."),
		O("value", ValueT, "The value set here. Absent: none, or a secret one."),
		F("locked", Bool, "Whether the value here ends the chain."))
	decl := b.Struct(135, "SettingDeclaration", "What a setting is.",
		F("title", String, "Its name for people."),
		O("description", String, "What it does."),
		F("type", String, "string, number, integer, boolean, enum, text, secret or json."),
		O("default", ValueT, "The declared default."),
		F("choices", List(String), "An enum's values."),
		F("scopes", List(scope), "Where it may be set besides default."),
		O("category", String, "The group it is shown in."),
		O("unit", String, "The unit of a number."),
		O("minimum", Float, "The smallest number."),
		O("maximum", Float, "The largest number."))
	setting := b.Struct(130, "Setting", "A setting as it resolves for the caller.",
		F("namespace", String, "Its namespace."),
		F("key", String, "Its key."),
		O("value", ValueT, "Its value. Absent: none, or a secret one."),
		O("from", scope, "Where the value comes from."),
		O("declaration", decl, "What it is."),
		O("layers", List(layer), "The layers it resolves through, from the weakest, as far as it may be set at them."),
		O("locked", Bool, "Whether a locked layer fixes it."),
		O("editable", List(layer), "The layers of the chain the caller may set it at."))
	query := b.Struct(131, "SettingsQuery", "A namespace's settings.",
		F("namespace", String, "The namespace."),
		O("space", SpaceId, "Resolve them for this space."),
		O("host", String, "Resolve them for this machine, by the host's id."))
	set := b.Struct(132, "SetSetting", "A value to set.",
		F("namespace", String, "The namespace."),
		F("key", String, "The setting."),
		F("scope", scope, "Where."),
		O("space", SpaceId, "The space, for scopes space and member."),
		F("value", ValueT, "The value."),
		O("host", String, "The machine, for scope host."),
		O("locked", Bool, "End the chain here: for default, global, host and space values."))
	reset := b.Struct(133, "ResetSetting", "A value to take away, so the next one shows through.",
		F("namespace", String, "The namespace."),
		F("key", String, "The setting."),
		F("scope", scope, "Where."),
		O("space", SpaceId, "The space, for scopes space and member."),
		O("host", String, "The machine, for scope host."))
	ns := b.Struct(136, "SettingNamespace", "A namespace that declares settings.",
		F("namespace", String, "The plugin, or rookery."),
		F("count", Int, "How many settings it declares."))
	b.Service(0, "Settings", "Settings.").
		Method(0, "get", key, setting, "A setting as it resolves for the caller.", idem, errs(notFound, invalid)).
		Method(1, "list", query, List(setting), "Every setting of a namespace as it resolves for the caller.", idem, errs(notFound)).
		Method(2, "set", set, Unit, "Sets a value at a layer.", errs(notFound, invalid, denied)).
		Method(3, "reset", reset, Unit, "Takes a value at a layer away.", idem, errs(notFound, invalid, denied)).
		Method(4, "namespaces", Unit, List(ns), "The namespaces that declare settings, Rookery's first.", idem)
}
