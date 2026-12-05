package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// rookery.issues@1: the issues of spaces with a key, such as projects and
// teams, numbered by the space's key (ROOK-12). Access follows the
// space's grants: view reads, use takes part, manage configures and
// deletes.
func issuesDef(b *Builder) {
	issueId := b.Alias(128, "IssueId", "An issue's id, a UUIDv7.", UUID)
	ref := b.Union(129, "IssueRef", "An issue, by id or by key.",
		V("id", issueId, "By id."),
		V("key", String, "By key, such as ROOK-12."))
	category := b.Enum(130, "StateCategory", "What a workflow state means, whatever it is called.",
		E(128, "backlog", "Not planned yet."),
		E(129, "unstarted", "Planned, not started."),
		E(130, "started", "Being worked on, or reviewed."),
		E(131, "completed", "Done."),
		E(132, "canceled", "Not going to be done."))
	priority := b.Enum(131, "Priority", "How urgent an issue is.",
		E(133, "none", "No priority."),
		E(134, "urgent", "Urgent."),
		E(135, "high", "High."),
		E(136, "medium", "Medium."),
		E(137, "low", "Low."))
	relKind := b.Enum(132, "RelationKind", "How one issue relates to another, seen from the first.",
		E(138, "blocks", "It blocks the other."),
		E(139, "blockedBy", "The other blocks it."),
		E(140, "related", "They are related."),
		E(141, "duplicates", "It duplicates the other."),
		E(142, "duplicatedBy", "The other duplicates it."))
	relation := b.Struct(133, "Relation", "A relation to another issue.",
		F("kind", relKind, "How it relates, seen from this issue."),
		F("issue", issueId, "The other issue."),
		F("key", String, "The other issue's key."))
	state := b.Struct(134, "WorkflowState", "A state of a space's workflow, from the setting rookery.issues.states.",
		F("id", String, "Its id, which issues store."),
		F("name", String, "Its name."),
		F("category", category, "What it means."),
		O("color", String, "Its colour, such as #4c9aff."))
	issue := b.Struct(135, "Issue", "An issue.",
		F("id", issueId, "Its id."),
		F("uri", Uri, "Its URI as an entity: issue://<32 hex>. issue://<key> resolves to it too."),
		F("key", String, "Its key: the space's key and its number, such as ROOK-12."),
		F("number", Uint, "Its number in the space, from 1, never reused."),
		F("space", SpaceId, "Its space."),
		F("title", String, "Its title."),
		F("state", String, "Its workflow state's id."),
		F("category", category, "Its state's category. A state the workflow no longer has counts as unstarted."),
		F("priority", priority, "Its priority."),
		O("estimate", Float, "Its estimate, in the space's own unit, such as points."),
		O("due", String, "When it is due: a date, YYYY-MM-DD."),
		O("cycle", UUID, "The cycle it is planned for."),
		O("parent", issueId, "The issue it is a sub-issue of."),
		F("rank", String, "Its place in the space's manual order: issues sort by rank, as text, byte by byte."),
		F("assignees", List(Principal), "Who works on it."),
		F("labels", List(UUID), "Its labels."),
		F("relations", List(relation), "Its relations to other issues."),
		O("description", UUID, "The document that holds its description, in rookery.documents, attached to the issue."),
		F("subscribed", Bool, "Whether the caller is told of its changes."),
		F("createdBy", Principal, "Who made it."),
		F("createdAt", Time, "When it was made."),
		F("updatedAt", Time, "When it last changed."),
		O("startedAt", Time, "When it first moved to a started state."),
		O("completedAt", Time, "When it moved to a completed state, while it is in one."),
		O("canceledAt", Time, "When it moved to a canceled state, while it is in one."),
		F("level", LevelT, "The caller's level on it, which is that on its space."))
	create := b.Struct(136, "CreateIssue", "An issue to make. Needs use on the space.",
		F("space", SpaceId, "Its space, which needs a key."),
		F("title", String, "Its title."),
		O("description", String, "Its description, as Markdown. It needs the documents' replica."),
		O("state", String, "Its state. The workflow's first state by default."),
		O("priority", priority, "Its priority. None by default."),
		O("estimate", Float, "Its estimate."),
		O("due", String, "When it is due: YYYY-MM-DD."),
		O("cycle", UUID, "Its cycle, in the same space."),
		O("parent", issueId, "The issue it is a sub-issue of, in the same space."),
		F("assignees", List(Principal), "Who works on it."),
		F("labels", List(UUID), "Its labels, of the same space."))
	update := b.Struct(137, "UpdateIssue", "Changes to an issue. Absent fields stay. Needs use on its space.",
		F("id", issueId, "The issue."),
		O("title", String, "A new title."),
		O("state", String, "A new state."),
		O("priority", priority, "A new priority."),
		O("estimate", Float, "A new estimate."),
		O("due", String, "A new due date: YYYY-MM-DD."),
		O("cycle", UUID, "A new cycle."),
		O("parent", issueId, "A new parent."),
		O("assignees", List(Principal), "Who works on it now, in place of who did."),
		O("labels", List(UUID), "Its labels now."),
		F("clear", List(String), "Fields to empty: estimate, due, cycle or parent."))
	move := b.Struct(138, "MoveIssue", "A new place in the manual order, as on a board. Needs use on its space.",
		F("id", issueId, "The issue."),
		O("after", issueId, "Put it right after this issue."),
		O("before", issueId, "Put it right before this issue. With after, between the two. Neither: at the top."),
		O("state", String, "Also move it to this state, as when it is dragged to another column."))
	sort := b.Enum(139, "IssueSort", "The order of a list.",
		E(143, "manual", "The manual order, by rank."),
		E(144, "created", "Newest first."),
		E(145, "updated", "Last changed first."),
		E(146, "priority", "Urgent first, no priority last, then by rank."),
		E(147, "due", "Soonest due first, none last, then by rank."))
	filter := b.Struct(140, "IssueFilter", "Which issues. Each list that is not empty must match; an empty one matches all.",
		F("spaces", List(SpaceId), "In these spaces. Empty: every space the caller may view."),
		F("states", List(String), "In these states."),
		F("categories", List(category), "In states of these categories."),
		F("priorities", List(priority), "Of these priorities."),
		F("assignees", List(Principal), "Assigned to one of these people. user:me is the caller; none is no one."),
		F("labels", List(UUID), "With one of these labels."),
		F("cycles", List(UUID), "Planned for one of these cycles."),
		O("parent", issueId, "Sub-issues of this issue."),
		O("text", String, "With these words in the title or key."))
	query := b.Struct(141, "IssueQuery", "Issues to list.",
		F("filter", filter, "Which."),
		O("sort", sort, "In this order. Manual by default."),
		pageLimit, pageAfter)
	page := b.Struct(142, "IssuePage", "A page of issues.",
		F("issues", List(issue), "The issues."),
		pageNext)
	relate := b.Struct(143, "Relate", "A relation to add or take away. Needs use on both issues' spaces.",
		F("issue", issueId, "The issue."),
		F("kind", relKind, "How it relates."),
		F("other", issueId, "The other issue."))
	activity := b.Struct(144, "Activity", "One thing that happened to an issue.",
		F("seq", Uint, "Its place among all issues' activity."),
		F("issue", issueId, "The issue."),
		F("at", Time, "When."),
		F("by", Principal, "Who."),
		F("kind", String, "What: created, title, state, priority, estimate, due, cycle, parent, assignees, labels, relation, comment or moved."),
		O("from", ValueT, "The value before, for a change of a field."),
		O("to", ValueT, "The value after."))
	histQuery := b.Struct(145, "HistoryQuery", "An issue's activity, oldest first.",
		F("issue", issueId, "The issue."),
		pageLimit, pageAfter)
	histPage := b.Struct(146, "HistoryPage", "A page of an issue's activity.",
		F("activity", List(activity), "The activity."),
		pageNext)
	watchEvent := b.Union(147, "IssueEvent", "What a watch sends.",
		V("snapshot", page, "Every issue that matches, as the watch starts or starts over. next is absent; at most 2000 issues."),
		V("changed", issue, "An issue that matches now, made or changed."),
		V("removed", issueId, "An issue that no longer matches, or was deleted."))
	b.Service(0, "Issues", "Issues.").
		Method(0, "create", create, issue, "Makes an issue, numbered in its space.", errs(invalid, notFound, denied, precondition, unavailable)).
		Method(1, "get", ref, issue, "One issue.", idem, errs(notFound)).
		Method(2, "update", update, issue, "Changes an issue.", errs(invalid, notFound, denied)).
		Method(3, "move", move, issue, "Moves an issue in the manual order, and to a state.", errs(invalid, notFound, denied)).
		Method(4, "delete", issueId, Unit, "Deletes an issue with its comments, activity and description. Needs manage on its space.", idem, errs(denied)).
		Method(5, "list", query, page, "The issues that match, in an order.", idem, errs(invalid)).
		Method(6, "watch", filter, Stream(watchEvent), "The issues that match, then each change to them, until the caller ends the call. A grant that changes what the caller may view starts it over.", errs(invalid)).
		Method(7, "relate", relate, issue, "Adds a relation between two issues.", errs(invalid, notFound, denied)).
		Method(8, "unrelate", relate, issue, "Takes a relation away.", idem, errs(notFound, denied)).
		Method(9, "subscribe", issueId, issue, "Tells the caller of the issue's changes from now on. Who makes an issue, works on it, comments or is mentioned is subscribed already.", idem, errs(notFound)).
		Method(10, "unsubscribe", issueId, issue, "Stops telling the caller of the issue's changes.", idem, errs(notFound)).
		Method(11, "history", histQuery, histPage, "What happened to an issue, oldest first.", idem, errs(notFound)).
		Method(12, "states", SpaceId, List(state), "A space's workflow states, in order, from its settings.", idem, errs(notFound))

	commentId := b.Alias(148, "CommentId", "A comment's id, a UUIDv7.", UUID)
	comment := b.Struct(149, "Comment", "A comment on an issue.",
		F("id", commentId, "Its id."),
		F("issue", issueId, "The issue."),
		O("parent", commentId, "The comment it answers, in a thread."),
		F("body", String, "Its text, as Markdown. Mentions are links to user://<id>."),
		F("createdBy", Principal, "Who wrote it."),
		F("createdAt", Time, "When."),
		O("editedAt", Time, "When it was last edited."))
	addComment := b.Struct(150, "AddComment", "A comment to write. Needs use on the issue's space.",
		F("issue", issueId, "The issue."),
		O("parent", commentId, "The comment it answers. Threads are one level deep."),
		F("body", String, "Its text, as Markdown."))
	editComment := b.Struct(151, "EditComment", "A comment's new text. Only its writer edits it.",
		F("id", commentId, "The comment."),
		F("body", String, "Its new text."))
	b.Service(1, "Comments", "Comments on issues.").
		Method(20, "comment", addComment, comment, "Writes a comment, and tells those subscribed and those it mentions.", errs(invalid, notFound, denied)).
		Method(21, "editComment", editComment, comment, "Changes a comment's text.", errs(invalid, notFound, denied)).
		Method(22, "deleteComment", commentId, Unit, "Deletes a comment and its answers. Its writer, or manage on the space.", idem, errs(denied)).
		Method(23, "comments", issueId, List(comment), "An issue's comments, oldest first.", idem, errs(notFound))

	label := b.Struct(152, "Label", "A label of a space's issues.",
		F("id", UUID, "Its id."),
		F("space", SpaceId, "Its space."),
		F("name", String, "Its name, unique in the space whatever its case."),
		O("color", String, "Its colour."),
		O("description", String, "What it is for."))
	newLabel := b.Struct(153, "CreateLabel", "A label to make. Needs manage on the space.",
		F("space", SpaceId, "Its space."),
		F("name", String, "Its name."),
		O("color", String, "Its colour."),
		O("description", String, "What it is for."))
	updLabel := b.Struct(154, "UpdateLabel", "Changes to a label. Needs manage on its space.",
		F("id", UUID, "The label."),
		O("name", String, "A new name."),
		O("color", String, "A new colour."),
		O("description", String, "A new description."))
	b.Service(2, "Labels", "Labels of issues.").
		Method(40, "labels", SpaceId, List(label), "A space's labels, by name.", idem, errs(notFound)).
		Method(41, "createLabel", newLabel, label, "Makes a label.", errs(invalid, exists, denied)).
		Method(42, "updateLabel", updLabel, label, "Changes a label.", errs(invalid, notFound, exists, denied)).
		Method(43, "deleteLabel", UUID, Unit, "Deletes a label and takes it off its issues.", idem, errs(denied))

	cycle := b.Struct(155, "Cycle", "A span of time a space plans issues for.",
		F("id", UUID, "Its id."),
		F("space", SpaceId, "Its space."),
		F("number", Uint, "Its number in the space, from 1."),
		O("name", String, "Its name."),
		F("starts", String, "Its first day: YYYY-MM-DD."),
		F("ends", String, "The day after its last: YYYY-MM-DD."),
		F("issues", Uint, "How many issues it holds."),
		F("completed", Uint, "How many of them are completed."))
	newCycle := b.Struct(156, "CreateCycle", "A cycle to make. Needs manage on the space.",
		F("space", SpaceId, "Its space."),
		O("name", String, "Its name."),
		F("starts", String, "Its first day: YYYY-MM-DD."),
		F("ends", String, "The day after its last: YYYY-MM-DD, after starts."))
	updCycle := b.Struct(157, "UpdateCycle", "Changes to a cycle. Needs manage on its space.",
		F("id", UUID, "The cycle."),
		O("name", String, "A new name."),
		O("starts", String, "A new first day."),
		O("ends", String, "A new end."))
	b.Service(3, "Cycles", "Cycles of a space.").
		Method(60, "cycles", SpaceId, List(cycle), "A space's cycles, by number.", idem, errs(notFound)).
		Method(61, "createCycle", newCycle, cycle, "Makes a cycle, numbered in its space.", errs(invalid, denied)).
		Method(62, "updateCycle", updCycle, cycle, "Changes a cycle.", errs(invalid, notFound, denied)).
		Method(63, "deleteCycle", UUID, Unit, "Deletes a cycle; its issues keep going without one.", idem, errs(denied))

	view := b.Struct(158, "View", "A saved filter of a space's issues.",
		F("id", UUID, "Its id."),
		F("space", SpaceId, "Its space."),
		F("name", String, "Its name."),
		F("owner", Principal, "Who saved it."),
		F("shared", Bool, "Whether everyone who may view the space sees it, or only its owner."),
		F("filter", filter, "Which issues. Its spaces are ignored: a view is of its own space."),
		O("sort", sort, "Their order."),
		F("display", ValueMap, "How a client shows it, such as a board grouped by state. Rookery keeps it as it is."),
		F("updatedAt", Time, "When it last changed."))
	saveView := b.Struct(159, "SaveView", "A view to save. A shared one needs manage on the space, a personal one view.",
		O("id", UUID, "The view to change. Absent: a new one."),
		F("space", SpaceId, "Its space."),
		F("name", String, "Its name."),
		F("shared", Bool, "Share it with everyone who may view the space."),
		F("filter", filter, "Which issues."),
		O("sort", sort, "Their order."),
		F("display", ValueMap, "How a client shows it."))
	b.Service(4, "Views", "Saved views of issues.").
		Method(80, "views", SpaceId, List(view), "A space's shared views and the caller's own, by name.", idem, errs(notFound)).
		Method(81, "saveView", saveView, view, "Saves a view, new or changed.", errs(invalid, notFound, denied)).
		Method(82, "deleteView", UUID, Unit, "Deletes a view: its owner, or manage on the space for a shared one.", idem, errs(denied))
}
