package interfaces

import . "github.com/aiviarium/magpie/interfaces/idl"

// rookery.vcs@1: a version control provider. One facet serves any number
// of repositories, each named by the provider's own locator, the repo
// field of every input. Rookery holds no repositories: rookery.sources
// registers a repository as a provider's facet and a locator, and callers
// call the provider with that locator.
//
// The model is git-like without being git. Revisions and branches are
// opaque strings with a label for people, never hashes the caller parses.
// What a provider can do beyond reading is its abilities: a method whose
// ability the provider does not declare fails with failed_precondition,
// and a caller offers only what is declared.
func vcsDef(b *Builder) {
	ability := b.Enum(128, "Ability", "Something a provider can do beyond reading.",
		E(128, "workingCopy", "A repository is a checkout or workspace with local changes: status, switch."),
		E(129, "staging", "Changes are staged before a commit: stage, unstage."),
		E(130, "localCommits", "Commits stay in the working copy until they are pushed: commit, push."),
		E(131, "serverCommits", "A commit goes straight to the server: commit, with no push."),
		E(132, "locks", "Files are locked for one person at a time: lock, unlock, locks."),
		E(133, "sparse", "A workspace holds only some paths: setSparse."),
		E(134, "stacks", "Changes stack on each other as drafts: stack."),
		E(135, "rewrite", "History can be rewritten: amend."),
		E(136, "branches", "Branches are made and deleted here: createBranch, deleteBranch."),
		E(137, "merge", "One branch is merged onto another here: merge."),
		E(138, "tags", "Revisions have tags: tags."),
		E(151, "worktrees", "A repository can have linked working copies at other paths: worktrees, addWorktree, removeWorktree."))
	repo := b.Struct(129, "Repo", "A repository of the provider.",
		F("repo", String, "The provider's locator of it, as rookery.sources holds it."))
	info := b.Struct(130, "RepoInfo", "What a repository is.",
		F("label", String, "Its name for people."),
		O("defaultBranch", String, "The branch work goes onto."),
		O("current", String, "The branch the working copy is on."),
		F("abilities", List(ability), "What the provider can do with it."),
		F("sparse", List(String), "The paths a sparse workspace holds. Empty: all of them."),
		O("webUrl", String, "Where people see it on the web."))
	person := b.Struct(131, "Signature", "Who wrote a revision.",
		F("name", String, "Their name, as the revision holds it."),
		O("email", String, "Their address, as the revision holds it."),
		O("principal", Principal, "The person in Rookery, when the provider knows them."))
	changeKind := b.Enum(132, "ChangeKind", "How a path changed.",
		E(139, "added", "It is new."),
		E(140, "modified", "Its content changed."),
		E(141, "deleted", "It is gone."),
		E(142, "renamed", "It moved, from from."),
		E(143, "copied", "It was copied, from from."),
		E(144, "typeChanged", "It became another kind of entry, such as a link."),
		E(145, "conflicted", "A merge left it in conflict."),
		E(146, "untracked", "It is in the working copy and not under version control."))
	change := b.Struct(133, "PathChange", "A path that changed.",
		F("path", String, "The path, with / between parts."),
		F("kind", changeKind, "How it changed."),
		O("from", String, "Where it came from, when renamed or copied."),
		O("group", String, "The working copy's group it is in, such as staged, when the provider groups changes."),
		F("binary", Bool, "Whether its content is binary."))
	branch := b.Struct(134, "Branch", "A named, movable reference to a revision.",
		F("name", String, "Its name, which callers pass back."),
		F("label", String, "Its name for people."),
		F("head", String, "The revision it points at."),
		O("upstream", String, "The branch it follows elsewhere."),
		O("ahead", Uint, "Revisions it has that its upstream lacks."),
		O("behind", Uint, "Revisions its upstream has that it lacks."),
		F("current", Bool, "Whether the working copy is on it."))
	tag := b.Struct(135, "Tag", "A named, fixed reference to a revision.",
		F("name", String, "Its name."),
		F("revision", String, "The revision."),
		O("message", String, "What it says, when annotated."))
	revision := b.Struct(136, "Revision", "A revision.",
		F("id", String, "Its id, opaque: callers pass it back and never parse it."),
		F("label", String, "A short name for people, such as an abbreviated hash or a number."),
		F("parents", List(String), "The revisions it follows, the first first."),
		F("author", person, "Who wrote it."),
		F("at", Time, "When it was made."),
		F("message", String, "What it says."),
		O("changes", List(change), "The paths it changed, when asked for one revision."),
		F("draft", Bool, "Whether it is a draft not yet shared, such as an unpushed commit or a stacked change."))
	logQuery := b.Struct(137, "LogQuery", "Revisions, newest first.",
		F("repo", String, "The repository."),
		O("from", String, "Back from this revision or branch. Absent: the current branch, else the default."),
		O("path", String, "Only revisions that changed this path."),
		pageLimit, pageAfter)
	logPage := b.Struct(138, "LogPage", "A page of revisions.",
		F("revisions", List(revision), "Newest first."),
		pageNext)
	revRef := b.Struct(139, "RevisionRef", "One revision.",
		F("repo", String, "The repository."),
		F("revision", String, "A revision or a branch."))
	diffQuery := b.Struct(140, "DiffQuery", "The differences between two states.",
		F("repo", String, "The repository."),
		O("from", String, "The old revision or branch. Absent with to: to's first parent."),
		O("to", String, "The new revision or branch. Absent: the working copy."),
		F("paths", List(String), "Only these paths, or below them. Empty: all."),
		O("group", String, "Of the working copy, only this group, such as staged."),
		O("maxBytes", Uint, "At most this much patch text in all; files past it come without their patch."))
	fileDiff := b.Struct(141, "FileDiff", "How one file differs.",
		F("path", String, "The path."),
		F("kind", changeKind, "How it changed."),
		O("from", String, "Where it came from, when renamed or copied."),
		F("binary", Bool, "Whether it is binary. A binary file never has a patch."),
		O("patch", String, "The unified diff of its text, with three lines of context."),
		F("truncated", Bool, "Whether its patch was left out or cut for size."))
	treeQuery := b.Struct(142, "TreeQuery", "The entries of a folder.",
		F("repo", String, "The repository."),
		O("revision", String, "At this revision or branch. Absent: the working copy, else the default branch."),
		O("path", String, "The folder. Absent: the root."))
	entryKind := b.Enum(143, "EntryKind", "What an entry of a tree is.",
		E(147, "file", "A file."),
		E(148, "folder", "A folder."),
		E(149, "link", "A symbolic link."),
		E(150, "other", "Something else, such as a nested repository."))
	entry := b.Struct(144, "TreeEntry", "An entry of a folder.",
		F("path", String, "Its path from the root."),
		F("name", String, "Its name."),
		F("kind", entryKind, "What it is."),
		O("size", Uint, "A file's size in bytes."),
		O("locked", String, "Who holds a lock on it, when the provider has locks."))
	readQuery := b.Struct(145, "ReadFile", "A file's content.",
		F("repo", String, "The repository."),
		O("revision", String, "At this revision or branch. Absent: the working copy, else the default branch."),
		F("path", String, "The file."),
		O("offset", Uint, "From this byte."),
		O("limit", Uint, "At most this many bytes (default and most 1 MiB)."))
	content := b.Struct(146, "FileContent", "Part of a file.",
		F("path", String, "The file."),
		F("size", Uint, "Its whole size in bytes."),
		F("data", Bytes, "The bytes read."),
		F("binary", Bool, "Whether it looks binary."),
		F("truncated", Bool, "Whether there is more after data."))
	working := b.Struct(147, "WorkingState", "A working copy's changes.",
		O("branch", String, "The branch it is on."),
		O("head", String, "The revision it is at."),
		F("changes", List(change), "Its changed paths. With groups, a path can be in more than one."),
		F("groups", List(String), "The provider's groups of changes, in order, such as staged and unstaged. Empty: none."))
	paths := b.Struct(148, "Paths", "Paths of a repository.",
		F("repo", String, "The repository."),
		F("paths", List(String), "The paths. Empty: every changed path, for stage and unstage."))
	commit := b.Struct(149, "Commit", "A commit to make.",
		F("repo", String, "The repository."),
		F("message", String, "What it says."),
		F("paths", List(String), "Only these paths. Empty: what is staged, or with no staging area every change."),
		O("principal", Principal, "Who it is for, when the provider maps people to authors."))
	push := b.Struct(150, "Push", "Sending local commits.",
		F("repo", String, "The repository."),
		O("branch", String, "This branch. Absent: the current one."))
	newBranch := b.Struct(151, "NewBranch", "A branch to make.",
		F("repo", String, "The repository."),
		F("name", String, "Its name."),
		O("from", String, "At this revision or branch. Absent: the current revision."),
		F("switch", Bool, "Switch the working copy to it."))
	branchRef := b.Struct(152, "BranchRef", "One branch.",
		F("repo", String, "The repository."),
		F("branch", String, "The branch."))
	merge := b.Struct(153, "Merge", "Merging one branch or revision onto a branch.",
		F("repo", String, "The repository."),
		F("source", String, "The branch or revision to merge."),
		F("target", String, "The branch it goes onto."),
		O("message", String, "The message of the revision a merge makes."))
	lock := b.Struct(154, "Lock", "A file locked for one person.",
		F("path", String, "The file."),
		F("holder", String, "Who holds it, as the provider names them."),
		O("principal", Principal, "The person in Rookery, when the provider knows them."),
		F("since", Time, "Since when."))
	sparse := b.Struct(155, "Sparse", "The paths a workspace holds.",
		F("repo", String, "The repository."),
		F("paths", List(String), "The paths. Empty: all of them."))
	worktree := b.Struct(156, "Worktree", "A working copy of a repository, such as a git worktree.",
		F("path", String, "Its locator, such as a path on the host."),
		O("branch", String, "The branch it is on."),
		O("head", String, "The revision it is at."),
		F("main", Bool, "Whether this is the repository's main working copy."))
	newWorktree := b.Struct(157, "NewWorktree", "A linked working copy to add.",
		F("repo", String, "The repository."),
		F("path", String, "Its locator, such as a path on the host."),
		F("branch", String, "The branch to check out, or the new branch to make when create is set."),
		F("create", Bool, "Make a new branch instead of checking out an existing one."),
		O("from", String, "Start the new branch at this revision or branch. Absent: the current revision."))
	removeWorktree := b.Struct(158, "RemoveWorktree", "A linked working copy to remove.",
		F("repo", String, "The repository."),
		F("path", String, "The linked working copy's locator."),
		F("force", Bool, "Remove it even when it has uncommitted changes."))
	b.Service(0, "Repository", "Reading a repository.").
		Method(0, "info", repo, info, "What a repository is and what the provider can do with it.", idem, errs(notFound)).
		Method(1, "branches", repo, List(branch), "Its branches.", idem, errs(notFound)).
		Method(2, "tags", repo, List(tag), "Its tags. Needs tags.", idem, errs(notFound, precondition)).
		Method(3, "log", logQuery, logPage, "Revisions, newest first.", idem, errs(invalid, notFound)).
		Method(4, "revision", revRef, revision, "One revision, with the paths it changed.", idem, errs(notFound)).
		Method(5, "diff", diffQuery, List(fileDiff), "How files differ between two revisions, or a revision and the working copy.", idem, errs(invalid, notFound)).
		Method(6, "tree", treeQuery, List(entry), "A folder's entries, folders first.", idem, errs(notFound)).
		Method(7, "read", readQuery, content, "Part of a file's content.", idem, errs(invalid, notFound))
	b.Service(1, "WorkingCopy", "Changing a repository, as its abilities allow.").
		Method(20, "status", repo, working, "The working copy's changes. Needs workingCopy.", idem, errs(notFound, precondition)).
		Method(21, "stage", paths, working, "Stages paths. Needs staging.", idem, errs(invalid, notFound, precondition)).
		Method(22, "unstage", paths, working, "Unstages paths. Needs staging.", idem, errs(invalid, notFound, precondition)).
		Method(23, "commit", commit, revision, "Makes a revision of the changes. Needs localCommits or serverCommits.", errs(invalid, notFound, precondition)).
		Method(24, "push", push, Unit, "Sends local commits to where the branch goes. Needs localCommits.", errs(notFound, precondition, unavailable)).
		Method(25, "switchBranch", branchRef, working, "Switches the working copy to a branch. Needs workingCopy.", errs(notFound, precondition)).
		Method(26, "createBranch", newBranch, branch, "Makes a branch. Needs branches.", errs(invalid, exists, notFound, precondition)).
		Method(27, "deleteBranch", branchRef, Unit, "Deletes a branch. Needs branches.", idem, errs(precondition)).
		Method(28, "merge", merge, revision, "Merges onto a branch and answers its new head. Needs merge.", errs(invalid, notFound, precondition, aborted)).
		Method(29, "amend", commit, revision, "Replaces the current revision with one of these changes and this message. Needs rewrite.", errs(invalid, notFound, precondition)).
		Method(30, "stack", repo, List(revision), "The current stack of draft changes, the bottom first. Needs stacks.", idem, errs(notFound, precondition)).
		Method(31, "locks", repo, List(lock), "The files locked. Needs locks.", idem, errs(notFound, precondition)).
		Method(32, "lock", paths, List(lock), "Locks files for the caller. Needs locks.", errs(invalid, notFound, precondition, aborted)).
		Method(33, "unlock", paths, Unit, "Unlocks files the caller holds. Needs locks.", idem, errs(invalid, precondition)).
		Method(34, "setSparse", sparse, info, "Sets the paths a workspace holds. Needs sparse.", errs(invalid, notFound, precondition)).
		Method(35, "worktrees", repo, List(worktree), "The repository's working copies, the main one first. Needs worktrees.", idem, errs(notFound, precondition)).
		Method(36, "addWorktree", newWorktree, worktree, "Adds a linked working copy at a path, usable as a repository of its own. Needs worktrees.", errs(invalid, exists, notFound, denied, precondition)).
		Method(37, "removeWorktree", removeWorktree, Unit, "Removes a linked working copy. Refused when it has uncommitted changes unless force is set. Needs worktrees.", errs(invalid, notFound, denied, precondition))
}

// Vcs is the version control provider interface the platform's sources
// register repositories against. The platform serves no such facet and
// publishes no document for it: its definition is here for the tests'
// fake provider (api/vcstest) alone.
var Vcs = &Def{Name: "rookery.vcs", Version: "1.1.0",
	Implementers: "a provider's facet",
	Summary:      "A version control provider: a repository's branches, tags, revisions, diffs, trees and files.",
	define:       vcsDef}
