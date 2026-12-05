package vcstest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
)

// Harness is a provider under test: an empty repository with a working
// copy, which Contract fills.
type Harness struct {
	Ctx context.Context
	// Call calls a method (Service.method) of the provider's facet.
	Call func(method string, in any) (any, error)
	// Repo is the repository's locator.
	Repo string
	// Write puts a file in the working copy as an editor would; nil data
	// deletes it.
	Write func(path string, data []byte)
	// WriteAt puts a file in another working copy's locator, when the
	// provider supports linked working copies. Optional.
	WriteAt func(repo, path string, data []byte)
}

type contract struct {
	t  *testing.T
	h  Harness
	ty *sval.Types
	ab []string
}

// Contract checks a provider against what rookery.vcs@1 promises: reading,
// the working copy, commits, branches and merges, locks, and refusing what
// it has no ability for. It needs workingCopy and either localCommits or
// serverCommits; the rest it checks when the provider declares them.
func Contract(t *testing.T, h Harness) {
	t.Helper()
	c := &contract{t: t, h: h, ty: sval.New(conform.Facet(interfaces.Vcs, ""))}
	info := c.fields("RepoInfo", c.must("Repository.info", c.repo()))
	if info["label"] == "" {
		t.Fatalf("info has no label: %v", info)
	}
	for _, a := range sval.List(info, "abilities") {
		c.ab = append(c.ab, c.ty.EnumName(a))
	}
	if !c.has("workingCopy") || !c.has("localCommits") && !c.has("serverCommits") {
		t.Fatalf("the contract needs workingCopy and commits; the provider has %v", c.ab)
	}

	// A first commit.
	h.Write("a.txt", []byte("one\n"))
	h.Write("dir/b.txt", []byte("two\n"))
	h.Write("bin.dat", []byte{0, 1, 2})
	if got := c.changed(); !slices.Equal(got, []string{"a.txt", "bin.dat", "dir/b.txt"}) {
		t.Fatalf("the working copy's changes: %v", got)
	}
	r1 := c.commit("first")
	if len(sval.List(r1, "parents")) != 0 || r1["message"] != "first" || r1["draft"] != c.has("localCommits") {
		t.Fatalf("the first revision: %v", r1)
	}
	if got := c.kinds(r1); got["a.txt"] != "added" || got["dir/b.txt"] != "added" || got["bin.dat"] != "added" {
		t.Fatalf("the first revision's changes: %v", got)
	}
	if got := c.changed(); len(got) != 0 {
		t.Fatalf("changes left after the commit: %v", got)
	}
	info = c.fields("RepoInfo", c.must("Repository.info", c.repo()))
	cur, _ := info["current"].(string)
	if cur == "" {
		t.Fatalf("no current branch after a commit: %v", info)
	}

	// Reading.
	tree := c.tree("")
	if !slices.Equal(tree, []string{"folder:dir", "file:a.txt", "file:bin.dat"}) {
		t.Fatalf("the root: %v", tree)
	}
	if got := c.tree("dir"); !slices.Equal(got, []string{"file:b.txt"}) {
		t.Fatalf("dir: %v", got)
	}
	read := func(rev, path string) map[string]any {
		m := map[string]any{"repo": h.Repo, "path": path}
		if rev != "" {
			m["revision"] = rev
		}
		return c.fields("FileContent", c.must("Repository.read", c.ty.MustStruct("ReadFile", m)))
	}
	if f := read(r1["id"].(string), "a.txt"); string(f["data"].([]byte)) != "one\n" || f["binary"] != false || f["size"] != uint64(4) {
		t.Fatalf("a.txt at the first revision: %v", f)
	}
	if f := read(cur, "bin.dat"); f["binary"] != true {
		t.Fatalf("bin.dat: %v", f)
	}
	if f := c.fields("FileContent", c.must("Repository.read", c.ty.MustStruct("ReadFile",
		map[string]any{"repo": h.Repo, "path": "a.txt", "offset": uint64(1), "limit": uint64(2)}))); string(f["data"].([]byte)) != "ne" || f["truncated"] != true {
		t.Fatalf("part of a.txt: %v", f)
	}

	// A second commit: a change and a delete.
	h.Write("a.txt", []byte("one\nmore\n"))
	h.Write("dir/b.txt", nil)
	if got := c.statusKinds(); got["a.txt"] != "modified" || got["dir/b.txt"] != "deleted" {
		t.Fatalf("the working copy after editing: %v", got)
	}
	if d := c.diff(map[string]any{}); !strings.Contains(d["a.txt"], "+more") {
		t.Fatalf("the working copy's diff: %v", d)
	}
	r2 := c.commit("second")
	if p := sval.List(r2, "parents"); len(p) != 1 || p[0] != r1["id"] {
		t.Fatalf("the second revision's parents: %v", r2)
	}
	d := c.diff(map[string]any{"from": r1["id"], "to": r2["id"]})
	if !strings.Contains(d["a.txt"], "+more") || len(d) != 2 {
		t.Fatalf("the diff of the two revisions: %v", d)
	}
	if _, ok := d["dir/b.txt"]; !ok {
		t.Fatalf("the diff misses the delete: %v", d)
	}

	// The log, with paging and a path.
	if got := c.log(map[string]any{}); !slices.Equal(got, []string{r2["id"].(string), r1["id"].(string)}) {
		t.Fatalf("the log: %v", got)
	}
	page := c.fields("LogPage", c.must("Repository.log", c.ty.MustStruct("LogQuery", map[string]any{"repo": h.Repo, "limit": uint64(1)})))
	if len(sval.List(page, "revisions")) != 1 || page["next"] == nil {
		t.Fatalf("a page of one: %v", page)
	}
	if got := c.log(map[string]any{"after": page["next"]}); !slices.Equal(got, []string{r1["id"].(string)}) {
		t.Fatalf("the page after: %v", got)
	}
	if got := c.log(map[string]any{"path": "dir"}); !slices.Equal(got, []string{r2["id"].(string), r1["id"].(string)}) {
		t.Fatalf("the log of dir: %v", got)
	}
	if got := c.log(map[string]any{"path": "bin.dat"}); !slices.Equal(got, []string{r1["id"].(string)}) {
		t.Fatalf("the log of bin.dat: %v", got)
	}
	_, err := h.Call("Repository.revision", c.ty.MustStruct("RevisionRef", map[string]any{"repo": h.Repo, "revision": "no-such-revision"}))
	c.wantCode("an unknown revision", err, status.NotFound)

	// Branches.
	branches := c.branches()
	if branches[cur] != r2["id"] {
		t.Fatalf("the branches: %v", branches)
	}
	if c.has("branches") {
		c.must("WorkingCopy.createBranch", c.ty.MustStruct("NewBranch", map[string]any{"repo": h.Repo, "name": "feature", "switch": true}))
		h.Write("c.txt", []byte("three\n"))
		r3 := c.commit("third")
		if c.branches()["feature"] != r3["id"] || c.branches()[cur] != r2["id"] {
			t.Fatalf("the branches after committing on one: %v", c.branches())
		}
		c.must("WorkingCopy.switchBranch", c.ty.MustStruct("BranchRef", map[string]any{"repo": h.Repo, "branch": cur}))
		if got := c.tree(""); slices.Contains(got, "file:c.txt") {
			t.Fatalf("c.txt after switching back: %v", got)
		}
		if c.has("merge") {
			m := c.fields("Revision", c.must("WorkingCopy.merge", c.ty.MustStruct("Merge", map[string]any{"repo": h.Repo, "source": "feature",
				"target": cur, "message": "Merge feature"})))
			if c.branches()[cur] != m["id"] {
				t.Fatalf("the merge did not move %s: %v", cur, m)
			}
			if f := read(cur, "c.txt"); string(f["data"].([]byte)) != "three\n" {
				t.Fatalf("c.txt after the merge: %v", f)
			}
		}
		c.must("WorkingCopy.deleteBranch", c.ty.MustStruct("BranchRef", map[string]any{"repo": h.Repo, "branch": "feature"}))
		if _, ok := c.branches()["feature"]; ok {
			t.Fatal("the deleted branch is still there")
		}
	}

	// Locks.
	if c.has("locks") {
		locks := c.must("WorkingCopy.lock", c.paths("a.txt")).([]any)
		if len(locks) != 1 || c.fields("Lock", locks[0])["path"] != "a.txt" {
			t.Fatalf("lock: %v", locks)
		}
		if got := c.must("WorkingCopy.locks", c.repo()).([]any); len(got) != 1 {
			t.Fatalf("locks: %v", got)
		}
		c.must("WorkingCopy.unlock", c.paths("a.txt"))
		if got := c.must("WorkingCopy.locks", c.repo()).([]any); len(got) != 0 {
			t.Fatalf("locks after unlock: %v", got)
		}
	}

	// Linked working copies.
	if c.has("worktrees") {
		curHead := c.branches()[cur]
		wts := c.worktrees()
		if len(wts) != 1 || wts[0]["main"] != true || wts[0]["branch"] != cur || wts[0]["head"] != curHead {
			t.Fatalf("the initial worktrees: %v", wts)
		}
		wt1Path := h.Repo + "-wt1"
		wt1 := c.fields("Worktree", c.must("WorkingCopy.addWorktree", c.ty.MustStruct("NewWorktree", map[string]any{
			"repo": h.Repo, "path": wt1Path, "branch": "wt-new", "create": true, "from": r1["id"],
		})))
		if wt1["path"] != wt1Path || wt1["branch"] != "wt-new" || wt1["head"] != r1["id"] || wt1["main"] != false {
			t.Fatalf("added worktree: %v", wt1)
		}
		if got := c.worktrees(); len(got) != 2 {
			t.Fatalf("worktrees after add: %v", got)
		}
		wtInfo := c.fields("RepoInfo", c.must("Repository.info", c.ty.MustStruct("Repo", map[string]any{"repo": wt1Path})))
		if wtInfo["current"] != "wt-new" {
			t.Fatalf("worktree info: %v", wtInfo)
		}
		if f := c.fields("FileContent", c.must("Repository.read", c.ty.MustStruct("ReadFile",
			map[string]any{"repo": wt1Path, "path": "a.txt"}))); string(f["data"].([]byte)) != "one\n" {
			t.Fatalf("a.txt in worktree: %v", f)
		}
		if h.WriteAt != nil {
			h.WriteAt(wt1Path, "dirty.txt", []byte("dirty\n"))
			_, err := h.Call("WorkingCopy.removeWorktree", c.ty.MustStruct("RemoveWorktree", map[string]any{"repo": h.Repo, "path": wt1Path, "force": false}))
			c.wantCode("removing a dirty worktree", err, status.FailedPrecondition)
			c.must("WorkingCopy.removeWorktree", c.ty.MustStruct("RemoveWorktree", map[string]any{"repo": h.Repo, "path": wt1Path, "force": true}))
		} else {
			c.must("WorkingCopy.removeWorktree", c.ty.MustStruct("RemoveWorktree", map[string]any{"repo": h.Repo, "path": wt1Path, "force": false}))
		}
		if c.has("branches") {
			c.must("WorkingCopy.createBranch", c.ty.MustStruct("NewBranch", map[string]any{"repo": h.Repo, "name": "wt-existing", "switch": false}))
			wt2Path := h.Repo + "-wt2"
			wt2 := c.fields("Worktree", c.must("WorkingCopy.addWorktree", c.ty.MustStruct("NewWorktree", map[string]any{
				"repo": h.Repo, "path": wt2Path, "branch": "wt-existing", "create": false,
			})))
			if wt2["path"] != wt2Path || wt2["branch"] != "wt-existing" || wt2["head"] != curHead || wt2["main"] != false {
				t.Fatalf("added worktree on existing branch: %v", wt2)
			}
			c.must("WorkingCopy.removeWorktree", c.ty.MustStruct("RemoveWorktree", map[string]any{"repo": h.Repo, "path": wt2Path, "force": false}))
			c.must("WorkingCopy.deleteBranch", c.ty.MustStruct("BranchRef", map[string]any{"repo": h.Repo, "branch": "wt-new"}))
			c.must("WorkingCopy.deleteBranch", c.ty.MustStruct("BranchRef", map[string]any{"repo": h.Repo, "branch": "wt-existing"}))
		}
		_, err := h.Call("WorkingCopy.removeWorktree", c.ty.MustStruct("RemoveWorktree", map[string]any{"repo": h.Repo, "path": h.Repo, "force": false}))
		c.wantCode("removing the main worktree", err, status.FailedPrecondition)
		if got := c.worktrees(); len(got) != 1 {
			t.Fatalf("worktrees after remove: %v", got)
		}
	}

	// What the provider cannot do, it refuses.
	refuse := map[string]struct {
		method string
		in     any
	}{
		"staging":      {"WorkingCopy.stage", c.paths()},
		"tags":         {"Repository.tags", c.repo()},
		"stacks":       {"WorkingCopy.stack", c.repo()},
		"locks":        {"WorkingCopy.locks", c.repo()},
		"localCommits": {"WorkingCopy.push", c.ty.MustStruct("Push", map[string]any{"repo": h.Repo})},
		"worktrees":    {"WorkingCopy.worktrees", c.repo()},
	}
	for ability, m := range refuse {
		if !c.has(ability) {
			_, err := h.Call(m.method, m.in)
			c.wantCode("without "+ability+", "+m.method, err, status.FailedPrecondition)
		}
	}
	if !c.has("worktrees") {
		_, err := h.Call("WorkingCopy.addWorktree", c.ty.MustStruct("NewWorktree", map[string]any{
			"repo": h.Repo, "path": h.Repo + "-wt", "branch": "wt", "create": true,
		}))
		c.wantCode("without worktrees, WorkingCopy.addWorktree", err, status.FailedPrecondition)
		_, err = h.Call("WorkingCopy.removeWorktree", c.ty.MustStruct("RemoveWorktree", map[string]any{
			"repo": h.Repo, "path": h.Repo + "-wt", "force": false,
		}))
		c.wantCode("without worktrees, WorkingCopy.removeWorktree", err, status.FailedPrecondition)
	}
}

