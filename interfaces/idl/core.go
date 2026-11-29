package idl

// The core library: types 64-127 and sigils 64-127, with the same IDs and
// shapes in every Rookery interface, so a client decodes an id, a job
// reference or an error detail the same way whichever facet sent it. An
// interface carries only those its services reach.
//
// Add new core types at the next free ID. Never change or reuse one.

// Type IDs of the core library.
const (
	TPrincipal     uint64 = 64
	TUri           uint64 = 65
	TCursor        uint64 = 66
	TLabels        uint64 = 67
	THostId        uint64 = 68
	TJobId         uint64 = 69
	TUserId        uint64 = 70
	TSpaceId       uint64 = 71
	TResourceId    uint64 = 72
	TProvisionerId uint64 = 73
	TRecordId      uint64 = 74
	TBlobId        uint64 = 75
	TLevel         uint64 = 76
	TGrant         uint64 = 77
	TJobRef        uint64 = 78
	TValue         uint64 = 79
	TValueMap      uint64 = 80
	TProblem       uint64 = 81
	TErrorDetail   uint64 = 82
	TPrecondition  uint64 = 83
	TConflict      uint64 = 84
	TMissing       uint64 = 85
	TDenied        uint64 = 86
	TRetry         uint64 = 87
	TFailure       uint64 = 88
	TLogLevel      uint64 = 89
	TLogItem       uint64 = 90
	TEndpoint      uint64 = 91
	TProtocol      uint64 = 92
	TArgument      uint64 = 93
	TArgumentKind  uint64 = 94
	TActionInfo    uint64 = 95
	TActionResult  uint64 = 96
	TProgress      uint64 = 97
	TPluginId      uint64 = 98
)

// References to the core types, for use in definitions.
var (
	Principal     = Named(TPrincipal)
	Uri           = Named(TUri)
	Cursor        = Named(TCursor)
	Labels        = Named(TLabels)
	HostId        = Named(THostId)
	JobId         = Named(TJobId)
	UserId        = Named(TUserId)
	SpaceId       = Named(TSpaceId)
	ResourceId    = Named(TResourceId)
	ProvisionerId = Named(TProvisionerId)
	RecordId      = Named(TRecordId)
	BlobId        = Named(TBlobId)
	LevelT        = Named(TLevel)
	Grant         = Named(TGrant)
	JobRef        = Named(TJobRef)
	ValueT        = Named(TValue)
	ValueMap      = Named(TValueMap)
	Problem       = Named(TProblem)
	ErrorDetail   = Named(TErrorDetail)
	Precondition  = Named(TPrecondition)
	Failure       = Named(TFailure)
	LogLevel      = Named(TLogLevel)
	LogItem       = Named(TLogItem)
	Endpoint      = Named(TEndpoint)
	Argument      = Named(TArgument)
	ActionInfo    = Named(TActionInfo)
	ActionResult  = Named(TActionResult)
	Progress      = Named(TProgress)
	PluginId      = Named(TPluginId)
)

// Sigils of the core library's enums.
const (
	SLevelView   uint64 = 64
	SLevelUse    uint64 = 65
	SLevelManage uint64 = 66
)

