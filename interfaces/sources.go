package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// rookery.sources@1: what Rookery keeps about code, whichever provider
// holds it. A repository is registered as a rookery.vcs@1 facet and the
// provider's locator; callers read and change it at the provider. Rookery
// keeps the general parts any plugin builds on: change requests, statuses,
// actions and a timeline of events. A workflow, such as a merge queue, is
// a plugin made of these, not a method here.
//
// A repository in a space follows the space's grants; one in no space,
// its own. View reads, use proposes and reviews changes, comments, posts
// statuses and events and invokes actions, manage registers and changes
// the repository and others' change requests.
//
// A space also lists what it works from, its sources: repositories,
// folders on hosts and documents, in an order people set.
func sourcesDef(b *Builder) {
	repoId := b.Alias(128, "RepositoryId", "A registered repository's id, a UUIDv7.", UUID)
	changeId := b.Alias(129, "ChangeId", "A change request's id, a UUIDv7.", UUID)
	repository := b.Struct(130, "Repository", "A registered repository.",
		F("id", repoId, "Its id."),
		F("uri", Uri, "Its URI, as an entity: repository://<id>."),
		F("name", String, "Its name for people."),
		O("space", SpaceId, "The space it belongs to, such as a project."),
		F("provider", String, "The rookery.vcs@1 facet that holds it, such as host.<id>.vcs."),
		F("locator", String, "The provider's locator of it: the repo of every call to the provider."),
		F("description", String, "What it is."),
		F("createdAt", Time, "When it was registered."),
		F("createdBy", Principal, "Who registered it."),
		O("level", LevelT, "The caller's level on it."))
	newRepo := b.Struct(131, "RegisterRepository", "A repository to register.",
		F("name", String, "Its name for people."),
		O("space", SpaceId, "Its space. Absent: none, and it is the caller's."),
		F("provider", String, "The rookery.vcs@1 facet that holds it."),
		F("locator", String, "The provider's locator of it."),
		O("description", String, "What it is."))
	updRepo := b.Struct(132, "UpdateRepository", "Changes to a registered repository.",
		F("id", repoId, "The repository."),
		O("name", String, "A new name."),
		O("description", String, "A new description."),
		O("locator", String, "A new locator, as when it moved."))
	repoQuery := b.Struct(133, "RepositoryQuery", "Which repositories.",
		F("spaces", List(SpaceId), "Only those of these spaces. Empty: all the caller may view."))
	category := b.Enum(134, "ChangeCategory", "Where a change request stands, whatever its state is called.",
		E(128, "open", "Proposed, not yet merged or closed."),
		E(129, "merged", "Its changes landed."),
		E(130, "closed", "Closed without landing."))
	verdict := b.Enum(135, "Verdict", "What a review says.",
		E(131, "approved", "The change can land."),
		E(132, "changesRequested", "The change needs work first."),
		E(133, "commented", "A review with no verdict."))
	reviewer := b.Struct(136, "Reviewer", "Someone asked to review, or who reviewed.",
		F("principal", Principal, "Who."),
		O("verdict", verdict, "Their latest verdict."),
		O("at", Time, "When they gave it."))
	external := b.Struct(137, "External", "Where a change request lives outside Rookery, as a plugin mirrors it.",
		F("system", String, "The system, such as the plugin's id."),
		F("id", String, "Its id there."),
		O("url", String, "Where people see it."))
	change := b.Struct(138, "Change", "A change request: a proposal to land one branch or revision onto another.",
		F("id", changeId, "Its id."),
		F("uri", Uri, "Its URI, as an entity: change://<id>."),
		F("repository", repoId, "Its repository."),
		F("number", Uint, "Its number in the repository, from 1."),
		F("title", String, "One line."),
		F("description", String, "What it does, Markdown."),
		F("author", Principal, "Who proposed it."),
		F("source", String, "The branch or revision proposed."),
		F("target", String, "The branch it would land on."),
		O("sourceRevision", String, "The source's revision when last told."),
		F("state", String, "Its state as its provider or plugin names it, such as open, draft, queued or merged."),
		F("category", category, "Where it stands."),
		F("draft", Bool, "Whether it is still a draft."),
		F("reviewers", List(reviewer), "Who was asked to review, and who reviewed."),
		F("approvals", Uint, "How many reviewers' latest verdict is approved."),
		O("external", external, "Where it lives outside Rookery."),
		O("mergedRevision", String, "The revision it landed as."),
		F("createdAt", Time, "When it was proposed."),
		F("updatedAt", Time, "When it last changed."),
		O("closedAt", Time, "When it was merged or closed."))
	newChange := b.Struct(139, "CreateChange", "A change request to propose, or to mirror from elsewhere.",
		F("repository", repoId, "The repository."),
		F("title", String, "One line."),
		O("description", String, "What it does, Markdown."),
		F("source", String, "The branch or revision proposed."),
		F("target", String, "The branch it would land on."),
		O("sourceRevision", String, "The source's revision now."),
		F("reviewers", List(Principal), "Who to ask to review."),
		F("draft", Bool, "Whether it is a draft."),
		O("state", String, "Its state. Absent: draft or open."),
		O("category", category, "Where it stands. Absent: open."),
		O("external", external, "Where it lives outside Rookery. With one, the change request already mirrored from there is updated instead of a new one made."))
	updChange := b.Struct(140, "UpdateChange", "Changes to a change request. Absent fields stay.",
		F("id", changeId, "The change request."),
		O("title", String, "A new title."),
		O("description", String, "A new description."),
		O("source", String, "A new source."),
		O("target", String, "A new target."),
		O("sourceRevision", String, "The source's new revision."),
		O("state", String, "A new state."),
		O("category", category, "Where it now stands."),
		O("draft", Bool, "Whether it is a draft."),
		O("reviewers", List(Principal), "Who is asked to review, replacing the list. Verdicts of those who stay are kept."),
		O("mergedRevision", String, "The revision it landed as."))
	changeQuery := b.Struct(141, "ChangeQuery", "Which change requests, the most recently changed first.",
		F("repository", repoId, "The repository."),
		F("categories", List(category), "Only these. Empty: all."),
		O("author", Principal, "Only this person's."),
		O("reviewer", Principal, "Only those this person is asked to review."),
		pageLimit, pageAfter)
	changePage := b.Struct(142, "ChangePage", "A page of change requests.",
		F("changes", List(change), "The change requests."),
		pageNext)
	review := b.Struct(143, "Review", "A review of a change request.",
		F("change", changeId, "The change request."),
		F("verdict", verdict, "What it says."),
		O("body", String, "Why, Markdown."))
	newComment := b.Struct(144, "PostComment", "A comment on a change request.",
		F("change", changeId, "The change request."),
		F("body", String, "Markdown."),
		O("path", String, "The file it is about."),
		O("line", Uint, "The line of that file, from 1."),
		O("revision", String, "The revision the line is in."))
	comment := b.Struct(145, "Comment", "A comment on a change request.",
		F("id", UUID, "Its id."),
		F("change", changeId, "The change request."),
		F("author", Principal, "Who wrote it."),
		F("body", String, "Markdown."),
		O("path", String, "The file it is about."),
		O("line", Uint, "The line of that file."),
		O("revision", String, "The revision the line is in."),
		O("verdict", verdict, "The review it came with."),
		F("createdAt", Time, "When it was written."))
	targetKind := b.Enum(146, "TargetKind", "What a status, action or event is about.",
		E(134, "repository", "The repository."),
		E(135, "revision", "A revision, ref."),
		E(136, "branch", "A branch, ref."),
		E(137, "change", "A change request, change."))
	target := b.Struct(147, "Target", "What a status, action or event is about.",
		F("repository", repoId, "The repository."),
		F("kind", targetKind, "What in it."),
		O("ref", String, "The revision or branch, for those kinds."),
		O("change", changeId, "The change request, for that kind."))
	statusState := b.Enum(148, "StatusState", "Where a status stands.",
		E(138, "pending", "Waiting to start."),
		E(139, "running", "Under way."),
		E(140, "success", "Passed."),
		E(141, "failure", "Failed: the change is at fault."),
		E(142, "error", "Could not run: the check is at fault."),
		E(143, "skipped", "Did not apply."),
		E(144, "neutral", "Informs, neither passing nor failing, such as a place in a queue or who holds a lock."))
	postStatus := b.Struct(149, "PostStatus", "A status to set. The caller's status of the same name on the same target is replaced.",
		F("target", target, "What it is about."),
		F("name", String, "Its name in the caller's namespace, such as build or queue."),
		F("state", statusState, "Where it stands."),
		F("summary", String, "One line for people."),
		O("detailsUrl", String, "Where to read more."),
		O("log", String, "Its output, at most 64 KiB, the end kept."),
		O("data", ValueT, "Anything else, for the plugin's own use."))
	status := b.Struct(150, "Status", "A status a plugin or person set.",
		F("target", target, "What it is about."),
		F("namespace", String, "Whose it is: a plugin's id, or user.<id>."),
		F("name", String, "Its name in that namespace."),
		F("state", statusState, "Where it stands."),
		F("summary", String, "One line for people."),
		O("detailsUrl", String, "Where to read more."),
		O("log", String, "Its output."),
		O("data", ValueT, "Anything else."),
		F("by", Principal, "Who set it."),
		F("at", Time, "When it was set."))
	fieldKind := b.Enum(151, "FieldKind", "What a form field takes.",
		E(145, "text", "One line of text."),
		E(146, "multiline", "Text over lines."),
		E(147, "number", "A number."),
		E(148, "boolean", "Yes or no."),
		E(149, "choice", "One of choices."),
		E(150, "principal", "A person."),
		E(151, "branch", "A branch of the repository."),
		E(152, "revision", "A revision of the repository."))
	field := b.Struct(152, "FormField", "A field of an action's form, which a client draws as it draws any form.",
		F("name", String, "Its key in the input."),
		F("label", String, "What it is called."),
		F("kind", fieldKind, "What it takes."),
		O("help", String, "A line on what to put."),
		F("required", Bool, "Whether it must be given."),
		F("choices", List(String), "A choice field's choices."),
		O("default", ValueT, "What it holds at first."))
	declare := b.Struct(153, "DeclareAction", "An action of the caller's namespace to offer. Declaring it again replaces it.",
		F("id", String, "Its id in the namespace."),
		F("label", String, "What a button or menu entry says."),
		O("help", String, "What it does, for people."),
		F("appliesTo", List(targetKind), "What it is offered on."),
		F("repositories", List(repoId), "Only on these repositories. Empty: all."),
		F("categories", List(category), "On change requests, only in these categories. Empty: all."),
		F("abilities", List(String), "Only where the provider has all these rookery.vcs abilities, which a client reads from it."),
		F("form", List(field), "What it asks before it runs. Empty: nothing."),
		O("confirm", String, "A question to confirm before it runs."),
		O("group", String, "A group of related actions, for menus."))
	action := b.Struct(154, "Action", "An action a plugin offers.",
		F("namespace", String, "Whose it is."),
		F("id", String, "Its id in the namespace."),
		F("label", String, "What a button or menu entry says."),
		O("help", String, "What it does."),
		F("appliesTo", List(targetKind), "What it is offered on."),
		F("repositories", List(repoId), "Only on these repositories. Empty: all."),
		F("categories", List(category), "On change requests, only in these categories."),
		F("abilities", List(String), "Only where the provider has these abilities."),
		F("form", List(field), "What it asks before it runs."),
		O("confirm", String, "A question to confirm first."),
		O("group", String, "Its group."))
	actionRef := b.Struct(155, "ActionRef", "One of the caller's actions.",
		F("id", String, "Its id in the caller's namespace."))
	invoke := b.Struct(156, "Invoke", "Running an action.",
		F("namespace", String, "Whose action."),
		F("action", String, "Its id."),
		F("target", target, "What it runs on."),
		F("input", ValueMap, "The form's values."))
	invState := b.Enum(157, "InvocationState", "Where a run of an action stands.",
		E(153, "pending", "Asked for; the plugin has not answered."),
		E(154, "succeeded", "The plugin did it."),
		E(155, "failed", "The plugin could not."))
	invocation := b.Struct(158, "Invocation", "A run of an action.",
		F("id", UUID, "Its id."),
		F("namespace", String, "Whose action."),
		F("action", String, "Its id."),
		F("target", target, "What it runs on."),
		F("input", ValueMap, "The form's values."),
		F("by", Principal, "Who asked."),
		F("state", invState, "Where it stands."),
		O("message", String, "What the plugin said."),
		F("at", Time, "When it was asked for."),
		O("resolvedAt", Time, "When the plugin answered."))
	resolve := b.Struct(159, "Resolve", "A plugin's answer to a run of its action.",
		F("invocation", UUID, "The run."),
		F("succeeded", Bool, "Whether it did it."),
		O("message", String, "What to tell who asked."))
	newEvent := b.Struct(160, "AppendEvent", "An event to add to a timeline.",
		F("target", target, "Its timeline: the repository's, or a change request's. A revision or branch goes on the repository's."),
		F("kind", String, "What happened, in the caller's namespace, such as queue.entered."),
		F("summary", String, "One line for people."),
		O("link", String, "Where to read more."),
		O("data", ValueT, "Anything else."))
	event := b.Struct(161, "Event", "Something that happened, on a repository's timeline and a change request's.",
		F("seq", Uint, "Its place among every event, from 1."),
		F("target", target, "What it is about."),
		F("kind", String, "What happened. Rookery's own start with rookery.: rookery.change.opened, .updated, .reviewed, .commented, rookery.status, rookery.action.invoked and .resolved."),
		F("namespace", String, "Whose it is."),
		F("actor", Principal, "Who did it."),
		F("at", Time, "When."),
		F("summary", String, "One line for people."),
		O("link", String, "Where to read more."),
		O("data", ValueT, "Anything else."))
	eventQuery := b.Struct(162, "EventQuery", "A timeline, oldest first.",
		F("repository", repoId, "The repository's timeline, every change request's included."),
		O("change", changeId, "Only this change request's."),
		O("after", Uint, "After this seq."),
		O("limit", Uint, "At most this many (default 100, at most 500)."))
	eventPage := b.Struct(163, "EventPage", "A page of a timeline.",
		F("events", List(event), "Oldest first."),
		F("more", Bool, "Whether more follow."))
	sourceId := b.Alias(164, "SourceId", "A space's source's id, a UUIDv7.", UUID)
	sourceKind := b.Enum(165, "SourceKind", "What a space's source is.",
		E(156, "repository", "A registered repository: the space's code."),
		E(157, "folder", "A folder on a host, read and written through the host's file methods."),
		E(158, "document", "An entity, such as a document or a page a plugin keeps."))
	source := b.Struct(166, "Source", "Something a space, such as a project, works from: code, files or documents.",
		F("id", sourceId, "Its id."),
		F("space", SpaceId, "Its space."),
		F("kind", sourceKind, "What it is."),
		O("label", String, "The name a member gave it in the space, which everyone who views the space sees."),
		O("repository", repoId, "A repository's id, when visible."),
		O("host", HostId, "A folder's host, when visible."),
		O("node", String, "A folder's host's node, host.<hex>, whose Files methods serve it, when visible."),
		O("path", String, "A folder's absolute path on its host, when visible."),
		O("uri", Uri, "A document's entity URI, or a repository's, when visible."),
		O("title", String, "The source's own name, when visible."),
		F("visible", Bool, "Whether the caller may reach the source itself, not only the space: view on a repository or an entity, use on a folder's host. A source that isn't visible shows only its kind and label."),
		F("createdAt", Time, "When it was added."),
		F("createdBy", Principal, "Who added it."))
	newSource := b.Struct(167, "AddSource", "A source to add to a space. A repository registered in a space is added to it by itself.",
		F("space", SpaceId, "The space."),
		F("kind", sourceKind, "What it is."),
		O("label", String, "Its name in the space, for everyone who views it. Absent: none, and callers who may see the source see its own name."),
		O("repository", repoId, "A repository, which the caller may view."),
		O("host", HostId, "A folder's host, which the caller may use."),
		O("path", String, "A folder's absolute path on its host."),
		O("uri", Uri, "A document's entity URI, which the caller may view."))
	updSource := b.Struct(168, "UpdateSource", "Changes to a space's source.",
		F("id", sourceId, "The source."),
		O("label", String, "A new label. Empty: none."),
		O("position", Uint, "A new place in the space's list, from 0."))
	provider := b.Struct(169, "Provider", "A version control provider a repository can be registered with.",
		F("id", String, "Its rookery.vcs@1 facet, which RegisterRepository takes as provider."),
		F("label", String, "What people call it, such as a host's name."),
		O("help", String, "What it holds, and where."),
		F("locator", String, "What its locators are, as a label for the field that takes one, such as Folder."))
	b.Service(0, "Repositories", "Registered repositories.").
		Method(0, "register", newRepo, repository, "Registers a repository. Needs use on its space.", errs(invalid, exists, notFound, denied)).
		Method(1, "repository", repoId, repository, "One repository.", idem, errs(notFound)).
		Method(2, "repositories", repoQuery, List(repository), "The repositories the caller may view, by name.", idem, errs(invalid)).
		Method(3, "updateRepository", updRepo, repository, "Changes a repository. Needs manage on it.", errs(invalid, notFound, denied)).
		Method(4, "removeRepository", repoId, Unit, "Forgets a repository, with its change requests, statuses and timeline. The provider keeps the repository. Needs manage on it.", idem, errs(denied)).
		Method(5, "providers", Unit, List(provider), "The providers the caller may register a repository with: each host whose version control the caller may use, by name.", idem)
	b.Service(1, "Changes", "Change requests.").
		Method(20, "createChange", newChange, change, "Proposes a change, or updates the one mirrored from the same external place. Needs use.", errs(invalid, notFound, denied)).
		Method(21, "change", changeId, change, "One change request.", idem, errs(notFound)).
		Method(22, "changes", changeQuery, changePage, "A repository's change requests, the most recently changed first.", idem, errs(invalid, notFound)).
		Method(23, "updateChange", updChange, change, "Changes a change request: its author, or manage on the repository; a plugin with use sets state, category and revisions.", errs(invalid, notFound, denied)).
		Method(24, "review", review, change, "Reviews a change request. Needs use.", errs(invalid, notFound, denied)).
		Method(25, "comment", newComment, comment, "Comments on a change request. Needs use.", errs(invalid, notFound, denied)).
		Method(26, "comments", changeId, List(comment), "A change request's comments and reviews, oldest first.", idem, errs(notFound))
	b.Service(2, "Statuses", "Statuses any plugin sets on what it checks.").
		Method(40, "postStatus", postStatus, status, "Sets one of the caller's statuses. Needs use.", errs(invalid, notFound, denied)).
		Method(41, "statuses", target, List(status), "The statuses on a target, by namespace and name.", idem, errs(invalid, notFound))
	b.Service(3, "Actions", "Actions plugins offer, which clients draw and people run.").
		Method(60, "declareAction", declare, action, "Offers an action of the caller's namespace.", errs(invalid)).
		Method(61, "removeAction", actionRef, Unit, "Takes one of the caller's actions away.", idem).
		Method(62, "actions", target, List(action), "The actions offered on a target, as far as Rookery can tell: a client still checks abilities against the provider.", idem, errs(invalid, notFound)).
		Method(63, "invoke", invoke, invocation, "Runs an action: records the run for its plugin, which answers with resolve. Needs use on the repository.", errs(invalid, notFound, denied)).
		Method(64, "invocations", Unit, Stream(invocation), "The runs of the caller's actions waiting for an answer, then each new one, until the caller ends the call.").
		Method(65, "resolve", resolve, invocation, "Answers a run of one of the caller's actions.", idem, errs(notFound, precondition)).
		Method(66, "get", UUID, invocation, "One run of an action, by its id. Needs view on the repository it ran on.", idem, errs(notFound))
	b.Service(4, "Timeline", "What happened, as Rookery and plugins record it.").
		Method(80, "appendEvent", newEvent, event, "Adds an event of the caller's namespace. Needs use.", errs(invalid, notFound, denied)).
		Method(81, "events", eventQuery, eventPage, "A timeline, oldest first.", idem, errs(invalid, notFound)).
		Method(82, "watchEvents", eventQuery, Stream(event), "A timeline's events after a seq, then each new one, until the caller ends the call or loses access.", errs(invalid, notFound))
	b.Service(5, "Spaces", "What spaces such as projects work from: repositories, folders on hosts and documents. View on the space reads the list; use changes it.").
		Method(100, "addSource", newSource, source, "Adds a source to a space. Needs use on the space and access to the source.", errs(invalid, exists, notFound, denied)).
		Method(101, "sources", SpaceId, List(source), "A space's sources, in the space's order.", idem, errs(notFound)).
		Method(102, "updateSource", updSource, source, "Relabels or moves a source. Needs use on its space.", errs(invalid, notFound, denied)).
		Method(103, "removeSource", sourceId, Unit, "Takes a source out of its space. The source itself stays. Needs use on its space.", idem, errs(denied))
}
