// Package vcstest holds what every rookery.vcs@1 provider is tested with:
// Contract, which runs the same checks against any provider's facet, and
// Fake, an in-memory provider that is not git.
//
// Fake is modelled on a centralized system such as Lore: a commit goes
// straight to the server, there is no staging area, revisions are
// numbered changelists rather than hashes, files can be locked for one
// person, and a workspace can hold only some paths. It shows that the
// interface fits more than git.
package vcstest

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
)

// Fake is an in-memory provider of repositories, each with one workspace.
type Fake struct {
	mu    sync.Mutex
	repos map[string]*fakeRepo
	next  int
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

type fakeRev struct {
	id      string
	parents []string
	author  string
	at      time.Time
	message string
	files   map[string][]byte
}

type fakeLock struct {
	holder string
	since  time.Time
}

type fakeRepo struct {
	label    string
	branches map[string]string // name: head revision, "" before the first commit
	revs     map[string]*fakeRev
	current  string
	work     map[string][]byte
	locks    map[string]fakeLock
	sparse   []string
}

// DefaultBranch is the branch a fake repository starts on.
const DefaultBranch = "main"

// NewFake makes a provider with no repositories.
func NewFake() *Fake { return &Fake{repos: map[string]*fakeRepo{}, next: 1000} }

// Create makes an empty repository at a locator.
func (f *Fake) Create(locator, label string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.repos[locator] = &fakeRepo{label: label, branches: map[string]string{DefaultBranch: ""}, revs: map[string]*fakeRev{},
		current: DefaultBranch, work: map[string][]byte{}, locks: map[string]fakeLock{}}
}

// Write puts a file in a repository's workspace; nil data deletes it.
func (f *Fake) Write(locator, path string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.repos[locator]
	if data == nil {
		delete(r.work, path)
		return
	}
	r.work[path] = bytes.Clone(data)
}

func (f *Fake) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now().UTC().Truncate(time.Millisecond)
}

var fakeAbilities = []string{"workingCopy", "serverCommits", "locks", "sparse", "branches", "merge"}

func failf(code status.Code, format string, args ...any) error {
	return session.Errorf(code, format, args...)
}