func core(b *Builder) {
	b.Alias(TPrincipal, "Principal", "Who acts or is granted: user:<sub>, group:<id> or node:<id>, and * for everyone in a grant (core 10.4).", String)
	b.Alias(TUri, "Uri", "A resource or an entity, as scheme://id, such as host://<32 hex digits> or notes.note://<id>.", String)
	b.Alias(TCursor, "Cursor", "An opaque position in a list or a stream. Pass it back as it is.", Bytes)
	b.Alias(TLabels, "Labels", "Free key-value labels.", Map(String, String))
	b.Alias(THostId, "HostId", "A host's id, a UUIDv7. Its 32 hex digits name the host's node, host.<hex>.", UUID)
	b.Alias(TJobId, "JobId", "A job's id, a UUIDv7.", UUID)
	b.Alias(TUserId, "UserId", "A person's or a service account's id in Rookery, a UUIDv7.", UUID)
	b.Alias(TSpaceId, "SpaceId", "A space's id, a UUIDv7.", UUID)
	b.Alias(TResourceId, "ResourceId", "The id of something a provisioner made, a UUIDv7.", UUID)
	b.Alias(TProvisionerId, "ProvisionerId", "A registered provisioner's id, a UUIDv7.", UUID)
	b.Alias(TRecordId, "RecordId", "A row's id in a collection, a UUIDv7.", UUID)
	b.Alias(TBlobId, "BlobId", "A blob's id, a UUIDv7.", UUID)
	b.Alias(TPluginId, "PluginId", "A plugin's id, such as incus: lowercase letters, digits and -.", String)
	b.Enum(TLevel, "Level", "A level on a resource. Each includes the ones before it.",
		E(SLevelView, "view", "See it and its state."),
		E(SLevelUse, "use", "Work with it: open sessions, read and write its data."),
		E(SLevelManage, "manage", "Change it, act on it as root, and grant levels on it."))
	b.Struct(TGrant, "Grant", "A level a principal holds on a resource.",
		F("principal", Principal, "Who holds it."),
		F("resource", Uri, "What it is on."),
		F("level", LevelT, "The level."),
		F("createdAt", Time, "When it was granted."),
		F("createdBy", Principal, "Who granted it."))
	b.Struct(TJobRef, "JobRef", "A job that a method started. Follow it with rookery.jobs Jobs.watch.",
		F("id", JobId, "The job's id."),
		F("kind", String, "What the job does, such as apply or resource.create."),
		O("subject", Uri, "What the job works on, such as host://<hex>."))
	b.Union(TValue, "Value", "A value whose type is known only at run time, like JSON with bytes, times and ids.",
		V("null", Unit, "No value."),
		V("bool", Bool, "true or false."),
		V("int", Int, "A signed 64-bit integer."),
		V("float", Float, "A 64-bit float."),
		V("text", String, "A text string."),
		V("bytes", Bytes, "A byte string."),
		V("time", Time, "A point in time."),
		V("uuid", UUID, "A UUID."),
		V("list", List(ValueT), "A list of values."),
		V("map", ValueMap, "Values by name."))
	b.Alias(TValueMap, "ValueMap", "Values by name.", Map(String, ValueT))
	b.Struct(TProblem, "Problem", "One thing wrong with an input.",
		F("path", List(String), "Where it is, as field names and list indexes from the input's root, such as [\"ops\", \"3\", \"values\", \"title\"]."),
		F("message", String, "What is wrong, and what to change."),
		O("code", String, "A stable code for programs, such as required or too_long."))
	b.Union(TErrorDetail, "ErrorDetail", "The typed details of an error. It travels in Error.details as the dynamic value [82, detail].",
		V("problems", List(Problem), "invalid_argument: what is wrong with the input."),
		V("precondition", Precondition, "failed_precondition: the state that is missing, and how to get there."),
		V("conflict", Named(TConflict), "aborted or already_exists: what the input conflicts with."),
		V("missing", Named(TMissing), "not_found: what was not found."),
		V("denied", Named(TDenied), "permission_denied: the level that is needed."),
		V("retry", Named(TRetry), "resource_exhausted or unavailable: when to try again."))
	b.Struct(TPrecondition, "Precondition", "A state that a call needs and that is not there.",
		F("reason", String, "A stable dotted code, such as host.offline or provisioner.holds_resources."),
		F("message", String, "What is wrong, for a person."),
		O("fix", String, "What to do next: a command, or the method to call."))
	b.Struct(TConflict, "Conflict", "What an input conflicts with.",
		O("revision", Uint, "The revision that is current now."),
		O("holder", Principal, "Who holds the lock or lease."),
		O("existing", String, "The id or name of what already exists."))
	b.Struct(TMissing, "Missing", "What was not found.",
		F("kind", String, "What kind of thing, such as host or job."),
		F("id", String, "The id or name that was asked for."))
	b.Struct(TDenied, "Denied", "The level a call needs.",
		O("resource", Uri, "The resource it needs it on."),
		F("need", LevelT, "The level it needs."))
	b.Struct(TRetry, "Retry", "When a call may be tried again.",
		F("afterMs", Uint, "Milliseconds to wait first."))
	b.Struct(TFailure, "Failure", "An error as data, for results that report failures, such as a job's or one item of a batch.",
		F("status", Uint, "A core status code (core 8)."),
		F("message", String, "What went wrong."),
		O("detail", ErrorDetail, "Typed details."))
	b.Enum(TLogLevel, "LogLevel", "How much a log item matters.",
		E(67, "debug", "Detail for debugging."),
		E(68, "info", "Normal progress."),
		E(69, "warn", "Something to look at."),
		E(70, "error", "Something failed."))
	b.Struct(TLogItem, "LogItem", "One item of a log: a job's, an apply's, a provisioner's.",
		F("seq", Uint, "Its position in the log, from 1. Pass it as after to read on from it."),
		F("at", Time, "When it was written."),
		F("level", LogLevel, "How much it matters."),
		F("text", String, "The line, without its newline."),
		O("fields", ValueMap, "Structured data that goes with it, such as the task of an apply."))
	b.Enum(TProtocol, "Protocol", "A transport protocol.",
		E(71, "tcp", "TCP."),
		E(72, "udp", "UDP."))
	b.Struct(TEndpoint, "Endpoint", "Where something is reached on the network.",
		F("name", String, "Unique within its resource: lowercase letters, digits, -, _ and ., up to 63."),
		F("address", String, "An IP address or a DNS name, as the machine that dials sees it."),
		F("port", Uint, "1 to 65535."),
		F("protocol", Named(TProtocol), "tcp or udp."),
		O("hint", String, "What speaks there, such as http or postgres. For people."))
	b.Enum(TArgumentKind, "ArgumentKind", "What kind of value an argument takes.",
		E(73, "text", "One line of text."),
		E(74, "longText", "Several lines of text."),
		E(75, "secret", "Text that is never shown or logged."),
		E(76, "number", "A number."),
		E(77, "boolean", "Yes or no."),
		E(78, "choice", "One of choices."),
		E(79, "size", "A size with its unit, such as 8GiB."),
		E(80, "path", "A path on the machine it runs on."),
		E(81, "list", "A list of text values."))
	b.Struct(TArgument, "Argument", "One value an action or a provisioner takes.",
		F("name", String, "Its name, as a key of the arguments."),
		F("label", String, "Its name for people."),
		O("description", String, "What it means."),
		F("kind", Named(TArgumentKind), "What kind of value it takes."),
		F("required", Bool, "Whether it must be given."),
		O("default", ValueT, "Its value when it is not given."),
		O("choices", List(ValueT), "The values it takes, when there is a fixed set."))
	b.Struct(TActionInfo, "ActionInfo", "Something that can be done to a host, a provisioner or a resource.",
		F("name", String, "Its name, to run it by."),
		F("label", String, "Its name for people."),
		O("description", String, "What it does."),
		F("arguments", List(Argument), "What it takes."),
		F("level", LevelT, "The level it needs."),
		F("changes", Bool, "Whether it changes something. One that does runs as a job."),
		O("confirm", String, "A question to ask a person before running it."),
		O("unavailable", Precondition, "Why it cannot run now. Absent when it can."))
	b.Union(TActionResult, "ActionResult", "What running an action gave.",
		V("job", JobRef, "The job of an action that changes something."),
		V("value", ValueT, "The answer of an action that only reads."))
	b.Struct(TProgress, "Progress", "How far some work is.",
		F("done", Uint, "Units done."),
		O("total", Uint, "Units in all, when known."),
		O("note", String, "What it is doing now."))
}
