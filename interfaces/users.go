package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// rookery.users@1: the people who sign in to Rookery and the groups that
// grants can name. Sign-in itself is the hub's, not an interface. The
// built-in group admins holds manage on the installation.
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
		F("createdAt", Time, "When they first signed in."),
		O("lastSeenAt", Time, "When they last made a call."))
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
		F("text", String, "Words in their name or email address."),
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
	b.Service(0, "Users", "People.").
		Method(0, "me", Unit, me, "The caller, with whether they are an administrator.", idem).
		Method(1, "list", query, page, "The people of the installation.", idem).
		Method(2, "get", UserId, user, "One person.", idem, errs(notFound)).
		Method(3, "search", search, List(user), "People whose name or email address match some words, best first.", idem).
		Method(4, "setDisabled", disable, user, "Lets a person sign in, or stops them and ends their sessions.", manage, idem, errs(notFound, precondition))
	b.Service(1, "Groups", "Groups of people.").
		Method(10, "groups", Unit, List(group), "The groups.", idem).
		Method(11, "createGroup", createGroup, group, "Makes a group.", manage, errs(invalid, exists)).
		Method(12, "deleteGroup", groupId, Unit, "Removes a group and the grants that name it. Built-in groups stay.", manage, idem, errs(precondition)).
		Method(13, "addMember", membership, Unit, "Puts a person in a group.", manage, idem, errs(notFound)).
		Method(14, "removeMember", membership, Unit, "Takes a person out of a group. The last administrator stays.", manage, idem, errs(precondition)).
		Method(15, "members", groupId, List(user), "The people in a group.", idem, errs(notFound))
}