// Facet is the provider's rookery.vcs@1 facet, published under name.
func (f *Fake) Facet(name string) (*node.Facet, error) {
	t := sval.New(conform.Facet(interfaces.Vcs, name))
	h := func(typ string, body func(call *session.ServerCall, in map[string]any, r *fakeRepo) (any, error)) session.Handler {
		return session.HandlerFunc(func(ctx context.Context, call *session.ServerCall) (any, error) {
			v, err := call.Input()
			if err != nil {
				return nil, err
			}
			in, err := t.Fields(typ, v)
			if err != nil {
				return nil, err
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			r, ok := f.repos[sval.String(in, "repo")]
			if !ok {
				return nil, t.NotFound("repository", sval.String(in, "repo"))
			}
			return body(call, in, r)
		})
	}
	unable := func(typ, ability string) session.Handler {
		return h(typ, func(*session.ServerCall, map[string]any, *fakeRepo) (any, error) {
			return nil, failf(status.FailedPrecondition, "this provider has no %s", ability)
		})
	}
	return conform.Bind(interfaces.Vcs, name, map[string]session.Handler{
		"Repository.info": h("Repo", func(_ *session.ServerCall, _ map[string]any, r *fakeRepo) (any, error) { return f.info(t, r), nil }),
		"Repository.branches": h("Repo", func(_ *session.ServerCall, _ map[string]any, r *fakeRepo) (any, error) {
			names := slices.Sorted(func(yield func(string) bool) {
				for n, head := range r.branches {
					if head != "" && !yield(n) {
						return
					}
				}
			})
			out := make([]any, 0, len(names))
			for _, n := range names {
				out = append(out, t.MustStruct("Branch", map[string]any{"name": n, "label": n, "head": r.branches[n], "current": n == r.current}))
			}
			return out, nil
		}),
		"Repository.tags": unable("Repo", "tags"),
		"Repository.log": h("LogQuery", func(_ *session.ServerCall, in map[string]any, r *fakeRepo) (any, error) {
			from := sval.String(in, "from")
			if from == "" {
				from = r.current
			}
			head, err := r.resolve(t, from)
			if err != nil {
				return nil, err
			}
			path := sval.String(in, "path")
			limit := int(sval.Uint(in, "limit"))
			if limit <= 0 || limit > 100 {
				limit = 100
			}
			after, _ := in["after"].([]byte)
			var out []revOut
			skipping := len(after) > 0
			next := ""
			for id := head; id != ""; {
				rev := r.revs[id]
				if skipping {
					skipping = id != string(after)
				} else if path == "" || r.touches(rev, path) {
					if len(out) == limit {
						next = out[len(out)-1].id
						break
					}
					out = append(out, revOut{id, rev})
				}
				id = ""
				if len(rev.parents) > 0 {
					id = rev.parents[0]
				}
			}
			list := make([]any, len(out))
			for n, x := range out {
				list[n] = f.revision(t, r, x.rev, false)
			}
			page := map[string]any{"revisions": list}
			if next != "" {
				page["next"] = []byte(next)
			}
			return t.MustStruct("LogPage", page), nil
		}),
		"Repository.revision": h("RevisionRef", func(_ *session.ServerCall, in map[string]any, r *fakeRepo) (any, error) {
			id, err := r.resolve(t, sval.String(in, "revision"))
			if err != nil {
				return nil, err
			}
			if id == "" {
				return nil, t.NotFound("revision", sval.String(in, "revision"))
			}
			return f.revision(t, r, r.revs[id], true), nil
		}),
		"Repository.diff": h("DiffQuery", func(_ *session.ServerCall, in map[string]any, r *fakeRepo) (any, error) {
			var old, cur map[string][]byte
			to := sval.String(in, "to")
			if to == "" {
				cur = r.work
				old = r.headFiles(r.current)
			} else {
				id, err := r.resolve(t, to)
				if err != nil {
					return nil, err
				}
				cur = r.revs[id].files
				old = map[string][]byte{}
				if ps := r.revs[id].parents; len(ps) > 0 {
					old = r.revs[ps[0]].files
				}
			}
			if from := sval.String(in, "from"); from != "" {
				id, err := r.resolve(t, from)
				if err != nil {
					return nil, err
				}
				old = r.revs[id].files
			}
			paths := strings_(sval.List(in, "paths"))
			var out []any
			for _, c := range changes(old, cur) {
				if len(paths) > 0 && !slices.ContainsFunc(paths, func(p string) bool { return under(c.path, p) }) {
					continue
				}
				m := map[string]any{"path": c.path, "kind": t.Enum("ChangeKind." + c.kind), "binary": c.binary, "truncated": false}
				if !c.binary {
					m["patch"] = patch(c.path, old[c.path], cur[c.path], c.kind)
				}
				out = append(out, t.MustStruct("FileDiff", m))
			}
			return orEmpty(out), nil
		}),
		"Repository.tree": h("TreeQuery", func(_ *session.ServerCall, in map[string]any, r *fakeRepo) (any, error) {
			files, err := r.filesAt(t, sval.String(in, "revision"))
			if err != nil {
				return nil, err
			}
			dir := strings.Trim(sval.String(in, "path"), "/")
			type ent struct {
				name, kind string
				size       int
			}
			seen := map[string]ent{}
			for p, data := range files {
				rest, ok := p, dir == ""
				if dir != "" {
					rest, ok = strings.CutPrefix(p, dir+"/")
				}
				if !ok {
					continue
				}
				if first, _, deeper := strings.Cut(rest, "/"); deeper {
					seen[first] = ent{first, "folder", 0}
				} else {
					seen[rest] = ent{rest, "file", len(data)}
				}
			}
			if len(seen) == 0 && dir != "" {
				return nil, t.NotFound("folder", dir)
			}
			list := slices.Collect(func(yield func(ent) bool) {
				for _, e := range seen {
					if !yield(e) {
						return
					}
				}
			})
			slices.SortFunc(list, func(a, b ent) int {
				if a.kind != b.kind {
					return strings.Compare(b.kind, a.kind) // folders first
				}
				return strings.Compare(a.name, b.name)
			})
			out := make([]any, len(list))
			for n, e := range list {
				p := e.name
				if dir != "" {
					p = dir + "/" + e.name
				}
				m := map[string]any{"path": p, "name": e.name, "kind": t.Enum("EntryKind." + e.kind)}
				if e.kind == "file" {
					m["size"] = uint64(e.size)
					if l, ok := r.locks[p]; ok {
						m["locked"] = l.holder
					}
				}
				out[n] = t.MustStruct("TreeEntry", m)
			}
			return out, nil
		}),
		"Repository.read": h("ReadFile", func(_ *session.ServerCall, in map[string]any, r *fakeRepo) (any, error) {
			files, err := r.filesAt(t, sval.String(in, "revision"))
			if err != nil {
				return nil, err
			}
			path := sval.String(in, "path")
			data, ok := files[path]
			if !ok {
				return nil, t.NotFound("file", path)
			}
			off := min(int(sval.Uint(in, "offset")), len(data))
			limit := int(sval.Uint(in, "limit"))
			if limit <= 0 || limit > 1<<20 {
				limit = 1 << 20
			}
			end := min(off+limit, len(data))
			return t.MustStruct("FileContent", map[string]any{"path": path, "size": uint64(len(data)), "data": data[off:end],
				"binary": isBinary(data), "truncated": end < len(data)}), nil
		}),
		"WorkingCopy.status": h("Repo", func(_ *session.ServerCall, _ map[string]any, r *fakeRepo) (any, error) {
			return f.status(t, r), nil
		}),
		"WorkingCopy.stage":   unable("Paths", "staging area"),
		"WorkingCopy.unstage": unable("Paths", "staging area"),
		"WorkingCopy.commit": h("Commit", func(call *session.ServerCall, in map[string]any, r *fakeRepo) (any, error) {
			msg := strings.TrimSpace(sval.String(in, "message"))
			if msg == "" {
				return nil, failf(status.InvalidArgument, "a commit says something")
			}
			who := principal(call, in)
			old := r.headFiles(r.current)
			paths := strings_(sval.List(in, "paths"))
			var picked []change
			for _, c := range changes(old, r.work) {
				if len(paths) == 0 || slices.ContainsFunc(paths, func(p string) bool { return under(c.path, p) }) {
					picked = append(picked, c)
				}
			}
			if len(picked) == 0 {
				return nil, failf(status.FailedPrecondition, "nothing to commit")
			}
			for _, c := range picked {
				if l, ok := r.locks[c.path]; ok && l.holder != who {
					return nil, failf(status.FailedPrecondition, "%s is locked by %s", c.path, l.holder)
				}
			}
			files := clone(old)
			for _, c := range picked {
				if c.kind == "deleted" {
					delete(files, c.path)
				} else {
					files[c.path] = bytes.Clone(r.work[c.path])
				}
			}
			rev := f.commit(r, r.current, who, msg, files, r.branches[r.current])
			return f.revision(t, r, rev, true), nil
		}),
		"WorkingCopy.push": unable("Push", "local commits: a commit goes straight to the server"),
		"WorkingCopy.switchBranch": h("BranchRef", func(_ *session.ServerCall, in map[string]any, r *fakeRepo) (any, error) {
			b := sval.String(in, "branch")
			if _, ok := r.branches[b]; !ok {
				return nil, t.NotFound("branch", b)
			}
			if len(changes(r.headFiles(r.current), r.work)) > 0 {
				return nil, failf(status.FailedPrecondition, "the workspace has changes")
			}
			r.current, r.work = b, clone(r.headFiles(b))
			return f.status(t, r), nil
		}),
		"WorkingCopy.createBranch": h("NewBranch", func(_ *session.ServerCall, in map[string]any, r *fakeRepo) (any, error) {
			b := strings.TrimSpace(sval.String(in, "name"))
			if b == "" || strings.ContainsAny(b, " \t\n") {
				return nil, failf(status.InvalidArgument, "a branch's name is one word")
			}
			if _, ok := r.branches[b]; ok {
				return nil, failf(status.AlreadyExists, "there is a branch %s", b)
			}
			from := sval.String(in, "from")
			if from == "" {
				from = r.current
			}
			head, err := r.resolve(t, from)
			if err != nil {
				return nil, err
			}
			r.branches[b] = head
			if sw, _ := in["switch"].(bool); sw {
				r.current = b
			}
			return t.MustStruct("Branch", map[string]any{"name": b, "label": b, "head": head, "current": r.current == b}), nil
		}),
		"WorkingCopy.deleteBranch": h("BranchRef", func(_ *session.ServerCall, in map[string]any, r *fakeRepo) (any, error) {
			b := sval.String(in, "branch")
			if b == r.current {
				return nil, failf(status.FailedPrecondition, "the workspace is on %s", b)
			}
			delete(r.branches, b)
			return nil, nil
		}),
		"WorkingCopy.merge": h("Merge", func(call *session.ServerCall, in map[string]any, r *fakeRepo) (any, error) {
			target := sval.String(in, "target")
			th, ok := r.branches[target]
			if !ok {
				return nil, t.NotFound("branch", target)
			}
			sh, err := r.resolve(t, sval.String(in, "source"))
			if err != nil {
				return nil, err
			}
			base := r.base(th, sh)
			files := clone(r.files(th))
			for _, c := range changes(r.files(base), r.files(sh)) {
				mine, theirs := r.files(th)[c.path], r.files(sh)[c.path]
				if !bytes.Equal(r.files(base)[c.path], mine) && !bytes.Equal(mine, theirs) {
					return nil, failf(status.Aborted, "%s changed on both sides", c.path)
				}
				if c.kind == "deleted" {
					delete(files, c.path)
				} else {
					files[c.path] = theirs
				}
			}
			msg := sval.String(in, "message")
			if msg == "" {
				msg = "Merge " + sval.String(in, "source") + " into " + target
			}
			rev := f.commit(r, target, principal(call, in), msg, files, th, sh)
			if target == r.current {
				r.work = clone(files)
			}
			return f.revision(t, r, rev, true), nil
		}),
		"WorkingCopy.amend": unable("Commit", "rewriting of history"),
		"WorkingCopy.stack": unable("Repo", "stacks"),
		"WorkingCopy.locks": h("Repo", func(_ *session.ServerCall, _ map[string]any, r *fakeRepo) (any, error) {
			return f.locks(t, r, nil), nil
		}),
		"WorkingCopy.lock": h("Paths", func(call *session.ServerCall, in map[string]any, r *fakeRepo) (any, error) {
			who := principal(call, in)
			paths := strings_(sval.List(in, "paths"))
			if len(paths) == 0 {
				return nil, failf(status.InvalidArgument, "lock names files")
			}
			for _, p := range paths {
				if l, ok := r.locks[p]; ok && l.holder != who {
					return nil, failf(status.Aborted, "%s is locked by %s", p, l.holder)
				}
			}
			for _, p := range paths {
				if _, ok := r.locks[p]; !ok {
					r.locks[p] = fakeLock{holder: who, since: f.now()}
				}
			}
			return f.locks(t, r, paths), nil
		}),
		"WorkingCopy.unlock": h("Paths", func(call *session.ServerCall, in map[string]any, r *fakeRepo) (any, error) {
			who := principal(call, in)
			for _, p := range strings_(sval.List(in, "paths")) {
				if l, ok := r.locks[p]; ok {
					if l.holder != who {
						return nil, failf(status.FailedPrecondition, "%s is locked by %s", p, l.holder)
					}
					delete(r.locks, p)
				}
			}
			return nil, nil
		}),
		"WorkingCopy.setSparse": h("Sparse", func(_ *session.ServerCall, in map[string]any, r *fakeRepo) (any, error) {
			r.sparse = strings_(sval.List(in, "paths"))
			return f.info(t, r), nil
		}),
		"WorkingCopy.worktrees":      unable("Repo", "worktrees"),
		"WorkingCopy.addWorktree":    unable("NewWorktree", "worktrees"),
		"WorkingCopy.removeWorktree": unable("RemoveWorktree", "worktrees"),
	})
}

type revOut struct {
	id  string
	rev *fakeRev
}

func principal(call *session.ServerCall, in map[string]any) string {
	if p := sval.String(in, "principal"); p != "" {
		return p
	}
	p, _ := call.Principal()
	if p == "" {
		return "someone"
	}
	return p
}

func (f *Fake) info(t *sval.Types, r *fakeRepo) any {
	ab := make([]any, len(fakeAbilities))
	for n, a := range fakeAbilities {
		ab[n] = t.Enum("Ability." + a)
	}
	return t.MustStruct("RepoInfo", map[string]any{"label": r.label, "defaultBranch": DefaultBranch, "current": r.current,
		"abilities": ab, "sparse": anys(r.sparse)})
}

func (f *Fake) commit(r *fakeRepo, branch, who, msg string, files map[string][]byte, parents ...string) *fakeRev {
	f.next++
	rev := &fakeRev{id: "cl-" + strconv.Itoa(f.next), author: who, at: f.now(), message: msg, files: files}
	for _, p := range parents {
		if p != "" {
			rev.parents = append(rev.parents, p)
		}
	}
	r.revs[rev.id] = rev
	r.branches[branch] = rev.id
	return rev
}

func (f *Fake) revision(t *sval.Types, r *fakeRepo, rev *fakeRev, withChanges bool) any {
	m := map[string]any{"id": rev.id, "label": "#" + strings.TrimPrefix(rev.id, "cl-"), "parents": anys(rev.parents),
		"author": t.MustStruct("Signature", map[string]any{"name": rev.author, "principal": rev.author}), "at": rev.at,
		"message": rev.message, "draft": false}
	if withChanges {
		old := map[string][]byte{}
		if len(rev.parents) > 0 {
			old = r.revs[rev.parents[0]].files
		}
		var list []any
		for _, c := range changes(old, rev.files) {
			list = append(list, t.MustStruct("PathChange", map[string]any{"path": c.path, "kind": t.Enum("ChangeKind." + c.kind), "binary": c.binary}))
		}
		m["changes"] = orEmpty(list)
	}
	return t.MustStruct("Revision", m)
}

func (f *Fake) status(t *sval.Types, r *fakeRepo) any {
	var list []any
	for _, c := range changes(r.headFiles(r.current), r.work) {
		list = append(list, t.MustStruct("PathChange", map[string]any{"path": c.path, "kind": t.Enum("ChangeKind." + c.kind), "binary": c.binary}))
	}
	m := map[string]any{"branch": r.current, "changes": orEmpty(list), "groups": []any{}}
	if h := r.branches[r.current]; h != "" {
		m["head"] = h
	}
	return t.MustStruct("WorkingState", m)
}

func (f *Fake) locks(t *sval.Types, r *fakeRepo, only []string) []any {
	out := []any{}
	for _, p := range slices.Sorted(func(yield func(string) bool) {
		for p := range r.locks {
			if !yield(p) {
				return
			}
		}
	}) {
		if only != nil && !slices.Contains(only, p) {
			continue
		}
		l := r.locks[p]
		out = append(out, t.MustStruct("Lock", map[string]any{"path": p, "holder": l.holder, "principal": l.holder, "since": l.since}))
	}
	return out
}

// resolve is a revision id or a branch's head.
func (r *fakeRepo) resolve(t *sval.Types, ref string) (string, error) {
	if head, ok := r.branches[ref]; ok {
		return head, nil
	}
	if _, ok := r.revs[ref]; ok {
		return ref, nil
	}
	return "", t.NotFound("revision", ref)
}

func (r *fakeRepo) files(id string) map[string][]byte {
	if id == "" {
		return map[string][]byte{}
	}
	return r.revs[id].files
}

func (r *fakeRepo) headFiles(branch string) map[string][]byte { return r.files(r.branches[branch]) }

// filesAt are the files at a revision or branch, or with "" the
// workspace's.
func (r *fakeRepo) filesAt(t *sval.Types, ref string) (map[string][]byte, error) {
	if ref == "" {
		return r.work, nil
	}
	id, err := r.resolve(t, ref)
	if err != nil {
		return nil, err
	}
	return r.files(id), nil
}

func (r *fakeRepo) touches(rev *fakeRev, path string) bool {
	old := map[string][]byte{}
	if len(rev.parents) > 0 {
		old = r.revs[rev.parents[0]].files
	}
	return slices.ContainsFunc(changes(old, rev.files), func(c change) bool { return under(c.path, path) })
}

// base is the nearest revision both a and b descend from.
func (r *fakeRepo) base(a, b string) string {
	seen := map[string]bool{}
	var walk func(id string)
	walk = func(id string) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		for _, p := range r.revs[id].parents {
			walk(p)
		}
	}
	walk(a)
	queue := []string{b}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if id == "" {
			continue
		}
		if seen[id] {
			return id
		}
		queue = append(queue, r.revs[id].parents...)
	}
	return ""
}

