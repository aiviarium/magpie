package interfaces

import . "github.com/aiviarium/magpie/interfaces/idl"

// magpie.accounts@1: the accounts of Magpie's own sign-in, served only
// while it is on (clients check with api.has). Where another identity
// provider signs people in, it administers them; here Magpie does.
func accountsDef(b *Builder) {
	role := b.Enum(128, "Role", "What an account may do: its groups at the hub.",
		E(128, "admin", "Administers Magpie: in group admin and member of the issuer."),
		E(129, "member", "Uses Magpie: in group member of the issuer."))
	account := b.Struct(129, "Account", "A person Magpie's sign-in signs in. Its id is their user record's.",
		F("id", UserId, "Their id."),
		F("name", String, "Their name."),
		O("email", String, "Their email address."),
		F("role", role, "Their role."),
		F("active", Bool, "Whether they may sign in: false until their invite is used, and after deactivation."),
		O("locked", Time, "Until when password sign-in is paused after failed attempts."),
		F("createdAt", Time, "When they were invited."),
		O("lastSignIn", Time, "When they last signed in."))
	kind := b.Enum(130, "CredentialKind", "A way to sign in.",
		E(130, "passkey", "A passkey."),
		E(131, "password", "A password."))
	credential := b.Struct(131, "Credential", "A way the caller signs in.",
		F("id", String, "Its id: a passkey's credential id in base64url, or password."),
		F("kind", kind, "What it is."),
		F("name", String, "Its name."),
		F("createdAt", Time, "When it was added."),
		O("lastUsed", Time, "When it last signed in."))
	invited := b.Struct(132, "Invited", "A link made for an account.",
		F("account", account, "The account."),
		F("link", String, "The link, which works once. Its secret is in the fragment."),
		F("expiresAt", Time, "When it expires."))
	query := b.Struct(133, "AccountQuery", "Which accounts.",
		O("text", String, "Words in their name, login or email address."),
		F("includeInactive", Bool, "Also those who may not sign in."),
		pageLimit, pageAfter)
	page := b.Struct(134, "AccountPage", "A page of accounts.",
		F("accounts", List(account), "The accounts."),
		pageNext)
	invite := b.Struct(135, "AccountInvite", "An invite to make.",
		O("name", String, "The person's name, which they may change when they use the link."),
		O("email", String, "Their email address."),
		F("role", role, "Their role."),
		O("hours", Uint, "How long the link lasts: 7 days without, at most 30 days."))
	setRole := b.Struct(136, "SetRole", "Changing an account's role.",
		F("id", UserId, "The account."),
		F("role", role, "Its new role."))
	setActive := b.Struct(137, "SetActive", "Letting an account sign in, or not.",
		F("id", UserId, "The account."),
		F("active", Bool, "Whether it may."))
	link := b.Struct(138, "CredentialLink", "A link that adds a way to sign in.",
		F("link", String, "The link, which works once. Its secret is in the fragment."),
		F("expiresAt", Time, "When it expires: 10 minutes after it is made."))
	b.Service(0, "Accounts", "The accounts, for administrators.").
		Method(0, "list", query, page, "The accounts, oldest first.", manage, idem).
		Method(1, "get", UserId, account, "One account.", manage, idem, errs(notFound)).
		Method(2, "invite", invite, invited, "Makes an account, inactive until the link it answers is used.", manage, errs(invalid, exists)).
		Method(3, "resetSignIn", UserId, invited, "Ends an account's sessions and refresh tokens and answers a link, lasting 24 hours, that replaces its ways to sign in.", manage, errs(notFound)).
		Method(4, "setRole", setRole, account, "Changes an account's role. The last active administrator stays one.", manage, idem, errs(notFound, precondition)).
		Method(5, "setActive", setActive, account, "Lets an account sign in, or stops it and ends its sessions and refresh tokens. The last active administrator stays active, and an account without a way to sign in cannot be activated.", manage, idem, errs(notFound, precondition)).
		Method(6, "unlock", UserId, account, "Ends a pause of password sign-in after failed attempts.", manage, idem, errs(notFound)).
		Method(7, "remove", UserId, Unit, "Removes an account with its ways to sign in and its sessions. Its user record stays, disabled, so history keeps its name. The last active administrator stays.", manage, idem, errs(notFound, precondition))
	b.Service(1, "Me", "The caller's own ways to sign in.").
		Method(10, "credentials", Unit, List(credential), "The caller's ways to sign in.", idem).
		Method(11, "removeCredential", String, Unit, "Removes one of the caller's ways to sign in. The last one stays.", idem, errs(notFound, precondition)).
		Method(12, "addCredentialLink", Unit, link, "A link that adds a passkey or password to the caller's account. WebAuthn binds a passkey to the issuer's origin, so the client opens the link there.", errs(notFound))
}
