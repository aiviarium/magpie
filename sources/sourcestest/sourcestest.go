// Package sourcestest checks that an implementation of sources.Storage
// behaves as the sources expect. The Postgres storage and the SQLite one
// run the same checks (storage.conformance.one_suite).
package sourcestest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/sources"
)

// Backend is a fresh, migrated, empty backend for one check.
type Backend struct {
	Storage  sources.Storage
	Platform api.Facilities
	// NewSpace makes a space owned by owner, for repositories in spaces.
	NewSpace func(ctx context.Context, owner string) ([16]byte, error)
}

// Backing makes a Backend and returns a function that opens another
// handle on it (storage.conformance.fresh_backend,
// storage.conformance.restart_checks).
type Backing func(t *testing.T) (open func() Backend)

// Run runs every check of sources.Storage.
func Run(t *testing.T, backing Backing) {
	t.Run("node.sources.magpie_sources_repositories_methods", func(t *testing.T) { t.Parallel(); repositories(t, backing(t)()) })
	t.Run("node.sources.magpie_sources_spaces_methods", func(t *testing.T) { t.Parallel(); spaces(t, backing(t)()) })
	t.Run("node.sources.magpie_sources_statuses_methods", func(t *testing.T) { t.Parallel(); statuses(t, backing(t)()) })
	t.Run("node.sources.magpie_sources_actions_methods", func(t *testing.T) { t.Parallel(); actions(t, backing(t)()) })
	t.Run("node.sources.magpie_sources_timeline_methods", func(t *testing.T) { t.Parallel(); events(t, backing(t)()) })
	t.Run("node.sources.magpie_sources_changes_methods", func(t *testing.T) { t.Parallel(); changes(t, backing(t)()) })
	t.Run("storage.conformance.restart_checks", func(t *testing.T) { t.Parallel(); restart(t, backing(t)) })
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	return c
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func is(t *testing.T, err, want error, what string) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: got %v, want %v", what, err, want)
	}
}

func mustv[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func repo(t *testing.T, s sources.Storage, name, locator string) sources.Repository {
	t.Helper()
	return mustv[sources.Repository](t)(s.Register(ctx(t), sources.NewRepository{Name: name, Provider: "vcs", Locator: locator, By: "user:ada"}))
}

// repositories registers, updates and forgets repositories
// (storage.node.sources.magpie_sources_repositories_methods).
func repositories(t *testing.T, b Backend) {
	c := ctx(t)
	s := b.Storage
	empty := mustv[[]sources.Repository](t)(s.Repositories(c, nil))
	if len(empty) != 0 {
		t.Fatalf("a fresh backend: %+v", empty)
	}
	a := repo(t, s, "Alpha", "/srv/alpha")
	if a.Name != "Alpha" || a.Locator != "/srv/alpha" || a.Provider != "vcs" || a.CreatedBy != "user:ada" || a.CreatedAt.IsZero() || a.Space != nil {
		t.Fatalf("registered %+v", a)
	}
	// The provider holds the locator once.
	_, err := s.Register(c, sources.NewRepository{Name: "Again", Provider: "vcs", Locator: "/srv/alpha", By: "user:ada"})
	is(t, err, api.ErrExists, "the same locator")
	_, err = s.Register(c, sources.NewRepository{Provider: "vcs", Locator: "/srv/empty", By: "user:ada"})
	is(t, err, api.ErrInvalid, "no name")
	_, err = s.Register(c, sources.NewRepository{Name: "x", Provider: "Bad Provider", Locator: "/x", By: "user:ada"})
	is(t, err, api.ErrInvalid, "a bad provider")
	zeta := repo(t, s, "zeta", "/srv/zeta")
	all := mustv[[]sources.Repository](t)(s.Repositories(c, nil))
	if len(all) != 2 || all[0].ID != a.ID || all[1].ID != zeta.ID {
		t.Fatalf("repositories by name: %+v", all)
	}
	// Updated fields.
	name, locator, desc := "Alpha Two", "/srv/alpha2", "The alpha"
	up := mustv[sources.Repository](t)(s.UpdateRepository(c, a.ID, sources.RepoChange{Name: &name, Locator: &locator, Description: &desc}))
	if up.Name != "Alpha Two" || up.Locator != "/srv/alpha2" || up.Description != "The alpha" {
		t.Fatalf("updated %+v", up)
	}
	if _, err := s.UpdateRepository(c, a.ID, sources.RepoChange{Locator: &zeta.Locator}); !errors.Is(err, api.ErrExists) {
		t.Fatalf("a taken locator: %v", err)
	}
	if got := mustv[sources.Repository](t)(s.Repository(c, a.ID)); got.Name != "Alpha Two" {
		t.Fatalf("got %+v", got)
	}
	must(t, s.RemoveRepository(c, zeta.ID))
	if _, err := s.Repository(c, zeta.ID); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("after removing: %v", err)
	}
	if got := mustv[[]sources.Repository](t)(s.Repositories(c, nil)); len(got) != 1 {
		t.Fatalf("the repositories after removing: %+v", got)
	}
}

