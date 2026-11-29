package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// rookery.settings@1: settings that plugins and Rookery declare, which
// resolve from the caller's own value, then the space's, then the global
// value, then the declared default. A plugin's settings are the fields of
// the struct its definition names in settings (rookery.plugins
// PluginDefinition): the field <field> is the key <plugin>.<field>, and
// its type and rookery.ui.* annotations are its declaration.
func settingsDef(b *Builder) {
	scope := b.Enum(128, "Scope", "Where a setting's value is set.",
		E(128, "default", "The declared default, which the namespace's owner or an administrator may change."),
		E(129, "global", "For the installation, by an administrator."),
		E(130, "space", "For a space, by those who manage it."),
		E(131, "user", "For the caller alone."))
	key := b.Struct(129, "SettingKey", "A setting.",
		F("namespace", String, "The plugin, or rookery."),
		F("key", String, "The setting: <plugin>.<field> for a plugin's."),
		O("space", SpaceId, "Resolve it for this space."))
	setting := b.Struct(130, "Setting", "A setting as it resolves for the caller.",
		F("namespace", String, "Its namespace."),
		F("key", String, "Its key."),
		O("value", ValueT, "Its value. Absent: none, or a secret one."),
		O("from", scope, "Where the value comes from."))
	query := b.Struct(131, "SettingsQuery", "A namespace's settings.",
		F("namespace", String, "The namespace."),
		O("space", SpaceId, "Resolve them for this space."))
	set := b.Struct(132, "SetSetting", "A value to set.",
		F("namespace", String, "The namespace."),
		F("key", String, "The setting."),
		F("scope", scope, "Where."),
		O("space", SpaceId, "The space, for scope space."),
		F("value", ValueT, "The value."))
	reset := b.Struct(133, "ResetSetting", "A value to take away, so the next one shows through.",
		F("namespace", String, "The namespace."),
		F("key", String, "The setting."),
		F("scope", scope, "Where."),
		O("space", SpaceId, "The space, for scope space."))
	b.Service(0, "Settings", "Settings.").
		Method(0, "get", key, setting, "A setting as it resolves for the caller.", idem, errs(notFound)).
		Method(1, "list", query, List(setting), "Every setting of a namespace as it resolves for the caller.", idem, errs(notFound)).
		Method(2, "set", set, Unit, "Sets a value at a scope.", errs(notFound, invalid, denied)).
		Method(3, "reset", reset, Unit, "Takes a value at a scope away.", idem, errs(notFound, denied))
}
