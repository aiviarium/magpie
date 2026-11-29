package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// rookery.data@1: collections that plugins and applications declare, with
// the structured filter of FILTER.md, live queries and the change feed as
// streams, batches in one transaction, history, and raw SQL in the
// caller's own schema.
//
// Rookery checks every row against the acting principal of the call: rows
// of a space by the caller's level on the space, rows of a person by who
// the caller is, and record grants where the collection has them.
func dataDef(b *Builder) {
	collection := b.Struct(128, "CollectionRef", "A collection: its namespace, which is the plugin or application that declares it, and its name.",
		F("namespace", String, "The plugin or application, such as notes."),
		F("name", String, "The collection, such as items."))
	row := b.Struct(129, "Row", "A row of a collection.",
		F("id", RecordId, "Its id."),
		F("rev", Uint, "Its revision, from 1. Log collections have none: 0."),
		O("space", SpaceId, "Its space, in a space-scoped collection."),
		O("user", UserId, "Its person, in a user-scoped collection."),
		O("seq", Uint, "Its position, in a log collection."),
		F("createdAt", Time, "When it was made."),
		F("createdBy", Principal, "Who made it."),
		O("updatedAt", Time, "When it last changed."),
		O("updatedBy", Principal, "Who last changed it."),
		O("deletedAt", Time, "When it went to the trash."),
		F("values", ValueMap, "Its fields, as the collection declares them."))
	where := Named(130)
	b.Union(130, "Where", "A structured filter (FILTER.md). Unknown fields and operators are refused with invalid_argument.",
		V("and", List(where), "All must match. An empty list matches everything."),
		V("or", List(where), "At least one must match. An empty list matches nothing."),
		V("not", where, "Must not match."),
		V("field", Named(131), "A condition on one field."))
	b.Struct(131, "FieldCondition", "A condition on one field. Several operators are combined with AND.",
		F("field", String, "The field, or a system field such as id, spaceId, createdAt or rev."),
		F("condition", Named(132), "The operators."))
	b.Sparse(132, "Condition", "Operators on a field's value v. A missing field counts as null.",
		O("eq", ValueT, "v equals it. Null: v is null."),
		O("ne", ValueT, "v differs from it. Nulls count as different."),
		O("in", List(ValueT), "v equals one of them, up to 1000."),
		O("nin", List(ValueT), "v equals none of them."),
		O("lt", ValueT, "v is less."),
		O("lte", ValueT, "v is less or equal."),
		O("gt", ValueT, "v is greater."),
		O("gte", ValueT, "v is greater or equal."),
		O("contains", List(ValueT), "v is a list holding every one of them. refs fields only."))
	order := b.Struct(133, "Order", "An ordering by one field.",
		F("field", String, "The field."),
		F("descending", Bool, "Largest first."))
	query := b.Struct(134, "Query", "Rows to find.",
		F("collection", collection, "The collection."),
		F("spaces", List(SpaceId), "In these spaces, for a space-scoped collection. Empty: every space the caller may read."),
		O("where", where, "Only rows that match."),
		O("search", String, "Only rows whose search fields match these words, best first unless orderBy is given."),
		F("orderBy", List(order), "The order. Empty: by id, or by relevance with search."),
		F("select", List(String), "Only these fields of values. Empty: all."),
		F("include", List(String), "Reference fields whose rows to send along in included."),
		F("trashed", Bool, "Rows in the trash instead."),
		pageLimit, pageAfter)
	included := b.Struct(135, "IncludedRow", "A row a reference field points at.",
		F("collection", collection, "Its collection."),
		F("row", row, "The row."))
	rowPage := b.Struct(136, "RowPage", "A page of rows.",
		F("rows", List(row), "The rows the caller may read."),
		F("included", List(included), "The rows their include fields point at."),
		pageNext)
	countQuery := b.Struct(137, "CountQuery", "Rows to count.",
		F("collection", collection, "The collection."),
		F("spaces", List(SpaceId), "In these spaces."),
		O("where", where, "Only rows that match."),
		O("search", String, "Only rows that match these words."),
		F("trashed", Bool, "Rows in the trash instead."))
	measureOp := b.Enum(138, "MeasureOp", "An aggregate function.",
		E(128, "count", "How many rows."),
		E(129, "sum", "The sum of a field."),
		E(130, "avg", "The average of a field."),
		E(131, "min", "The smallest value of a field."),
		E(132, "max", "The largest value of a field."))
	measure := b.Struct(139, "Measure", "One aggregate to compute.",
		F("op", measureOp, "The function."),
		O("field", String, "Its field. Absent for count."),
		F("as", String, "Its name in the result."))
	aggregate := b.Struct(140, "Aggregate", "Grouped aggregates over the rows the caller may read.",
		F("collection", collection, "The collection."),
		F("spaces", List(SpaceId), "In these spaces."),
		O("where", where, "Only rows that match."),
		F("groupBy", List(String), "Fields to group by. Empty: one group."),
		F("measures", List(measure), "What to compute."),
		F("orderBy", List(order), "The order of the groups, by group field or measure name."),
		O("limit", Uint, "At most this many groups."))
	aggRow := b.Struct(141, "AggregateRow", "One group.",
		F("group", ValueMap, "The group fields' values."),
		F("values", ValueMap, "The measures, by name."))
	getRows := b.Struct(142, "GetRows", "Rows by id.",
		F("collection", collection, "The collection."),
		F("ids", List(RecordId), "The ids, at most 1000."),
		F("trashed", Bool, "Also rows in the trash."))
	insert := b.Struct(143, "Insert", "A row to insert.",
		F("collection", collection, "The collection."),
		O("space", SpaceId, "Its space, for a space-scoped collection."),
		F("values", ValueMap, "Its fields."),
		O("idempotencyKey", String, "Retrying with the same key gives the row the first call made."))
	fieldOpKind := b.Enum(144, "FieldOpKind", "A change to one field that does not need its old value.",
		E(133, "increment", "Add value to a number."),
		E(134, "append", "Add value to the end of a list."),
		E(135, "removeValue", "Remove every element equal to value from a list."),
		E(136, "unset", "Make the field null."))
	fieldOp := b.Struct(145, "FieldOp", "One change to a field.",
		F("field", String, "The field."),
		F("op", fieldOpKind, "What to do."),
		O("value", ValueT, "Its operand."))
	update := b.Struct(146, "Update", "Changes to a row.",
		F("collection", collection, "The collection."),
		F("id", RecordId, "The row."),
		F("patch", ValueMap, "Fields to set."),
		F("ops", List(fieldOp), "Changes that need no old value, applied after patch."),
		O("ifRev", Uint, "Only while the row is at this revision. aborted otherwise, with the current one."),
		O("idempotencyKey", String, "Retrying with the same key changes nothing more."))
	upsert := b.Struct(147, "Upsert", "A row to insert, or to update when one matches.",
		F("collection", collection, "The collection."),
		O("space", SpaceId, "Its space."),
		F("on", List(String), "The fields that identify it, which need a unique index."),
		F("values", ValueMap, "Its fields."))
	del := b.Struct(148, "Delete", "A row to delete.",
		F("collection", collection, "The collection."),
		F("id", RecordId, "The row."),
		F("purge", Bool, "Delete it for good, from the trash too. Needs manage on it."),
		O("ifRev", Uint, "Only while the row is at this revision."))
	restore := b.Struct(149, "Restore", "A row to take out of the trash.",
		F("collection", collection, "The collection."),
		F("id", RecordId, "The row."))
	topicPublish := b.Struct(150, "TopicPublish", "A message for a durable topic, published only if the transaction commits.",
		F("topic", String, "The topic, one the caller owns."),
		F("payload", ValueT, "The message."))
	jobEnqueue := b.Struct(151, "JobEnqueue", "A job to enqueue only if the transaction commits.",
		F("kind", String, "Its kind."),
		F("params", ValueMap, "Its parameters."),
		O("subject", Uri, "What it works on."))
	op := b.Union(152, "Op", "One write of a batch.",
		V("insert", insert, "Insert a row."),
		V("update", update, "Change a row."),
		V("upsert", upsert, "Insert or update a row."),
		V("delete", del, "Delete a row."),
		V("restore", restore, "Restore a row."),
		V("publish", topicPublish, "Publish to a topic."),
		V("enqueue", jobEnqueue, "Enqueue a job."))
	batch := b.Struct(153, "Batch", "Writes in one transaction: all of them or none.",
		F("ops", List(op), "The writes, in order, at most 500."),
		O("idempotencyKey", String, "Retrying with the same key gives the first call's results."))
	opResult := b.Union(154, "OpResult", "What one write of a batch gave.",
		V("row", row, "The row as it is now."),
		V("published", Uint, "The message's position on its topic."),
		V("job", JobRef, "The job."))
	importMode := b.Enum(155, "ImportMode", "How an import treats rows.",
		E(137, "insert", "Insert every row."),
		E(138, "upsert", "Update the row whose on fields match, or insert."))
	imp := b.Struct(156, "Import", "Rows to import in one transaction.",
		F("collection", collection, "The collection."),
		O("space", SpaceId, "Their space."),
		F("rows", List(ValueMap), "The rows' fields, at most 500."),
		F("mode", importMode, "How to treat them."),
		F("on", List(String), "The fields that identify a row, for upsert."))
	importFailure := b.Struct(157, "ImportFailure", "A row that was not imported.",
		F("index", Uint, "Its index in rows."),
		F("failure", Failure, "Why."))
	importResult := b.Struct(158, "ImportResult", "How an import went. Rows that fail are skipped; the rest commit.",
		F("inserted", Uint, "Rows inserted."),
		F("updated", Uint, "Rows updated."),
		F("failed", List(importFailure), "Rows that failed."))
	historyReq := b.Struct(159, "HistoryRequest", "A row's history, newest first.",
		F("collection", collection, "The collection."),
		F("id", RecordId, "The row."),
		pageLimit, pageAfter)
	change := b.Struct(160, "Change", "A field's value before and after.",
		O("before", ValueT, "Before. Absent: the field was not set."),
		O("after", ValueT, "After. Absent: the field was removed."))
	historyEntry := b.Struct(161, "HistoryEntry", "One change of a row.",
		F("rev", Uint, "The revision it made."),
		F("at", Time, "When."),
		F("by", Principal, "Who."),
		F("changes", Map(String, change), "The fields it changed."))
	historyPage := b.Struct(162, "HistoryPage", "A page of a row's history.",
		F("entries", List(historyEntry), "The changes, newest first."),
		pageNext)
	collKind := b.Enum(163, "CollectionKind", "What a collection holds.",
		E(139, "table", "Rows that change, with revisions, history and maybe a trash."),
		E(140, "log", "Rows that are only appended, with a seq."))
	collScope := b.Enum(164, "CollectionScope", "Whom a collection's rows belong to.",
		E(141, "space", "A space; access follows the caller's level on it."),
		E(142, "user", "A person; each sees only their own."),
		E(143, "global", "The installation; access follows record grants."))
	fieldInfo := b.Struct(165, "FieldInfo", "A field a collection declares.",
		F("name", String, "Its name."),
		F("type", String, "Its type, such as text, integer, datetime, ref or json."),
		F("required", Bool, "Whether it must have a value."),
		O("refTo", String, "For a ref field, the scheme it points to."),
		F("values", List(String), "For an enum field, its values."))
	collInfo := b.Struct(166, "CollectionInfo", "A collection and its fields.",
		F("collection", collection, "Its name."),
		F("kind", collKind, "What it holds."),
		F("scope", collScope, "Whom its rows belong to."),
		F("fields", List(fieldInfo), "Its fields."),
		F("trash", Bool, "Whether deleted rows go to a trash."),
		F("searchFields", List(String), "The fields search reads."))
	collQuery := b.Struct(167, "CollectionsQuery", "Which collections.",
		O("namespace", String, "Only this namespace's."))
	b.Service(0, "Rows", "Reading and writing rows.").
		Method(0, "find", query, rowPage, "A page of the rows the caller may read that match.", idem, errs(invalid, notFound)).
		Method(1, "count", countQuery, Uint, "How many rows the caller may read match.", idem, errs(invalid, notFound)).
		Method(2, "aggregate", aggregate, List(aggRow), "Grouped counts, sums, averages and extremes over the rows the caller may read.", idem, errs(invalid, notFound)).
		Method(3, "get", getRows, List(row), "Rows by id, leaving out those the caller may not read.", idem, errs(notFound)).
		Method(4, "insert", insert, row, "Inserts a row.", errs(invalid, notFound, exists, denied)).
		Method(5, "update", update, row, "Changes fields of a row.", errs(invalid, notFound, aborted, denied)).
		Method(6, "upsert", upsert, row, "Inserts a row, or updates the one whose on fields match.", errs(invalid, notFound, denied)).
		Method(7, "delete", del, row, "Deletes a row: to the trash when the collection has one, for good with purge.", errs(notFound, aborted, denied)).
		Method(8, "restore", restore, row, "Takes a row out of the trash.", idem, errs(notFound, denied)).
		Method(9, "batch", batch, List(opResult), "Writes, topic messages and jobs in one transaction. A problem's path starts with the op's index.", errs(invalid, notFound, aborted, denied)).
		Method(10, "import", imp, importResult, "Imports up to 500 rows in one transaction, reporting the rows that fail by index.", errs(invalid, notFound, denied)).
		Method(11, "history", historyReq, historyPage, "A row's changes, field by field, newest first.", idem, errs(notFound)).
		Method(12, "collections", collQuery, List(collInfo), "The collections and their fields.", idem)

	liveOp := b.Enum(168, "LiveOp", "How a row changed in a live query's result.",
		E(144, "added", "It now matches."),
		E(145, "changed", "It still matches and changed."),
		E(146, "removed", "It no longer matches, or is gone."))
	rowChange := b.Struct(169, "RowChange", "A change to a live query's result.",
		F("op", liveOp, "How it changed."),
		F("id", RecordId, "The row."),
		O("row", row, "The row as it is now. Absent when removed."))
	liveEvent := b.Union(170, "LiveEvent", "One event of a live query.",
		V("page", rowPage, "The first page of the result. Always the first event."),
		V("change", rowChange, "A change to the result."),
		V("reset", Precondition, "The result can no longer be kept current; the next event is a new page."))
	changeOp := b.Enum(171, "ChangeOp", "What happened to a row.",
		E(147, "insert", "It was inserted."),
		E(148, "update", "It was changed."),
		E(149, "delete", "It went to the trash, or was deleted."),
		E(150, "restore", "It came out of the trash."),
		E(151, "purge", "It was deleted for good."))
	feedReq := b.Struct(172, "FeedRequest", "Which changes to follow.",
		F("collections", List(collection), "These collections, which must be the caller's own namespace's."),
		O("after", Uint, "Changes after this position. Absent: from now."))
	feedEvent := b.Struct(173, "FeedEvent", "A change of a row, on the change feed.",
		F("seq", Uint, "Its position on the feed, to resume after."),
		F("collection", collection, "The collection."),
		F("op", changeOp, "What happened."),
		F("id", RecordId, "The row."),
		O("space", SpaceId, "Its space."),
		F("at", Time, "When."),
		F("by", Principal, "Who."),
		O("row", row, "The row as it is now. Absent when it was deleted."))
	b.Service(1, "Live", "Results that stay current, and the change feed.").
		Method(20, "live", query, Stream(liveEvent), "A query whose result stays current: its first page, then each change, until the caller ends the call.", errs(invalid, notFound)).
		Method(21, "changes", feedReq, Stream(feedEvent), "Every change of the caller's own collections, from a position, until the caller ends the call.", errs(denied, outOfRange))

	sqlStatement := b.Struct(174, "SqlStatement", "A SQL statement with its parameters, $1 and on.",
		F("sql", String, "The statement."),
		F("params", List(ValueT), "Its parameters."))
	sqlRows := b.Struct(175, "SqlRows", "Rows of a statement.",
		F("columns", List(String), "The columns."),
		F("rows", List(List(ValueT)), "The rows, at most 10,000."),
		F("truncated", Bool, "Whether there were more."))
	sqlItem := b.Union(176, "SqlItem", "One item of a streamed query.",
		V("columns", List(String), "The columns. Always the first item."),
		V("row", List(ValueT), "A row."))
	leaseFence := b.Struct(177, "LeaseFence", "A lease a transaction commits under.",
		F("name", String, "The lease, from rookery.jobs Leases."),
		F("fence", Uint, "Its fence. The commit fails with aborted once the lease moved on."))
	txBegin := b.Struct(178, "TxBegin", "How a transaction starts.",
		O("lease", leaseFence, "Commit only while this lease is held."))
	txStep := b.Union(179, "TxStep", "One step of a transaction.",
		V("begin", txBegin, "Start it. Always the first step."),
		V("query", sqlStatement, "Run a statement and give its rows."),
		V("execute", sqlStatement, "Run a statement and give how many rows it touched."),
		V("publish", topicPublish, "Publish a message if the transaction commits."),
		V("commit", Unit, "Commit. Ending the input without it rolls back."))
	txResult := b.Union(180, "TxResult", "What one step of a transaction gave, in the order of the steps.",
		V("begun", Unit, "It started."),
		V("rows", sqlRows, "The rows of a query."),
		V("affected", Uint, "Rows an execute touched."),
		V("published", Unit, "The message will be published on commit."),
		V("committed", Unit, "It committed."))
	sqlCredential := b.Struct(181, "SqlCredential", "A connection string for a plugin's direct connections.",
		F("url", String, "The connection string. A secret."),
		F("role", String, "The database role."))
	b.Service(2, "Sql", "Raw SQL in the caller's own schema and over the views it may read.").
		Method(30, "query", sqlStatement, sqlRows, "Rows of a statement.", errs(invalid, denied)).
		Method(31, "execute", sqlStatement, Uint, "Runs a statement and answers how many rows it touched.", errs(invalid, denied)).
		Method(32, "stream", sqlStatement, Stream(sqlItem), "The rows of a statement, as they come.", errs(invalid, denied)).
		Method(33, "transact", Stream(txStep), Stream(txResult), "A transaction as one call: steps in, results out. Cancelling or ending without commit rolls back.", errs(invalid, denied, aborted, exhausted)).
		Method(34, "credential", PluginId, sqlCredential, "The connection string of a plugin with direct connections.", manage, errs(notFound, precondition)).
		Method(35, "rotateCredential", PluginId, sqlCredential, "Gives a plugin's role a new password, which ends its connections.", manage, errs(notFound, precondition))
}