// spaces keeps a space's sources in order
// (storage.node.sources.magpie_sources_spaces_methods).
func spaces(t *testing.T, b Backend) {
	if b.NewSpace == nil {
		t.Skip("the backend gives no way to make a space")
	}
	c := ctx(t)
	s := b.Storage
	space := mustv[[16]byte](t)(b.NewSpace(c, "user:ada"))
	r := mustv[sources.Repository](t)(s.Register(c, sources.NewRepository{Name: "alpha", Provider: "vcs", Locator: "/srv/a", Space: &space, By: "user:ada"}))
	if r.Space == nil || *r.Space != space {
		t.Fatalf("a repository in a space: %+v", r)
	}
	// Registering in a space adds it as a source.
	list := mustv[[]sources.Source](t)(s.SpaceSources(c, space))
	if len(list) != 1 || list[0].Kind != sources.KindRepository || list[0].Repository == nil || *list[0].Repository != r.ID || list[0].Position != 0 {
		t.Fatalf("the space's sources: %+v", list)
	}
	// A folder and a document.
	folder := mustv[sources.Source](t)(s.AddSource(c, sources.NewSource{Space: space, Kind: sources.KindFolder, Facet: "files", Path: "/srv/assets", By: "user:ada"}))
	doc := mustv[sources.Source](t)(s.AddSource(c, sources.NewSource{Space: space, Kind: sources.KindDocument, URI: "note://one", By: "user:ada"}))
	if folder.Position != 1 || doc.Position != 2 {
		t.Fatalf("the new positions: %d %d", folder.Position, doc.Position)
	}
	// A space holds a source once.
	_, err := s.AddSource(c, sources.NewSource{Space: space, Kind: sources.KindFolder, Facet: "files", Path: "/srv/assets", By: "user:ada"})
	is(t, err, api.ErrExists, "the same source again")
	// Invalid sources.
	_, err = s.AddSource(c, sources.NewSource{Space: space, Kind: sources.KindFolder, Facet: "files", Path: "relative", By: "user:ada"})
	is(t, err, api.ErrInvalid, "a relative folder path")
	_, err = s.AddSource(c, sources.NewSource{Space: [16]byte{99}, Kind: sources.KindDocument, URI: "note://one", By: "user:ada"})
	is(t, err, api.ErrNotFound, "an unknown space")
	// Relabel and move.
	label, at := "Assets", 0
	up := mustv[sources.Source](t)(s.UpdateSource(c, doc.ID, &label, &at))
	if up.Label != "Assets" || up.Position != 0 {
		t.Fatalf("updated %+v", up)
	}
	list = mustv[[]sources.Source](t)(s.SpaceSources(c, space))
	if len(list) != 3 || list[0].ID != doc.ID || list[1].ID == doc.ID || list[2].ID == doc.ID {
		t.Fatalf("the order after moving: %+v", list)
	}
	must(t, s.RemoveSource(c, folder.ID))
	if list = mustv[[]sources.Source](t)(s.SpaceSources(c, space)); len(list) != 2 {
		t.Fatalf("after removing: %+v", list)
	}
	must(t, s.RemoveSource(c, folder.ID))
}

