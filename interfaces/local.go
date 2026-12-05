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
		O("problem", String, "What keeps it from the hub, such as a slice that is missing, in words for its administrator."),
		O("documents", String, "Why live documents are off, such as Bun missing, when they are."))
	invite := b.Struct(129, "LocalInvite", "An invite to Magpie's own sign-in.",
		F("admin", Bool, "Whether the account is an administrator; otherwise a member."),
		O("name", String, "The person's name, which they may change when they use the link."),
		O("email", String, "Their e-mail address."),
		O("hours", Uint, "How long the link lasts; 7 days without."))
	invited := b.Struct(130, "LocalInvited", "An invite made.",
		F("link", String, "The link that makes the account, once."),
		F("expiresAt", Time, "When the link expires."))
	b.Service(0, "Local", "This server's own state.").
		Method(0, "status", Unit, st, "This server's state.", idem).
		Method(1, "invite", invite, invited, "Makes an account of Magpie's own sign-in, inactive until the link is used.", errs(invalid, precondition))
}