func (c *contract) has(ability string) bool { return slices.Contains(c.ab, ability) }

func (c *contract) repo() any { return c.ty.MustStruct("Repo", map[string]any{"repo": c.h.Repo}) }

func (c *contract) paths(p ...string) any {
	return c.ty.MustStruct("Paths", map[string]any{"repo": c.h.Repo, "paths": anys(p)})
}

func (c *contract) must(method string, in any) any {
	c.t.Helper()
	out, err := c.h.Call(method, in)
	if err != nil {
		c.t.Fatalf("%s: %v", method, err)
	}
	return out
}

func (c *contract) fields(typ string, v any) map[string]any {
	c.t.Helper()
	m, err := c.ty.Fields(typ, v)
	if err != nil {
		c.t.Fatalf("%s: %v", typ, err)
	}
	return m
}

func (c *contract) wantCode(what string, err error, code status.Code) {
	c.t.Helper()
	var se *session.Error
	if !errors.As(err, &se) || se.Code != code {
		c.t.Fatalf("%s: %v, want %s", what, err, code)
	}
}

// statusKinds are the working copy's changed paths and how, of every group.
func (c *contract) statusKinds() map[string]string {
	c.t.Helper()
	w := c.fields("WorkingState", c.must("WorkingCopy.status", c.repo()))
	out := map[string]string{}
	for _, x := range sval.List(w, "changes") {
		ch := c.fields("PathChange", x)
		out[ch["path"].(string)] = c.ty.EnumName(ch["kind"])
	}
	return out
}

