package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// rookery.audit@1: the record of what was done, by whom, to what. Rookery
// records its own calls at manage level; plugins and nodes record what
// they do in their own namespace. Entries are never changed.
func auditDef(b *Builder) {
	entry := b.Struct(128, "AuditEntry", "One thing done.",
		F("seq", Uint, "Its position in the record."),
		F("at", Time, "When."),
		F("actor", Principal, "Who did it."),
		O("via", Principal, "The node it came through, when that is not the actor."),
		F("action", String, "What, such as rookery.hosts.remove."),
		O("subject", Uri, "What it was done to."),
		F("details", ValueMap, "More about it. Never secrets."),
		O("outcome", Failure, "Why it failed. Absent: it succeeded."))
	query := b.Struct(129, "AuditQuery", "Which entries, newest first.",
		O("actor", Principal, "Only this actor's."),
		F("actions", List(String), "Only these actions, or prefixes ending in *. Empty: all."),
		O("subject", Uri, "Only those on this subject."),
		O("since", Time, "Not before this."),
		O("until", Time, "Before this."),
		F("failedOnly", Bool, "Only those that failed."),
		pageLimit, pageAfter)
	page := b.Struct(130, "AuditPage", "A page of entries.",
		F("entries", List(entry), "The entries."),
		pageNext)
	follow := b.Struct(131, "AuditFollow", "Following the record.",
		O("after", Uint, "Entries after this seq first. Absent: only new ones."),
		F("actions", List(String), "Only these actions, or prefixes ending in *. Empty: all."))
	record := b.Struct(132, "AuditRecord", "Something the caller did, to record.",
		F("action", String, "What, in the caller's namespace."),
		O("subject", Uri, "What it was done to."),
		O("onBehalfOf", Principal, "The person the caller acted for, when Rookery passed them on."),
		F("details", ValueMap, "More about it. Never secrets."),
		O("outcome", Failure, "Why it failed."))
	b.Service(0, "Audit", "The audit record.").
		Method(0, "list", query, page, "Entries of the record, newest first.", manage, idem).
		Method(1, "follow", follow, Stream(entry), "Entries as they are recorded, until the caller ends the call.", manage).
		Method(2, "record", record, Uint, "Records something the caller did, and answers its seq.", errs(invalid, denied))
}
