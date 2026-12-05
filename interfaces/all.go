package interfaces

// The interfaces, in the order of the reference.
var (
	// Access is grants on resources.
	Access = define("rookery.access", "1.0.0", "rookery.access on node rookery",
		"Grants of view, use and manage on resources and records, with inheritance, and the caller's own levels.",
		accessDef)
	// Data is rows of collections and live queries.
	Data = define("rookery.data", "2.0.0", "rookery.data on node rookery",
		"Rows of the collections plugins declare, queried with structured filters, aggregates, history and batches; live queries and change feeds as streams.",
		dataDef)
	// Spaces is spaces.
	Spaces = define("rookery.spaces", "1.0.0", "rookery.spaces on node rookery",
		"Spaces, the shared places rows, documents and entities live in, and the kinds plugins contribute.",
		spacesDef)
	// Entities is entities by URI.
	Entities = define("rookery.entities", "1.0.0", "rookery.entities on node rookery",
		"The things plugins register by URI so others can resolve, search, read and reference them.",
		entitiesDef)
	// Documents is documents edited together.
	Documents = define("rookery.documents", "1.0.0", "rookery.documents on node rookery",
		"Documents people edit together: records, content as Markdown, ProseMirror JSON or text, server-side edits, live Yjs sync as byte streams, and saved versions.",
		documentsDef)
	// Issues is the issues of projects and teams.
	Issues = define("rookery.issues", "1.0.0", "rookery.issues on node rookery",
		"The issues of spaces with a key, such as projects and teams: numbered by the key, with workflow states from the space's settings, priorities, assignees, labels, estimates, due dates, cycles, sub-issues and relations, a manual order for boards, saved views, comments, activity, descriptions as documents, issue:// entities, notifications and a live watch.",
		issuesDef)
	// Messages is channels and conversations.
	Messages = define("rookery.messages", "1.2.0", "rookery.messages on node rookery",
		"Conversations people write in: channels of spaces, direct and group conversations, threads, edits, deletes, reactions, mentions that notify, read state and unread counts, attachments as blobs, retention, message:// entities, a conversation inbox stream and a live watch.",
		messagesDef)
	// Sources is repositories, change requests, statuses, actions and
	// timelines.
	Sources = define("rookery.sources", "1.3.0", "rookery.sources on node rookery",
		"What Rookery keeps about code, whichever provider holds it: repositories registered as a rookery.vcs@1 facet and a locator, change requests, statuses any plugin sets, actions plugins offer and people run, and a timeline of events. Workflows such as merge queues are plugins built on these.",
		sourcesDef)
	// Storage is stored values by key.
	Storage = define("rookery.storage", "1.0.0", "rookery.storage on node rookery",
		"Values by key with revisions, for a namespace's own state, globally, per space or per person.",
		storageDef)
	// Settings is declared settings.
	Settings = define("rookery.settings", "1.1.0", "rookery.settings on node rookery",
		"Settings that plugins and Rookery declare, resolving from the person, the space, the installation and the default.",
		settingsDef)
	// Secrets is sealed secrets.
	Secrets = define("rookery.secrets", "1.0.0", "rookery.secrets on node rookery",
		"Secrets sealed at rest, globally for a namespace or for one person.",
		secretsDef)
	// Blobs is files by id.
	Blobs = define("rookery.blobs", "1.0.0", "rookery.blobs on node rookery",
		"Files kept by id and hash, sent and read as byte streams.",
		blobsDef)
	// Jobs is jobs and leases.
	Jobs = define("rookery.jobs", "1.0.0", "rookery.jobs on node rookery",
		"Jobs and how to follow them, and leases with fences.",
		jobsDef)
	// Topics is durable topics.
	Topics = define("rookery.topics", "1.0.0", "rookery.topics on node rookery",
		"Durable topics with subscriptions, acknowledgements in a bidirectional stream, and dead letters.",
		topicsDef)
	// Events is events at most once.
	Events = define("rookery.events", "1.0.0", "rookery.events on node rookery",
		"Events delivered at most once to whoever listens now.",
		eventsDef)
	// Notify is people's inboxes.
	Notify = define("rookery.notify", "1.0.0", "rookery.notify on node rookery",
		"Notifications in a person's inbox, answers, preferences, and a stream of new ones.",
		notifyDef)
	// Audit is the audit record.
	Audit = define("rookery.audit", "1.0.0", "rookery.audit on node rookery",
		"The record of what was done, by whom, to what.",
		auditDef)
	// Users is people and groups.
	Users = define("rookery.users", "1.1.0", "rookery.users on node rookery",
		"The people who sign in, and the groups grants can name.",
		usersDef)
)
