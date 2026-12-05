package interfaces

import "github.com/aiviarium/sparrow/go/directoryiface"

// The interfaces, in the order of the reference.
var (
	// Access is grants on resources.
	Access = define("magpie.access", "1.0.0", "magpie.access on node magpie",
		"Grants of view, use and manage on resources and records, with inheritance, and the caller's own levels.",
		accessDef)
	// Apps is what apps declare.
	Apps = define("magpie.apps", "1.0.0", "magpie.apps on node magpie",
		"What apps declare about themselves: their collections, kinds of space and settings, in one idempotent declaration with a version.",
		appsDef)
	// Data is rows of collections and live queries.
	Data = define("magpie.data", "1.0.0", "magpie.data on node magpie",
		"Rows of the collections apps declare, queried with structured filters, aggregates, history and batches; live queries and change feeds as streams.",
		dataDef)
	// Spaces is spaces.
	Spaces = define("magpie.spaces", "1.0.0", "magpie.spaces on node magpie",
		"Spaces, the shared places rows, documents and entities live in, and the kinds apps contribute.",
		spacesDef)
	// Entities is entities by URI.
	Entities = define("magpie.entities", "1.0.0", "magpie.entities on node magpie",
		"The things apps register by URI so others can resolve, search, read and reference them.",
		entitiesDef)
	// Documents is documents edited together.
	Documents = define("magpie.documents", "1.0.0", "magpie.documents on node magpie",
		"Documents people edit together: records, content as Markdown, ProseMirror JSON or text, server-side edits, live Yjs sync as byte streams, and saved versions.",
		documentsDef)
	// Issues is the issues of projects and teams.
	Issues = define("magpie.issues", "1.0.0", "magpie.issues on node magpie",
		"The issues of spaces with a key, such as projects and teams: numbered by the key, with workflow states from the space's settings, priorities, assignees, labels, estimates, due dates, cycles, sub-issues and relations, a manual order for boards, saved views, comments, activity, descriptions as documents, issue:// entities, notifications and a live watch.",
		issuesDef)
	// Messages is channels and conversations.
	Messages = define("magpie.messages", "1.0.0", "magpie.messages on node magpie",
		"Conversations people write in: channels of spaces, direct and group conversations, threads, edits, deletes, reactions, mentions that notify, read state and unread counts, attachments as blobs, retention, message:// entities, a conversation inbox stream and a live watch.",
		messagesDef)
	// Sources is repositories, change requests, statuses, actions and
	// timelines.
	Sources = define("magpie.sources", "1.0.0", "magpie.sources on node magpie",
		"What Magpie keeps about code, whichever provider holds it: repositories registered as a version-control facet and a locator, change requests, statuses any app sets, actions apps offer and people run, and a timeline of events. Workflows such as merge queues are apps built on these.",
		sourcesDef)
	// Storage is stored values by key.
	Storage = define("magpie.storage", "1.0.0", "magpie.storage on node magpie",
		"Values by key with revisions, for a namespace's own state, globally, per space or per person.",
		storageDef)
	// Settings is declared settings.
	Settings = define("magpie.settings", "1.0.0", "magpie.settings on node magpie",
		"Settings that apps and Magpie declare, resolving from the person, the space, the installation and the default.",
		settingsDef)
	// Secrets is sealed secrets.
	Secrets = define("magpie.secrets", "1.0.0", "magpie.secrets on node magpie",
		"Secrets sealed at rest, globally for a namespace or for one person.",
		secretsDef)
	// Blobs is files by id.
	Blobs = define("magpie.blobs", "1.0.0", "magpie.blobs on node magpie",
		"Files kept by id and hash, sent and read as byte streams.",
		blobsDef)
	// Jobs is jobs and leases.
	Jobs = define("magpie.jobs", "1.0.0", "magpie.jobs on node magpie",
		"Jobs and how to follow them, and leases with fences.",
		jobsDef)
	// Topics is durable topics.
	Topics = define("magpie.topics", "1.0.0", "magpie.topics on node magpie",
		"Durable topics with subscriptions, acknowledgements in a bidirectional stream, and dead letters.",
		topicsDef)
	// Events is events at most once.
	Events = define("magpie.events", "1.0.0", "magpie.events on node magpie",
		"Events delivered at most once to whoever listens now.",
		eventsDef)
	// Notify is people's inboxes.
	Notify = define("magpie.notify", "1.0.0", "magpie.notify on node magpie",
		"Notifications in a person's inbox, answers, preferences, and a stream of new ones.",
		notifyDef)
	// Audit is the audit record.
	Audit = define("magpie.audit", "1.0.0", "magpie.audit on node magpie",
		"The record of what was done, by whom, to what.",
		auditDef)
	// Users is people and groups.
	Users = define("magpie.users", "1.0.0", "magpie.users on node magpie",
		"The people who sign in, and the groups grants can name.",
		usersDef)
)

// Accounts is the accounts of Magpie's own sign-in.
var Accounts = define("magpie.accounts", "1.0.0", "magpie.accounts on node magpie, while Magpie's own sign-in is on",
	"The accounts of Magpie's own sign-in: invites, roles, deactivation, resets and the caller's own passkeys and password.", accountsDef)

// Server is the server itself and its upgrades.
var Server = define("magpie.server", "1.0.0", "magpie.server on node magpie",
	"The server itself: the version it runs, the newest release, and upgrades to it with rollback.", serverDef)

// Local is what only the local socket publishes.
var Local = defineInternal("magpie.local", "1.0.0", "magpie.local on the local socket",
	"This server's own state, for the command line on the server itself.", localDef)

// Directory is Sparrow's directory interface, which Magpie serves from its
// people records as facet magpie.directory.
var Directory = Foreign(directoryiface.Interface(), "magpie.directory on node magpie",
	"The names, pictures and groups of the people and groups Magpie knows.")