// statuses sets a namespace's status on a target and replaces it
// (storage.node.sources.magpie_sources_statuses_methods).
func statuses(t *testing.T, b Backend) {
	c := ctx(t)
	s := b.Storage
	r := repo(t, s, "alpha", "/srv/a")
	target := sources.Target{Repository: r.ID, Kind: sources.TargetRepository}
	st := mustv[sources.Status](t)(s.PostStatus(c, sources.Status{Target: target, Namespace: "ci", Name: "build", State: "running", Summary: "starting", By: "user:ci"}))
	if st.State != "running" || st.At.IsZero() {
		t.Fatalf("the status: %+v", st)
	}
	st = mustv[sources.Status](t)(s.PostStatus(c, sources.Status{Target: target, Namespace: "ci", Name: "build", State: "success", Summary: "done", Data: api.Values{"n": int64(1)}, By: "user:ci"}))
	if st.State != "success" || st.Data.(map[string]any)["n"] != int64(1) {
		t.Fatalf("the replaced status: %+v", st)
	}
	// Each namespace and name is a status.
	mustv[sources.Status](t)(s.PostStatus(c, sources.Status{Target: target, Namespace: "review", Name: "approve", State: "pending", Summary: "waiting", By: "user:cd"}))
	list := mustv[[]sources.Status](t)(s.Statuses(c, target))
	if len(list) != 2 || list[0].Namespace != "ci" || list[1].Namespace != "review" {
		t.Fatalf("the statuses: %+v", list)
	}
	// A branch's status is its own.
	branch := mustv[sources.Status](t)(s.PostStatus(c, sources.Status{Target: sources.Target{Repository: r.ID, Kind: sources.TargetBranch, Ref: "main"}, Namespace: "ci", Name: "build", State: "success", Summary: "done", By: "user:ci"}))
	if branch.Target.Ref != "main" {
		t.Fatalf("the branch status: %+v", branch)
	}
	if list := mustv[[]sources.Status](t)(s.Statuses(c, target)); len(list) != 2 {
		t.Fatalf("the branch status joined the repository's: %+v", list)
	}
	// What does not check.
	_, err := s.PostStatus(c, sources.Status{Target: target, Namespace: "ci", Name: "Bad Name", State: "success", By: "user:ci"})
	is(t, err, api.ErrInvalid, "a bad name")
	_, err = s.PostStatus(c, sources.Status{Target: target, Namespace: "ci", Name: "build", State: "nosuch", By: "user:ci"})
	is(t, err, api.ErrInvalid, "a bad state")
	_, err = s.PostStatus(c, sources.Status{Target: sources.Target{Repository: r.ID, Kind: "nosuch"}, Namespace: "ci", Name: "build", State: "success"})
	is(t, err, api.ErrInvalid, "a bad target")
	// The timeline keeps a status that moved, once.
	evs := mustv[[]sources.Event](t)(func() ([]sources.Event, error) {
		e, _, err := s.Events(c, sources.EventQuery{Repository: r.ID})
		return e, err
	}())
	if len(evs) < 2 {
		t.Fatalf("the status events: %+v", evs)
	}
}