type change struct {
	path, kind string
	binary     bool
}

// changes are how cur differs from old, by path.
func changes(old, cur map[string][]byte) []change {
	var out []change
	for p, data := range cur {
		prev, ok := old[p]
		switch {
		case !ok:
			out = append(out, change{p, "added", isBinary(data)})
		case !bytes.Equal(prev, data):
			out = append(out, change{p, "modified", isBinary(data) || isBinary(prev)})
		}
	}
	for p, data := range old {
		if _, ok := cur[p]; !ok {
			out = append(out, change{p, "deleted", isBinary(data)})
		}
	}
	slices.SortFunc(out, func(a, b change) int { return strings.Compare(a.path, b.path) })
	return out
}

// patch is a unified diff of one file as a single hunk: every old line
// out, every new line in. It is a valid patch, if not a minimal one.
func patch(path string, old, cur []byte, kind string) string {
	split := func(b []byte) []string {
		if len(b) == 0 {
			return nil
		}
		return strings.SplitAfter(strings.TrimSuffix(string(b), "\n"), "\n")
	}
	ol, nl := split(old), split(cur)
	a, b := "a/"+path, "b/"+path
	if kind == "added" {
		a = "/dev/null"
	}
	if kind == "deleted" {
		b = "/dev/null"
	}
	var s strings.Builder
	fmt.Fprintf(&s, "--- %s\n+++ %s\n@@ -%d,%d +%d,%d @@\n", a, b, min(1, len(ol)), len(ol), min(1, len(nl)), len(nl))
	for _, l := range ol {
		s.WriteString("-" + strings.TrimSuffix(l, "\n") + "\n")
	}
	for _, l := range nl {
		s.WriteString("+" + strings.TrimSuffix(l, "\n") + "\n")
	}
	return s.String()
}

func isBinary(b []byte) bool { return bytes.IndexByte(b, 0) >= 0 }

func under(path, prefix string) bool {
	prefix = strings.Trim(prefix, "/")
	return prefix == "" || path == prefix || strings.HasPrefix(path, prefix+"/")
}

func clone(m map[string][]byte) map[string][]byte {
	out := make(map[string][]byte, len(m))
	for k, v := range m {
		out[k] = bytes.Clone(v)
	}
	return out
}

func anys(ss []string) []any {
	out := make([]any, len(ss))
	for n, s := range ss {
		out[n] = s
	}
	return out
}

func strings_(l []any) []string {
	out := make([]string, 0, len(l))
	for _, x := range l {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func orEmpty(l []any) []any {
	if l == nil {
		return []any{}
	}
	return l
}
