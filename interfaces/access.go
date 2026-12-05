package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// rookery.access@1: grants of view, use and manage on resources, with
// inheritance, for the domain's resources and the platform's records.
// Rookery compiles the grants on hosts into the hub's policy as well.
// Every method acts for the caller: managing grants needs manage on the
// resource.
func accessDef(b *Builder) {
	grantReq := b.Struct(128, "GrantRequest", "A level to grant.",
		F("resource", Uri, "The resource, such as host://<hex> or provisioner://<hex>."),
		F("principal", Principal, "Who gets it: a user, a group, a node, a plugin as plugin:<id>, or * for everyone signed in."),
		F("level", LevelT, "The level. It replaces a level the principal held there."))
	revokeReq := b.Struct(129, "RevokeRequest", "A grant to take away.",
		F("resource", Uri, "The resource."),
		F("principal", Principal, "Whose."))
	grantList := b.Struct(130, "GrantList", "Who holds what on a resource.",
		F("resource", Uri, "The resource."),
		O("owner", Principal, "Who made it, who holds manage on it."),
		F("grants", List(Grant), "The grants on it."),
		F("inherited", List(Grant), "Grants it takes from the resources it is in, such as a space."))
	held := b.Struct(131, "Held", "A level held on a resource.",
		F("resource", Uri, "The resource."),
		O("level", LevelT, "The level. Absent: none."))
	filter := b.Struct(132, "FilterRequest", "Resources to check.",
		F("resources", List(Uri), "The resources, at most 1000."),
		F("level", LevelT, "The level to hold."))
	levelOf := b.Struct(133, "LevelOfRequest", "Someone else's level on a resource.",
		F("principal", Principal, "Whose level."),
		F("resource", Uri, "The resource."))
	b.Service(0, "Access", "Grants on resources.").
		Method(0, "grant", grantReq, Grant, "Grants a principal a level on a resource. Needs manage on it.", errs(invalid, notFound, denied)).
		Method(1, "revoke", revokeReq, Unit, "Takes a principal's grant on a resource away, and ends its open streams there.", idem, errs(notFound, denied)).
		Method(2, "grants", Uri, grantList, "Who holds what on a resource. Needs manage on it.", idem, errs(notFound, denied)).
		Method(3, "level", Uri, held, "The level the caller holds on a resource.", idem).
		Method(4, "filter", filter, List(Uri), "Those of some resources the caller holds a level on, in one call.", idem, errs(invalid)).
		Method(5, "levelOf", levelOf, held, "The level another principal holds on a resource. Needs manage on it.", idem, errs(denied))
}
