package interfaces

import . "github.com/aiviarium/magpie/interfaces/idl"

// magpie.local@1: what only the local socket publishes, for the command
// line on the server itself (`magpie server status`, the installer).
func localDef(b *Builder) {
	st := b.Struct(128, "LocalStatus", "How this magpie serve is.",
		F("version", String, "Its version."),
		F("migration", Uint, "The store's schema migration."),
		F("linked", Bool, "Whether node magpie is dialed in to the hub."),
		O("since", Time, "When the link came up, or when it was last lost."),
		F("slice", String, "The slice of the hub's document it controls."),
		F("controller", Principal, "The principal its controller key signs in as, key:<fingerprint>."),
		F("revision", Uint, "The slice's revision it last committed or saw; 0 before the first."),
		O("problem", String, "What keeps it from the hub, such as a slice that is missing, in words for its administrator."))
	b.Service(0, "Local", "This server's own state.").
		Method(0, "status", Unit, st, "This server's state.", idem)
}
