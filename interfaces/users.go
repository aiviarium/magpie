package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// rookery.users@1: the people who sign in to Rookery and the groups that
// grants can name. Sign-in itself is the hub's, not an interface. The
// built-in group admins holds manage on the installation. Directory
// manages the accounts at the identity provider, when Rookery can (with
// Zitadel, not with another OIDC provider); access stays Rookery's
// groups and grants.
func usersDef(b *Builder) {
	groupId := b.Alias(128, "GroupId", "A group's id, a UUIDv7.", UUID)
	user := b.Struct(129, "User", "A person.",
		F("id", UserId, "Their id."),
		F("principal", Principal, "Their principal, which grants name."),
		F("name", String, "Their name."),
		O("email", String, "Their email address."),
		O("avatar", BlobId, "Their picture."),
		F("disabled", Bool, "Whether they may sign in."),
		F("groups", List(groupId), "The groups they are in."),
		F("createdAt", Time, "When they first signed in, or were invited."),
		O("lastSeenAt", Time, "When they last made a call."),
		O("login", String, "How they sign in at the identity provider, such as ada@example.com."),
		O("handle", String, "What @mentions call them: lowercase, unique."),
		O("pronouns", String, "How they would like to be referred to."),
		O("hub", String, "For a guest from another hub (principal peer:<hub>/user:<sub>), that hub. A guest has no record here: their id is made from their principal, and they have no personal settings."))
	me := b.Struct(130, "Me", "The caller.",
		F("user", user, "The caller."),
		F("admin", Bool, "Whether they are in admins."),
		F("personalSpace", SpaceId, "Their personal space."))
	query := b.Struct(131, "UserQuery", "Which people.",
		F("includeDisabled", Bool, "Also those who may not sign in."),
		pageLimit, pageAfter)
	page := b.Struct(132, "UserPage", "A page of people.",
		F("users", List(user), "The people."),
		pageNext)
	search := b.Struct(133, "UserSearch", "People to find, such as for a mention.",
		F("text", String, "Words in their handle, name or email address."),
		O("limit", Uint, "At most this many. 10 by default."))
	disable := b.Struct(134, "SetDisabled", "Letting a person sign in, or not.",
		F("id", UserId, "The person."),
		F("disabled", Bool, "Whether they may not."))
	group := b.Struct(135, "Group", "A group.",
		F("id", groupId, "Its id."),
		F("principal", Principal, "Its principal, which grants name."),
		F("name", String, "Its name."),
		O("description", String, "What it is for."),
		F("builtin", Bool, "Whether Rookery made it, such as admins."),
		F("members", Uint, "How many are in it."))
	createGroup := b.Struct(136, "CreateGroup", "A group to make.",
		F("name", String, "Its name."),
		O("description", String, "What it is for."))
	membership := b.Struct(137, "Membership", "A person in a group.",
		F("group", groupId, "The group."),
		F("user", UserId, "The person."))
	accountState := b.Enum(138, "AccountState", "Where an account at the identity provider is. Readers treat values they don't know as inactive.",
		E(128, "active", "May sign in."),
		E(129, "inactive", "Deactivated: may not sign in."),
		E(130, "initial", "Invited, and has not set up a password yet."),
		E(131, "locked", "Locked by too many wrong passwords."))
	account := b.Struct(139, "Account", "A person or service account at the identity provider.",
		F("subject", String, "Their id there, the subject of their tokens."),
		F("principal", Principal, "Their principal, user:<subject>."),
		F("name", String, "Their display name."),
		F("login", String, "How they sign in, such as ada@example.com."),
		O("email", String, "Their email address."),
		F("state", accountState, "Where the account is."),
		F("machine", Bool, "A service account, not a person."),
		O("user", user, "Rookery's record of them, once they signed in or were invited."))
	directory := b.Struct(140, "Directory", "Whether people can be managed here.",
		F("available", Bool, "Whether Rookery manages the identity provider's accounts."),
		O("provider", String, "The provider, such as Zitadel."),
		O("reason", String, "Why not, when it does not."))
	accountQuery := b.Struct(141, "AccountQuery", "Which accounts.", pageLimit, pageAfter)
	accountPage := b.Struct(142, "AccountPage", "A page of accounts.",
		F("accounts", List(account), "The accounts."),
		pageNext)
	invite := b.Struct(143, "Invite", "A person to add.",
		F("email", String, "Their email address, which is also how they sign in."),
		F("name", String, "Their name."),
		F("groups", List(groupId), "Rookery groups to put them in."),
		F("mail", Bool, "Have the provider email the invitation; it needs mail set up there. Otherwise the answer holds a link to pass on."))
	invited := b.Struct(144, "Invited", "A person added.",
		F("account", account, "Their account."),
		O("link", String, "A one-time link that sets the account up, to pass on; absent when it was mailed."))
	setActive := b.Struct(145, "SetActive", "Deactivating an account, or reactivating it.",
		F("subject", String, "The account."),
		F("active", Bool, "Whether it may sign in."))
	reset := b.Struct(146, "PasswordReset", "A password reset to start.",
		F("subject", String, "The account."),
		F("mail", Bool, "Have the provider email the link. Otherwise the answer holds it."))
	resetStarted := b.Struct(147, "ResetStarted", "A password reset started.",
		O("link", String, "A one-time link that sets a new password, to pass on; absent when it was mailed."))
	profile := b.Struct(148, "ProfileUpdate", "Changes to the caller's own profile. Absent fields stay.",
		O("handle", String, "A new handle: 2 to 32 lowercase letters, digits, dots, dashes and underscores. Empty takes it away."),
		O("pronouns", String, "New pronouns. Empty takes them away."),
		O("avatar", BlobId, "A new picture: a PNG, JPEG, WebP or GIF blob of at most 1 MiB the caller put. Everyone on the server may read it while it is their picture."),
		O("removeAvatar", Bool, "Take the picture away."))
	b.Service(0, "Users", "People.").
		Method(0, "me", Unit, me, "The caller, with whether they are an administrator.", idem).
		Method(1, "list", query, page, "The people of the installation.", idem).
		Method(2, "get", UserId, user, "One person.", idem, errs(notFound)).
		Method(3, "search", search, List(user), "People whose handle, name or email address match some words: handles first, then names that start with them. Guests from other hubs who were let into a space the caller can view come after. A guest caller finds only the people of the spaces they can view.", idem).
		Method(4, "setDisabled", disable, user, "Lets a person sign in, or stops them and ends their sessions.", manage, idem, errs(notFound, precondition)).
		Method(5, "updateMe", profile, user, "Changes the caller's own handle, pronouns or picture.", idem, errs(invalid, exists))
	b.Service(1, "Groups", "Groups of people.").
		Method(10, "groups", Unit, List(group), "The groups.", idem).
		Method(11, "createGroup", createGroup, group, "Makes a group.", manage, errs(invalid, exists)).
		Method(12, "deleteGroup", groupId, Unit, "Removes a group and the grants that name it. Built-in groups stay.", manage, idem, errs(precondition)).
		Method(13, "addMember", membership, Unit, "Puts a person in a group.", manage, idem, errs(notFound)).
		Method(14, "removeMember", membership, Unit, "Takes a person out of a group. The last administrator stays.", manage, idem, errs(precondition)).
		Method(15, "members", groupId, List(user), "The people in a group.", idem, errs(notFound))
	b.Service(2, "Directory", "The accounts at the identity provider, for administrators.").
		Method(20, "directory", Unit, directory, "Whether Rookery manages the provider's accounts, and which provider.", manage, idem).
		Method(21, "accounts", accountQuery, accountPage, "The provider's accounts, those who never signed in too, with Rookery's record of each.", manage, idem, errs(unavailable)).
		Method(22, "invite", invite, invited, "Adds a person at the provider, and to Rookery with their groups.", manage, errs(invalid, exists, notFound, unavailable)).
		Method(23, "setActive", setActive, account, "Deactivates an account, which also stops them in Rookery, or reactivates it.", manage, idem, errs(notFound, precondition, unavailable)).
		Method(24, "remove", String, Unit, "Removes an account at the provider; Rookery's record stays, disabled.", manage, idem, errs(notFound, precondition, unavailable)).
		Method(25, "resetPassword", reset, resetStarted, "Starts a password reset.", manage, errs(notFound, precondition, unavailable))
}
