package interfaces

import . "github.com/aiviarium/magpie/interfaces/idl"

// magpie.server@1: the server itself: the version of the magpie program
// it runs, the newest release its release source offers, and upgrades to
// it.
func serverDef(b *Builder) {
	blocker := b.Struct(128, "ReleaseBlocker", "Why an upgrade to a release would be refused without force.",
		F("message", String, "What would break and what to do, in a sentence for people."))
	check := b.Struct(129, "ReleaseCheck", "What the last look at the release source found.",
		F("source", String, "Where releases come from, such as github.com/aiviarium/magpie."),
		O("latest", String, "The version of the newest release, such as 0.2.0. Absent before the first check, and when the last check failed."),
		O("notes", String, "A link to that release's notes."),
		O("checkedAt", Time, "When the source was last read."),
		O("problem", String, "Why the last check failed, when it did."),
		F("newer", Bool, "Whether latest is newer than the version the server runs. A version that is not a release, such as dev, is never behind."),
		O("blockers", List(blocker), "When latest is newer: what refuses an upgrade to it without force, such as a release without a manifest to check."))
	upgradeState := b.Enum(130, "UpgradeState", "How the last upgrade of the server is. Readers treat values they don't know as failed.",
		E(128, "running", "It is being made ready: the release is fetched and checked, and the database is dumped."),
		E(129, "restarting", "The new program is in place and the server restarts on it. It rolls back if the new one does not come up."),
		E(130, "done", "The server runs the release."),
		E(131, "rolledBack", "The new program did not come up healthy, and the server runs the one before again, with the database as it was."),
		E(132, "failed", "It stopped before anything was replaced, or it could not roll back: the message says what to do."))
	upgrade := b.Struct(131, "Upgrade", "The last upgrade of the server, which goes on across the restart it makes.",
		F("id", String, "Its id, which names it in the upgrade unit's log."),
		F("state", upgradeState, "How it is."),
		F("from", String, "The version the server ran before."),
		F("to", String, "The version it moved, or tried to move, to."),
		F("at", Time, "When the state last changed."),
		O("message", String, "What went wrong, or what happened last."),
		O("job", JobId, "The job that asked for it, when a call did."))
	upgradeRequest := b.Struct(132, "UpgradeRequest", "Which release to upgrade to.",
		O("version", String, "A release's version, such as 0.2.1 or v0.2.1. Without one, the newest release, which has to be newer than the version that runs. A version is taken even when it is older: that is how to go back."),
		O("force", Bool, "Upgrade even when the release has blockers."))
	info := b.Struct(133, "ServerInfo", "The server and what is newer than it.",
		F("version", String, "The version of the magpie program the server runs, such as 0.1.0, or dev."),
		F("os", String, "The operating system it runs on, such as linux."),
		F("arch", String, "Its architecture, such as amd64 or arm64."),
		F("release", check, "The newest release its release source offers. Checked on a schedule, and on request."),
		F("autoUpgrade", Bool, "Whether the server upgrades itself to a newer release when it finds one. Off unless an administrator turns it on."),
		O("upgrade", upgrade, "The last upgrade of the server. Absent when no upgrade ran."),
		F("canUpgrade", Bool, "Whether the server has the upgrade unit `magpie server install` puts in place."))
	b.Service(0, "Server", "The server itself.").
		Method(0, "status", Unit, info, "The version the server runs, and what the last release check found.", idem).
		Method(1, "checkRelease", Unit, info, "Reads the release source now, and answers what it found.", manage, errs(unavailable)).
		Method(2, "setAutoUpgrade", Bool, info, "Turns upgrading the server by itself on or off.", manage).
		Method(3, "upgrade", upgradeRequest, JobRef, "Upgrades the server to a release: fetches it, checks it against the release's SHA256SUMS and their signature, dumps the database when Magpie runs it, replaces the program keeping the one before, restarts and rolls back the program and the database if the new one does not come up healthy. The job streams its log until the server restarts, which ends it; status then answers how the upgrade came out.", manage, errs(precondition, invalid, unavailable))
}