// actions declares actions, invokes them and resolves their runs
// (storage.node.sources.magpie_sources_actions_methods).
func actions(t *testing.T, b Backend) {
	c := ctx(t)
	s := b.Storage
	r := repo(t, s, "alpha", "/srv/a")
	target := sources.Target{Repository: r.ID, Kind: sources.TargetRepository}
	a, err := s.DeclareAction(c, sources.Action{Namespace: "ci", ID: "retry", Label: "Retry", AppliesTo: []string{sources.TargetRepository},
		Form: []sources.Field{{Name: "reason", Label: "Reason", Kind: "choice", Choices: []string{"flaky", "broken"}, Required: true}}})
	must(t, err)
	if a.ID != "retry" || len(a.Form) != 1 {
		t.Fatalf("declared %+v", a)
	}
	// Declaring again replaces it.
	if _, err := s.DeclareAction(c, sources.Action{Namespace: "ci", ID: "retry", Label: "Retry again", AppliesTo: []string{sources.TargetRepository},
		Form: []sources.Field{{Name: "reason", Label: "Reason", Kind: "choice", Choices: []string{"flaky", "broken"}, Required: true}}}); err != nil {
		t.Fatal(err)
	}
	if list := mustv[[]sources.Action](t)(s.Actions(c, target)); len(list) != 1 || list[0].Label != "Retry again" {
		t.Fatalf("the actions: %+v", list)
	}
	_, err = s.DeclareAction(c, sources.Action{Namespace: "ci", ID: "nosuch", Label: "x", AppliesTo: []string{"nosuch"}})
	is(t, err, api.ErrInvalid, "a bad kind of target")
	_, err = s.DeclareAction(c, sources.Action{Namespace: "ci", ID: "nosuch", Label: "x"})
	is(t, err, api.ErrInvalid, "an action that applies to nothing")
	// An invocation checks the form.
	_, err = s.Invoke(c, "ci", "retry", target, api.Values{"reason": "other"}, "user:ada")
	is(t, err, api.ErrInvalid, "a choice outside its values")
	_, err = s.Invoke(c, "ci", "retry", target, api.Values{}, "user:ada")
	is(t, err, api.ErrInvalid, "a missing required field")
	_, err = s.Invoke(c, "ci", "nosuch", target, nil, "user:ada")
	is(t, err, api.ErrNotFound, "an action there is none of")
	inv := mustv[sources.Invocation](t)(s.Invoke(c, "ci", "retry", target, api.Values{"reason": "flaky"}, "user:ada"))
	if inv.State != sources.RunPending || inv.By != "user:ada" || inv.Action != "retry" || inv.Input["reason"] != "flaky" {
		t.Fatalf("the invocation: %+v", inv)
	}
	if got := mustv[sources.Invocation](t)(s.Invocation(c, inv.ID)); got.ID != inv.ID || got.State != sources.RunPending {
		t.Fatalf("got %+v", got)
	}
	// A namespace hears its pending runs.
	ctx, cancel := context.WithCancel(c)
	defer cancel()
	got := make(chan sources.Invocation, 1)
	go func() {
		_ = s.Invocations(ctx, "ci", func(v sources.Invocation) error { got <- v; cancel(); return nil })
	}()
	select {
	case v := <-got:
		if v.ID != inv.ID {
			t.Fatalf("the run sent: %+v", v)
		}
	case <-ctx.Done():
		t.Fatal("no run sent")
	}
	// Answers, once.
	done := mustv[sources.Invocation](t)(s.Resolve(c, "ci", inv.ID, true, "retried", "user:ci"))
	if done.State != sources.RunSucceeded || done.Message != "retried" || done.ResolvedAt == nil {
		t.Fatalf("resolved %+v", done)
	}
	if again := mustv[sources.Invocation](t)(s.Resolve(c, "ci", inv.ID, true, "retried", "user:ci")); again.State != sources.RunSucceeded {
		t.Fatalf("answered again: %+v", again)
	}
	_, err = s.Resolve(c, "ci", inv.ID, false, "no", "user:ci")
	is(t, err, api.ErrPrecondition, "a second answer")
	_, err = s.Resolve(c, "other", inv.ID, true, "", "user:ci")
	is(t, err, api.ErrNotFound, "another namespace's run")
	must(t, s.RemoveAction(c, "ci", "retry"))
	if list := mustv[[]sources.Action](t)(s.Actions(c, target)); len(list) != 0 {
		t.Fatalf("after removing: %+v", list)
	}
}