func (c *contract) changed() []string {
	c.t.Helper()
	var out []string
	for p := range c.statusKinds() {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

// commit stages what changed, where there is a staging area, and commits.
func (c *contract) commit(msg string) map[string]any {
	c.t.Helper()
	if c.has("staging") {
		w := c.fields("WorkingState", c.must("WorkingCopy.stage", c.paths()))
		if len(sval.List(w, "groups")) == 0 {
			c.t.Fatalf("a provider with staging names no groups: %v", w)
		}
	}
	return c.fields("Revision", c.must("WorkingCopy.commit", c.ty.MustStruct("Commit", map[string]any{"repo": c.h.Repo, "message": msg, "paths": []any{}})))
}

func (c *contract) kinds(rev map[string]any) map[string]string {
	c.t.Helper()
	full := c.fields("Revision", c.must("Repository.revision", c.ty.MustStruct("RevisionRef", map[string]any{"repo": c.h.Repo, "revision": rev["id"]})))
	out := map[string]string{}
	for _, x := range sval.List(full, "changes") {
		ch := c.fields("PathChange", x)
		out[ch["path"].(string)] = c.ty.EnumName(ch["kind"])
		if ch["path"] == "bin.dat" && ch["binary"] != true {
			c.t.Fatalf("bin.dat is not binary: %v", ch)
		}
	}
	return out
}

func (c *contract) tree(path string) []string {
	c.t.Helper()
	m := map[string]any{"repo": c.h.Repo}
	if path != "" {
		m["path"] = path
	}
	var out []string
	for _, x := range c.must("Repository.tree", c.ty.MustStruct("TreeQuery", m)).([]any) {
		e := c.fields("TreeEntry", x)
		out = append(out, c.ty.EnumName(e["kind"])+":"+e["name"].(string))
	}
	return out
}

// diff are patches by path; a binary file's is "binary".
func (c *contract) diff(q map[string]any) map[string]string {
	c.t.Helper()
	q["repo"], q["paths"] = c.h.Repo, []any{}
	out := map[string]string{}
	for _, x := range c.must("Repository.diff", c.ty.MustStruct("DiffQuery", q)).([]any) {
		d := c.fields("FileDiff", x)
		p, _ := d["patch"].(string)
		if d["binary"] == true {
			if p != "" {
				c.t.Fatalf("a binary file has a patch: %v", d)
			}
			p = "binary"
		}
		out[d["path"].(string)] = p
	}
	return out
}

func (c *contract) log(q map[string]any) []string {
	c.t.Helper()
	q["repo"] = c.h.Repo
	page := c.fields("LogPage", c.must("Repository.log", c.ty.MustStruct("LogQuery", q)))
	var out []string
	for _, x := range sval.List(page, "revisions") {
		out = append(out, c.fields("Revision", x)["id"].(string))
	}
	return out
}

func (c *contract) branches() map[string]string {
	c.t.Helper()
	out := map[string]string{}
	for _, x := range c.must("Repository.branches", c.repo()).([]any) {
		b := c.fields("Branch", x)
		out[b["name"].(string)] = b["head"].(string)
	}
	return out
}

func (c *contract) worktrees() []map[string]any {
	c.t.Helper()
	var out []map[string]any
	for _, x := range c.must("WorkingCopy.worktrees", c.repo()).([]any) {
		out = append(out, c.fields("Worktree", x))
	}
	return out
}
