package interfaces

import . "github.com/aiviarium/rookery/interfaces/idl"

// rookery.documents@1: documents people edit together. The live replica is
// Yjs; sync carries the Yjs sync protocol as byte streams in both
// directions. The other methods read and write the document's content as
// Markdown, ProseMirror JSON or text.
func documentsDef(b *Builder) {
	docId := b.Alias(128, "DocumentId", "A document's id, a UUIDv7.", UUID)
	info := b.Struct(129, "DocumentInfo", "A document's record.",
		F("id", docId, "Its id."),
		F("uri", Uri, "Its URI, as an entity."),
		F("title", String, "Its title."),
		F("parent", Uri, "The entity it is attached to."),
		O("space", SpaceId, "Its space."),
		F("createdAt", Time, "When it was made."),
		F("createdBy", Principal, "Who made it."),
		F("updatedAt", Time, "When it last changed."),
		F("level", LevelT, "The caller's level on it."),
		O("rank", String, "Its place among the documents attached to the same entity, which lists sort by: compare ranks byte by byte. Rookery always sends it."))
	content := b.Union(130, "Content", "A document's content in one format.",
		V("markdown", String, "Markdown."),
		V("prosemirror", ValueT, "ProseMirror JSON."),
		V("text", String, "Plain text."))
	format := b.Enum(131, "Format", "A format of content.",
		E(128, "markdown", "Markdown."),
		E(129, "prosemirror", "ProseMirror JSON."),
		E(130, "text", "Plain text."))
	create := b.Struct(132, "CreateDocument", "A document to make.",
		F("parent", Uri, "The entity to attach it to."),
		O("space", SpaceId, "Its space. The parent's by default."),
		F("title", String, "Its title."),
		O("content", content, "Its first content."))
	update := b.Struct(133, "UpdateDocument", "Changes to a document's record, and moves.",
		F("id", docId, "The document."),
		O("title", String, "A new title."),
		O("parent", Uri, "A space or document to move a page to. A page is a document attached to a space or a document; others stay with their entity."),
		O("after", docId, "Puts it right after this document of the same parent."),
		O("before", docId, "Puts it right before this document of the same parent. With after, between the two. With neither, a page moved to a new parent goes last."))
	read := b.Struct(134, "ReadDocument", "A document's content to read.",
		F("id", docId, "The document."),
		F("format", format, "In this format."),
		O("version", UUID, "At this saved version. Absent: as it is now."))
	docContent := b.Struct(135, "DocumentContent", "A document's content.",
		F("id", docId, "The document."),
		F("title", String, "Its title."),
		F("content", content, "Its content."))
	insertAt := b.Struct(136, "InsertAt", "Content to insert after a heading.",
		F("after", String, "The heading's text."),
		F("content", content, "The content."))
	setSection := b.Struct(137, "SetSection", "A section's new content.",
		F("heading", String, "The section's heading. It is added at the end when missing."),
		F("content", content, "Its new content, under the heading."))
	editOp := b.Union(138, "EditOp", "An edit made on the server, merged with live edits.",
		V("replace", content, "Replace everything."),
		V("append", content, "Add at the end."),
		V("insert", insertAt, "Insert after a heading."),
		V("setSection", setSection, "Replace a section."))
	edit := b.Struct(139, "EditDocument", "Edits to make, as the caller.",
		F("id", docId, "The document."),
		F("ops", List(editOp), "The edits, in order."))
	edited := b.Struct(140, "Edited", "What edits did.",
		F("blocks", Uint, "How many blocks the document has now."))
	sync := b.Struct(141, "SyncRequest", "Opening a document for live editing.",
		F("id", docId, "The document."),
		F("data", ByteStream(), "Yjs sync and awareness messages from the caller, until it ends the call."))
	synced := b.Struct(142, "SyncStream", "A document open for live editing.",
		F("document", info, "The document."),
		F("readOnly", Bool, "Whether the caller's updates are refused, for one with view only."),
		F("data", ByteStream(), "Yjs sync and awareness messages to the caller, starting with the server's state vector."))
	versionKind := b.Enum(143, "VersionKind", "Why a version was saved.",
		E(131, "auto", "Saved by itself, from time to time."),
		E(132, "named", "Saved by someone, with a name."),
		E(133, "restore", "The state before a restore."))
	version := b.Struct(144, "Version", "A saved version of a document.",
		F("id", UUID, "Its id."),
		F("document", docId, "The document."),
		O("name", String, "Its name."),
		F("kind", versionKind, "Why it was saved."),
		F("createdAt", Time, "When."),
		F("createdBy", Principal, "Who."),
		F("size", Uint, "Its size in bytes."))
	saveVersion := b.Struct(145, "SaveVersion", "Saving a version now.",
		F("id", docId, "The document."),
		F("name", String, "Its name."))
	restore := b.Struct(146, "RestoreVersion", "Going back to a version.",
		F("id", docId, "The document."),
		F("version", UUID, "The version."))
	convert := b.Struct(147, "Convert", "Content to convert, with no document.",
		F("content", content, "The content."),
		F("to", format, "The format to convert to."))
	b.Service(0, "Documents", "Documents and their content.").
		Method(0, "create", create, info, "Makes a document attached to an entity.", errs(invalid, notFound, denied)).
		Method(1, "get", docId, info, "A document's record and the caller's level on it.", idem, errs(notFound)).
		Method(2, "list", Uri, List(info), "The documents attached to an entity, in their order.", idem).
		Method(3, "update", update, info, "Changes a document's title or place. Needs use on it; moving a page to another parent needs use there too, and manage on the page when the parent is in another space.", errs(notFound, invalid, denied)).
		Method(4, "delete", docId, Unit, "Deletes a document. Needs manage on it.", idem, errs(denied)).
		Method(5, "read", read, docContent, "A document's content as Markdown, ProseMirror JSON or text.", idem, errs(notFound)).
		Method(6, "edit", edit, edited, "Edits a document on the server, merged with live edits.", errs(notFound, invalid, denied)).
		Method(7, "sync", sync, synced, "Opens a document for live editing: Yjs messages as byte streams both ways.", errs(notFound)).
		Method(8, "versions", docId, List(version), "A document's saved versions, newest first.", idem, errs(notFound)).
		Method(9, "saveVersion", saveVersion, version, "Saves the document's state now as a named version.", errs(notFound, denied)).
		Method(10, "restore", restore, version, "Makes a saved version the document's state again, saving the state before it as a version.", errs(notFound, denied)).
		Method(11, "convert", convert, content, "Converts content between Markdown, ProseMirror JSON and text.", idem, errs(invalid))
}