// events appends to and reads a timeline
// (storage.node.sources.magpie_sources_timeline_methods).
func events(t *testing.T, b Backend) {
	c := ctx(t)
	s := b.Storage
	r := repo(t, s, "alpha", "/srv/a")
	target := sources.Target{Repository: r.ID, Kind: sources.TargetRepository}
	_, err := s.AppendEvent(c, sources.Event{Target: target, Kind: "magpie.hidden", Namespace: "ci", Summary: "x"})
	is(t, err, api.ErrInvalid, "an event of Magpie's own kinds")
	_, err = s.AppendEvent(c, sources.Event{Target: target, Kind: "Bad Kind", Namespace: "ci", Summary: "x"})
	is(t, err, api.ErrInvalid, "a bad kind")
	var first sources.Event
	for i, kind := range []string{"ci.one", "ci.two", "ci.three"} {
		e := mustv[sources.Event](t)(s.AppendEvent(c, sources.Event{Target: target, Kind: kind, Namespace: "ci", Actor: "user:ci",
			Summary: "event", Link: "https://example.test/run", Data: api.Values{"n": int64(i)}}))
		if e.Seq == 0 || e.At.IsZero() {
			t.Fatalf("appended %+v", e)
		}
		if i == 0 {
			first = e
		}
	}
	list, more := events2(t, s, sources.EventQuery{Repository: r.ID})
	if len(list) != 3 || more || list[0].Kind != "ci.one" || list[2].Kind != "ci.three" {
		t.Fatalf("the timeline: %+v %v", list, more)
	}
	page, more := events2(t, s, sources.EventQuery{Repository: r.ID, Limit: 2})
	if len(page) != 2 || !more {
		t.Fatalf("a page: %+v %v", page, more)
	}
	after, more := events2(t, s, sources.EventQuery{Repository: r.ID, After: page[1].Seq})
	if len(after) != 1 || more || after[0].Seq <= page[1].Seq {
		t.Fatalf("after a position: %+v %v", after, more)
	}
	// A watch sends what comes after.
	ctx, cancel := context.WithCancel(c)
	defer cancel()
	ch := make(chan sources.Event, 1)
	go func() {
		_ = s.WatchEvents(ctx, sources.EventQuery{Repository: r.ID, After: after[0].Seq}, func(context.Context) error { return nil },
			func(e sources.Event) error { ch <- e; cancel(); return nil })
	}()
	mustv[sources.Event](t)(s.AppendEvent(c, sources.Event{Target: target, Kind: "ci.watched", Namespace: "ci", Summary: "now"}))
	select {
	case e := <-ch:
		if e.Kind != "ci.watched" {
			t.Fatalf("watched %+v", e)
		}
	case <-ctx.Done():
		t.Fatal("no event watched")
	}
	_ = first
}

func events2(t *testing.T, s sources.Storage, q sources.EventQuery) ([]sources.Event, bool) {
	t.Helper()
	list, more, err := s.Events(ctx(t), q)
	if err != nil {
		t.Fatal(err)
	}
	return list, more
}

func changes2(t *testing.T, s sources.Storage, q sources.ChangeQuery) ([]sources.Change, string) {
	t.Helper()
	list, next, err := s.Changes(ctx(t), q)
	if err != nil {
		t.Fatal(err)
	}
	return list, next
}

