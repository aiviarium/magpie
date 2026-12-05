package interfaces

import . "github.com/aiviarium/magpie/interfaces/idl"

// magpie.users@1: the people who sign in to Magpie and the groups that
// grants can name. Sign-in itself is the hub's, not an interface. The
// built-in group admins holds manage on the installation. People set
// their own names here: the hub passes on only the principal and groups.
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
		F("builtin", Bool, "Whether Magpie made it, such as admins."),
		F("members", Uint, "How many are in it."))
	createGroup := b.Struct(136, "CreateGroup", "A group to make.",
		F("name", String, "Its name."),
		O("description", String, "What it is for."))
	membership := b.Struct(137, "Membership", "A person in a group.",
		F("group", groupId, "The group."),
		F("user", UserId, "The person."))
	profile := b.Struct(148, "ProfileUpdate", "Changes to the caller's own profile. Absent fields stay.",
		O("name", String, "A new name: 1 to 200 characters, not only spaces."),
		O("handle", String, "A new handle: 2 to 32 lowercase letters, digits, dots, dashes and underscores. Empty takes it away."),
		O("pronouns", String, "New pronouns. Empty takes them away."),
		O("avatar", BlobId, "A new picture: a PNG, JPEG, WebP or GIF blob of at most 1 MiB the caller put. Everyone on the server may read it while it is their picture."),
		O("removeAvatar", Bool, "Take the picture away."))
	ensure := b.Struct(149, "EnsureUser", "A person to record before they first sign in.",
		F("principal", Principal, "Their principal: user:<subject>@<issuer id>."),
		O("name", String, "Their name, until they set their own."),
		O("email", String, "Their email address."))
	b.Service(0, "Users", "People.").
		Method(0, "me", Unit, me, "The caller, with whether they are an administrator.", idem).
		Method(1, "list", query, page, "The people of the installation.", idem).
		Method(2, "get", UserId, user, "One person.", idem, errs(notFound)).
		Method(3, "search", search, List(user), "People whose handle, name or email address match some words: handles first, then names that start with them. Guests from other hubs who were let into a space the caller can view come after. A guest caller finds only the people of the spaces they can view.", idem).
		Method(4, "setDisabled", disable, user, "Lets a person sign in, or stops them and ends their sessions.", manage, idem, errs(notFound, precondition)).
		Method(5, "updateMe", profile, user, "Changes the caller's own name, handle, pronouns or picture.", idem, errs(invalid, exists)).
		Method(6, "ensure", ensure, user, "Makes the record of a person who has not signed in yet, such as someone just invited at their identity provider, so they can be put in groups; their first sign-in finds it by principal. A record that exists is answered as it is.", manage, idem, errs(invalid))
	b.Service(1, "Groups", "Groups of people.").
		Method(10, "groups", Unit, List(group), "The groups.", idem).
		Method(11, "createGroup", createGroup, group, "Makes a group.", manage, errs(invalid, exists)).
		Method(12, "deleteGroup", groupId, Unit, "Removes a group and the grants that name it. Built-in groups stay.", manage, idem, errs(precondition)).
		Method(13, "addMember", membership, Unit, "Puts a person in a group.", manage, idem, errs(notFound)).
		Method(14, "removeMember", membership, Unit, "Takes a person out of a group. The last administrator stays.", manage, idem, errs(precondition)).
		Method(15, "members", groupId, List(user), "The people in a group.", idem, errs(notFound))
}