// changes proposes change requests, updates them, comments on and
// reviews them (storage.node.sources.magpie_sources_changes_methods).
func changes(t *testing.T, b Backend) {
	c := ctx(t)
	s := b.Storage
	r := repo(t, s, "alpha", "/srv/a")
	first, created, err := s.CreateChange(c, sources.NewChange{Repository: r.ID, Title: "First", Description: "d", Source: "topic", Target: "main",
		Reviewers: []string{"user:bob"}, By: "user:ada"})
	must(t, err)
	if !created || first.Number != 1 || first.Category != sources.CategoryOpen || first.State != "open" || len(first.Reviewers) != 1 {
		t.Fatalf("the first change: %+v %v", first, created)
	}
	second, created, err := s.CreateChange(c, sources.NewChange{Repository: r.ID, Title: "Second", Source: "topic", Target: "main", By: "user:ada"})
	must(t, err)
	if !created || second.Number != 2 {
		t.Fatalf("the second change: %+v %v", second, created)
	}
	// A mirror is updated, not made again.
	ext := &sources.External{System: "vcs", ID: "42", URL: "https://example.test/42"}
	mirror, created, err := s.CreateChange(c, sources.NewChange{Repository: r.ID, Title: "Mirrored", Source: "topic", Target: "main", External: ext, By: "user:ada"})
	must(t, err)
	if !created {
		t.Fatal("the mirror is not new")
	}
	mirror, created, err = s.CreateChange(c, sources.NewChange{Repository: r.ID, Title: "Mirrored again", Source: "topic", Target: "main", External: ext, By: "user:ada"})
	must(t, err)
	if created || mirror.Title != "Mirrored again" {
		t.Fatalf("the mirror updated: %+v %v", mirror, created)
	}
	// Updated fields and category.
	title, category := "First again", sources.CategoryMerged
	merged, state := "abc123", "merged"
	up := mustv[sources.Change](t)(s.UpdateChange(c, first.ID, sources.Update{Title: &title, Category: &category, MergedRevision: &merged, State: &state}, "user:ada", ""))
	if up.Title != "First again" || up.Category != sources.CategoryMerged || up.MergedRevision != "abc123" || up.ClosedAt == nil {
		t.Fatalf("updated %+v", up)
	}
	// The list, filtered and paged.
	all, cursor := changes2(t, s, sources.ChangeQuery{Repository: r.ID})
	if len(all) != 3 || cursor != "" {
		t.Fatalf("the changes: %+v %q", all, cursor)
	}
	openOnly, _ := changes2(t, s, sources.ChangeQuery{Repository: r.ID, Categories: []string{sources.CategoryOpen}})
	if len(openOnly) != 2 {
		t.Fatalf("the open changes: %+v", openOnly)
	}
	page, cursor := changes2(t, s, sources.ChangeQuery{Repository: r.ID, Limit: 1})
	if len(page) != 1 || cursor == "" {
		t.Fatalf("a page: %+v %q", page, cursor)
	}
	next, _ := changes2(t, s, sources.ChangeQuery{Repository: r.ID, Limit: 1, After: cursor})
	if len(next) != 1 || next[0].ID == page[0].ID {
		t.Fatalf("the next page: %+v", next)
	}
	byAuthor, _ := changes2(t, s, sources.ChangeQuery{Repository: r.ID, Author: "user:ada"})
	if len(byAuthor) != 3 {
		t.Fatalf("by author: %+v", byAuthor)
	}
	byReviewer, _ := changes2(t, s, sources.ChangeQuery{Repository: r.ID, Reviewer: "user:bob"})
	if len(byReviewer) != 1 || byReviewer[0].ID != first.ID {
		t.Fatalf("by reviewer: %+v", byReviewer)
	}
	// Comments and a review.
	comment := mustv[sources.Comment](t)(s.PostComment(c, sources.NewComment{Change: second.ID, Body: "Looks good", By: "user:bob"}))
	if comment.Body != "Looks good" || comment.Author != "user:bob" || comment.CreatedAt.IsZero() {
		t.Fatalf("the comment: %+v", comment)
	}
	mustv[sources.Change](t)(s.Review(c, second.ID, sources.VerdictApproved, "fine", "user:bob"))
	comments := mustv[[]sources.Comment](t)(s.Comments(c, second.ID))
	if len(comments) != 2 || comments[1].Verdict != sources.VerdictApproved {
		t.Fatalf("the comments: %+v", comments)
	}
	got := mustv[sources.Change](t)(s.Change(c, second.ID))
	if len(got.Reviewers) != 1 || got.Reviewers[0].Verdict != sources.VerdictApproved || got.Reviewers[0].At == nil {
		t.Fatalf("the reviewed change: %+v", got.Reviewers)
	}
	if _, err := s.Review(c, second.ID, "nosuch", "", "user:bob"); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("a bad verdict: %v", err)
	}
	if _, err := s.Change(c, [16]byte{1}); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("a missing change: %v", err)
	}
	// A target names its change.
	if _, err := s.CheckTarget(c, sources.Target{Repository: r.ID, Kind: sources.TargetChange, Change: &first.ID}); err != nil {
		t.Fatalf("a change's target: %v", err)
	}
	if _, err := s.CheckTarget(c, sources.Target{Repository: r.ID, Kind: sources.TargetChange}); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("a change's target with no change: %v", err)
	}
}

// restart keeps the records when the backend opens again
// (storage.conformance.restart_checks).
func restart(t *testing.T, open func() Backend) {
	c := ctx(t)
	r := mustv[sources.Repository](t)(open().Storage.Register(c, sources.NewRepository{Name: "alpha", Provider: "vcs", Locator: "/srv/a", By: "user:ada"}))
	got := mustv[sources.Repository](t)(open().Storage.Repository(c, r.ID))
	if got.Name != "alpha" {
		t.Fatalf("after opening again: %+v", got)
	}
}
