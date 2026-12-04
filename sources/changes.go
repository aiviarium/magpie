package sources

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/entities"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/ids"
)

// The categories of change request.
const (
	CategoryOpen   = "open"
	CategoryMerged = "merged"
	CategoryClosed = "closed"
)

// Categories are the categories, in order.
var Categories = []string{CategoryOpen, CategoryMerged, CategoryClosed}

// The verdicts of a review.
const (
	VerdictApproved         = "approved"
	VerdictChangesRequested = "changesRequested"
	VerdictCommented        = "commented"
)

// TellReview is the kind of notification someone asked to review gets.
const TellReview = "rookery.sources.review"

// Reviewer is someone asked to review a change request, or who did.
type Reviewer struct {
	Principal string
	Requested bool
	Verdict   string // "" for none yet
	At        *time.Time
}

// External is where a change request lives outside Rookery.
type External struct {
	System, ID, URL string
}

// Change is a change request.
type Change struct {
	ID             [16]byte
	Repository     [16]byte
	Number         int64
	Title          string
	Description    string
	Author         string
	Source, Target string
	SourceRevision string
	State          string
	Category       string
	Draft          bool
	Reviewers      []Reviewer
	External       *External
	MergedRevision string
	CreatedAt      time.Time
	UpdatedAt      time.Time
	ClosedAt       *time.Time
}

// URI is the change request's URI.
func (c Change) URI() string { return ChangeURI(c.ID) }

// Approvals is how many reviewers' latest verdict is approved.
func (c Change) Approvals() int {
	n := 0
	for _, r := range c.Reviewers {
		if r.Verdict == VerdictApproved {
			n++
		}
	}
	return n
}

const changeColumns = `c.id, c.repository, c.number, c.title, c.description, c.author, c.source, c.target, c.source_revision, c.state,
	c.category, c.draft, c.external_system, c.external_id, c.external_url, c.merged_revision, c.created_at, c.updated_at, c.closed_at`

func scanChange(row pgx.Row) (Change, error) {
	var c Change
	var srcRev, sys, ext, url, merged *string
	err := row.Scan(&c.ID, &c.Repository, &c.Number, &c.Title, &c.Description, &c.Author, &c.Source, &c.Target, &srcRev, &c.State,
		&c.Category, &c.Draft, &sys, &ext, &url, &merged, &c.CreatedAt, &c.UpdatedAt, &c.ClosedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, fmt.Errorf("no such change request: %w", api.ErrNotFound)
	}
	if err != nil {
		return c, err
	}
	c.SourceRevision, c.MergedRevision = deref(srcRev), deref(merged)
	if sys != nil && ext != nil {
		c.External = &External{System: *sys, ID: *ext, URL: deref(url)}
	}
	return c, nil
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// loadReviewers fills the reviewers of changes.
func (s *Sources) loadReviewers(ctx context.Context, list []Change) error {
	if len(list) == 0 {
		return nil
	}
	at := map[[16]byte]int{}
	idl := make([][16]byte, len(list))
	for n, c := range list {
		at[c.ID], idl[n] = n, c.ID
		list[n].Reviewers = []Reviewer{}
	}
	rows, err := s.q(ctx).Query(ctx, `SELECT change, principal, requested, verdict, at FROM rookery.change_reviewers
		WHERE change = ANY ($1) ORDER BY change, coalesce(at, 'infinity'), principal`, idl)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id [16]byte
		var r Reviewer
		var verdict *string
		if err := rows.Scan(&id, &r.Principal, &r.Requested, &verdict, &r.At); err != nil {
			return err
		}
		r.Verdict = deref(verdict)
		n := at[id]
		list[n].Reviewers = append(list[n].Reviewers, r)
	}
	return rows.Err()
}

// Change is a change request.
func (s *Sources) Change(ctx context.Context, id [16]byte) (Change, error) {
	c, err := scanChange(s.q(ctx).QueryRow(ctx, "SELECT "+changeColumns+" FROM rookery.change_requests c WHERE c.id = $1", id))
	if err != nil {
		return c, err
	}
	list := []Change{c}
	err = s.loadReviewers(ctx, list)
	return list[0], err
}

func checkCategory(c string) error {
	if !slices.Contains(Categories, c) {
		return fmt.Errorf("no such category as %q: %w", c, api.ErrInvalid)
	}
	return nil
}

func checkPeople(people []string) ([]string, error) {
	out := []string{}
	for _, p := range people {
		p = strings.TrimSpace(p)
		if p == "" || slices.Contains(out, p) {
			continue
		}
		if !strings.Contains(p, ":") {
			return nil, fmt.Errorf("%q is not a principal: %w", p, api.ErrInvalid)
		}
		out = append(out, p)
	}
	if len(out) > MaxReviewers {
		return nil, fmt.Errorf("a change request has at most %d reviewers: %w", MaxReviewers, api.ErrInvalid)
	}
	return out, nil
}

// NewChange is a change request to propose, or to mirror.
type NewChange struct {
	Repository     [16]byte
	Title          string
	Description    string
	Source, Target string
	SourceRevision string
	Reviewers      []string
	Draft          bool
	// State and Category default to open, or draft for a draft.
	State, Category string
	// External, when set, mirrors a change request: the one mirrored from
	// the same place is updated instead of a new one made.
	External *External
	By       string
	// Namespace is whose events these are: "" for Rookery's own.
	Namespace string
}

func (n *NewChange) check() error {
	var err error
	if n.Title, err = line("title", n.Title, MaxTitle, true); err != nil {
		return err
	}
	if n.Description, err = text("description", n.Description); err != nil {
		return err
	}
	if n.Source, err = line("source", n.Source, MaxRef, true); err != nil {
		return err
	}
	if n.Target, err = line("target", n.Target, MaxRef, true); err != nil {
		return err
	}
	if n.SourceRevision, err = line("source revision", n.SourceRevision, MaxRef, false); err != nil {
		return err
	}
	if n.Reviewers, err = checkPeople(n.Reviewers); err != nil {
		return err
	}
	if n.Category == "" {
		n.Category = CategoryOpen
	}
	if err := checkCategory(n.Category); err != nil {
		return err
	}
	if n.State == "" {
		n.State = n.Category
		if n.Draft && n.Category == CategoryOpen {
			n.State = "draft"
		}
	}
	if n.State, err = line("state", n.State, 100, true); err != nil {
		return err
	}
	if n.External != nil {
		if n.External.System, err = line("external system", n.External.System, 100, true); err != nil {
			return err
		}
		if n.External.ID, err = line("external id", n.External.ID, MaxRef, true); err != nil {
			return err
		}
		if n.External.URL, err = line("external url", n.External.URL, MaxLocator, false); err != nil {
			return err
		}
	}
	return nil
}

func ns(namespace string) string {
	if namespace == "" {
		return "rookery"
	}
	return namespace
}

// CreateChange proposes a change, or updates the mirrored one with the
// same external place. It answers whether it made a new one.
func (s *Sources) CreateChange(ctx context.Context, n NewChange) (Change, bool, error) {
	if err := n.check(); err != nil {
		return Change{}, false, err
	}
	repo, err := s.Repository(ctx, n.Repository)
	if err != nil {
		return Change{}, false, err
	}
	var id [16]byte
	created := false
	var asked []string
	err = dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		// The repository's row serializes the numbers and the mirrors.
		var last int64
		if err := tx.QueryRow(ctx, "SELECT last_change FROM rookery.repositories WHERE id = $1 FOR UPDATE", n.Repository).Scan(&last); err != nil {
			return err
		}
		if n.External != nil {
			err := tx.QueryRow(ctx, "SELECT id FROM rookery.change_requests WHERE repository = $1 AND external_system = $2 AND external_id = $3",
				n.Repository, n.External.System, n.External.ID).Scan(&id)
			if err == nil {
				up := Update{Title: &n.Title, Description: &n.Description, Source: &n.Source, Target: &n.Target, State: &n.State,
					Category: &n.Category, Draft: &n.Draft, Reviewers: &n.Reviewers}
				if n.SourceRevision != "" {
					up.SourceRevision = &n.SourceRevision
				}
				asked, err = s.update(ctx, tx, id, up, n.By, n.Namespace)
				return err
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		id, created = ids.New(), true
		var sys, ext, url any
		if n.External != nil {
			sys, ext, url = n.External.System, n.External.ID, nullable(n.External.URL)
		}
		var closed any
		if n.Category != CategoryOpen {
			closed = time.Now()
		}
		if _, err := tx.Exec(ctx, `INSERT INTO rookery.change_requests (id, repository, number, title, description, author, source, target,
			source_revision, state, category, draft, external_system, external_id, external_url, closed_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)`,
			id, n.Repository, last+1, n.Title, n.Description, n.By, n.Source, n.Target, nullable(n.SourceRevision), n.State,
			n.Category, n.Draft, sys, ext, url, closed); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE rookery.repositories SET last_change = $2 WHERE id = $1", n.Repository, last+1); err != nil {
			return err
		}
		if err := setReviewers(ctx, tx, id, n.Reviewers); err != nil {
			return err
		}
		asked = n.Reviewers
		cid := id
		_, err := s.record(ctx, tx, Event{Target: Target{Repository: n.Repository, Kind: TargetChange, Change: &cid},
			Kind: "rookery.change.opened", Namespace: ns(n.Namespace), Actor: n.By,
			Summary: fmt.Sprintf("#%d %s", last+1, n.Title)})
		return err
	})
	if err != nil {
		return Change{}, false, err
	}
	c, err := s.Change(ctx, id)
	if err != nil {
		return c, created, err
	}
	s.indexChange(ctx, repo, c)
	s.tellReviewers(ctx, repo, c, n.By, asked)
	return c, created, nil
}

// setReviewers makes people the asked reviewers. Anyone who gave a verdict
// stays, asked or not, so a review isn't lost when the list changes.
func setReviewers(ctx context.Context, tx pgx.Tx, id [16]byte, people []string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM rookery.change_reviewers WHERE change = $1 AND NOT (principal = ANY ($2)) AND verdict IS NULL`,
		id, people); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE rookery.change_reviewers SET requested = (principal = ANY ($2)) WHERE change = $1", id, people); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO rookery.change_reviewers (change, principal, requested) SELECT $1, unnest($2::text[]), true
		ON CONFLICT (change, principal) DO UPDATE SET requested = true`, id, people)
	return err
}

// Update is what UpdateChange changes; nil leaves a field.
type Update struct {
	Title, Description, Source, Target, SourceRevision, State, Category, MergedRevision *string
	Draft                                                                               *bool
	Reviewers                                                                           *[]string
}

// UpdateChange changes a change request; namespace is whose event it is.
func (s *Sources) UpdateChange(ctx context.Context, id [16]byte, u Update, by, namespace string) (Change, error) {
	var asked []string
	err := dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		asked, err = s.update(ctx, tx, id, u, by, namespace)
		return err
	})
	if err != nil {
		return Change{}, err
	}
	c, err := s.Change(ctx, id)
	if err != nil {
		return c, err
	}
	if repo, err := s.Repository(ctx, c.Repository); err == nil {
		s.indexChange(ctx, repo, c)
		s.tellReviewers(ctx, repo, c, by, asked)
	}
	return c, nil
}

// update changes a change request in tx and records what changed. It
// answers who was newly asked to review.
func (s *Sources) update(ctx context.Context, tx pgx.Tx, id [16]byte, u Update, by, namespace string) ([]string, error) {
	c, err := scanChange(tx.QueryRow(ctx, "SELECT "+changeColumns+" FROM rookery.change_requests c WHERE c.id = $1 FOR UPDATE", id))
	if err != nil {
		return nil, err
	}
	changed := api.Values{}
	set := func(field string, p *string, have *string, check func(string) (string, error)) error {
		if p == nil {
			return nil
		}
		v, err := check(*p)
		if err != nil {
			return err
		}
		if v != *have {
			changed[field] = v
			*have = v
		}
		return nil
	}
	oneLine := func(what string, limit int, required bool) func(string) (string, error) {
		return func(v string) (string, error) { return line(what, v, limit, required) }
	}
	steps := []error{
		set("title", u.Title, &c.Title, oneLine("title", MaxTitle, true)),
		set("description", u.Description, &c.Description, func(v string) (string, error) { return text("description", v) }),
		set("source", u.Source, &c.Source, oneLine("source", MaxRef, true)),
		set("target", u.Target, &c.Target, oneLine("target", MaxRef, true)),
		set("sourceRevision", u.SourceRevision, &c.SourceRevision, oneLine("source revision", MaxRef, false)),
		set("state", u.State, &c.State, oneLine("state", 100, true)),
		set("category", u.Category, &c.Category, func(v string) (string, error) { return v, checkCategory(v) }),
		set("mergedRevision", u.MergedRevision, &c.MergedRevision, oneLine("merged revision", MaxRef, false)),
	}
	if err := errors.Join(steps...); err != nil {
		return nil, err
	}
	if u.Draft != nil && *u.Draft != c.Draft {
		c.Draft = *u.Draft
		changed["draft"] = c.Draft
	}
	var asked []string
	if u.Reviewers != nil {
		people, err := checkPeople(*u.Reviewers)
		if err != nil {
			return nil, err
		}
		rows, err := tx.Query(ctx, "SELECT principal FROM rookery.change_reviewers WHERE change = $1 AND requested", id)
		if err != nil {
			return nil, err
		}
		before, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, err
		}
		for _, p := range people {
			if !slices.Contains(before, p) {
				asked = append(asked, p)
			}
		}
		if len(asked) > 0 || len(people) != len(before) {
			changed["reviewers"] = anys(people)
		}
		if err := setReviewers(ctx, tx, id, people); err != nil {
			return nil, err
		}
	}
	if len(changed) == 0 {
		return nil, nil
	}
	var closed any = c.ClosedAt
	if _, ok := changed["category"]; ok {
		closed = nil
		if c.Category != CategoryOpen {
			closed = time.Now()
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE rookery.change_requests SET title = $2, description = $3, source = $4, target = $5, source_revision = $6,
		state = $7, category = $8, draft = $9, merged_revision = $10, closed_at = $11, updated_at = now() WHERE id = $1`,
		id, c.Title, c.Description, c.Source, c.Target, nullable(c.SourceRevision), c.State, c.Category, c.Draft,
		nullable(c.MergedRevision), closed); err != nil {
		return nil, err
	}
	summary := fmt.Sprintf("#%d changed", c.Number)
	if _, ok := changed["state"]; ok {
		summary = fmt.Sprintf("#%d is %s", c.Number, c.State)
	}
	cid := id
	_, err = s.record(ctx, tx, Event{Target: Target{Repository: c.Repository, Kind: TargetChange, Change: &cid},
		Kind: "rookery.change.updated", Namespace: ns(namespace), Actor: by, Summary: summary, Data: changed})
	return asked, err
}

func anys(ss []string) []any {
	out := make([]any, len(ss))
	for n, s := range ss {
		out[n] = s
	}
	return out
}

// ChangeQuery selects a repository's change requests, the most recently
// changed first.
type ChangeQuery struct {
	Repository [16]byte
	Categories []string
	Author     string
	Reviewer   string
	Limit      int
	After      string
}

func cursorOf(c Change) string {
	return base64.RawURLEncoding.EncodeToString([]byte(c.UpdatedAt.UTC().Format(time.RFC3339Nano) + " " + ids.Hex(c.ID)))
}

func parseCursor(s string) (*time.Time, *[16]byte, error) {
	if s == "" {
		return nil, nil, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err == nil {
		at, hex, ok := strings.Cut(string(b), " ")
		t, terr := time.Parse(time.RFC3339Nano, at)
		id, iok := ids.Parse(hex)
		if ok && terr == nil && iok {
			return &t, &id, nil
		}
	}
	return nil, nil, fmt.Errorf("the cursor is not one a page answered: %w", api.ErrInvalid)
}

// Changes are a page of change requests, and where the next starts.
func (s *Sources) Changes(ctx context.Context, q ChangeQuery) ([]Change, string, error) {
	for _, c := range q.Categories {
		if err := checkCategory(c); err != nil {
			return nil, "", err
		}
	}
	at, after, err := parseCursor(q.After)
	if err != nil {
		return nil, "", err
	}
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultPage
	}
	limit = min(limit, MaxPage)
	cats := q.Categories
	if cats == nil {
		cats = []string{}
	}
	rows, err := s.q(ctx).Query(ctx, "SELECT "+changeColumns+` FROM rookery.change_requests c
		WHERE c.repository = $1 AND (cardinality($2::text[]) = 0 OR c.category = ANY ($2))
		  AND ($3 = '' OR c.author = $3)
		  AND ($4 = '' OR EXISTS (SELECT 1 FROM rookery.change_reviewers r WHERE r.change = c.id AND r.principal = $4 AND r.requested))
		  AND ($5::timestamptz IS NULL OR (c.updated_at, c.id) < ($5, $6))
		ORDER BY c.updated_at DESC, c.id DESC LIMIT $7`, q.Repository, cats, q.Author, q.Reviewer, at, after, limit+1)
	if err != nil {
		return nil, "", err
	}
	out := []Change{}
	for rows.Next() {
		c, err := scanChange(rows)
		if err != nil {
			rows.Close()
			return nil, "", err
		}
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = cursorOf(out[limit-1])
	}
	return out, next, s.loadReviewers(ctx, out)
}

// Comment is a comment on a change request, or a review's.
type Comment struct {
	ID        [16]byte
	Change    [16]byte
	Author    string
	Body      string
	Path      string
	Line      int64
	Revision  string
	Verdict   string
	CreatedAt time.Time
}

// NewComment is a comment to post.
type NewComment struct {
	Change   [16]byte
	Body     string
	Path     string
	Line     int64
	Revision string
	By       string
}

// PostComment comments on a change request.
func (s *Sources) PostComment(ctx context.Context, n NewComment) (Comment, error) {
	body, err := text("comment", n.Body)
	if err != nil {
		return Comment{}, err
	}
	if body == "" {
		return Comment{}, fmt.Errorf("a comment says something: %w", api.ErrInvalid)
	}
	if n.Path, err = line("path", n.Path, MaxRef, false); err != nil {
		return Comment{}, err
	}
	if n.Revision, err = line("revision", n.Revision, MaxRef, false); err != nil {
		return Comment{}, err
	}
	n.Body = body
	return s.comment(ctx, n, "")
}

func (s *Sources) comment(ctx context.Context, n NewComment, verdict string) (Comment, error) {
	id := ids.New()
	err := dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		c, err := scanChange(tx.QueryRow(ctx, "SELECT "+changeColumns+" FROM rookery.change_requests c WHERE c.id = $1 FOR UPDATE", n.Change))
		if err != nil {
			return err
		}
		var line any
		if n.Line > 0 {
			line = n.Line
		}
		if _, err := tx.Exec(ctx, `INSERT INTO rookery.change_comments (id, change, author, body, path, line, revision, verdict)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, id, n.Change, n.By, n.Body, nullable(n.Path), line, nullable(n.Revision),
			nullable(verdict)); err != nil {
			return err
		}
		kind, summary := "rookery.change.commented", fmt.Sprintf("#%d: a comment", c.Number)
		if verdict != "" {
			if _, err := tx.Exec(ctx, `INSERT INTO rookery.change_reviewers (change, principal, verdict, at) VALUES ($1, $2, $3, now())
				ON CONFLICT (change, principal) DO UPDATE SET verdict = EXCLUDED.verdict, at = EXCLUDED.at`, n.Change, n.By, verdict); err != nil {
				return err
			}
			kind, summary = "rookery.change.reviewed", fmt.Sprintf("#%d: %s", c.Number, verdict)
		}
		if _, err := tx.Exec(ctx, "UPDATE rookery.change_requests SET updated_at = now() WHERE id = $1", n.Change); err != nil {
			return err
		}
		cid := n.Change
		_, err = s.record(ctx, tx, Event{Target: Target{Repository: c.Repository, Kind: TargetChange, Change: &cid}, Kind: kind,
			Namespace: "rookery", Actor: n.By, Summary: summary, Data: api.Values{"comment": ids.Hex(id)}})
		return err
	})
	if err != nil {
		return Comment{}, err
	}
	return scanComment(s.q(ctx).QueryRow(ctx, "SELECT "+commentColumns+" FROM rookery.change_comments WHERE id = $1", id))
}

// Review records a verdict, with its comment.
func (s *Sources) Review(ctx context.Context, change [16]byte, verdict, body, by string) (Change, error) {
	if verdict != VerdictApproved && verdict != VerdictChangesRequested && verdict != VerdictCommented {
		return Change{}, fmt.Errorf("no such verdict as %q: %w", verdict, api.ErrInvalid)
	}
	body, err := text("review", body)
	if err != nil {
		return Change{}, err
	}
	if _, err := s.comment(ctx, NewComment{Change: change, Body: body, By: by}, verdict); err != nil {
		return Change{}, err
	}
	return s.Change(ctx, change)
}

const commentColumns = "id, change, author, body, path, line, revision, verdict, created_at"

func scanComment(row pgx.Row) (Comment, error) {
	var c Comment
	var path, rev, verdict *string
	var line *int64
	if err := row.Scan(&c.ID, &c.Change, &c.Author, &c.Body, &path, &line, &rev, &verdict, &c.CreatedAt); err != nil {
		return c, err
	}
	c.Path, c.Revision, c.Verdict = deref(path), deref(rev), deref(verdict)
	if line != nil {
		c.Line = *line
	}
	return c, nil
}

// Comments are a change request's comments and reviews, oldest first.
func (s *Sources) Comments(ctx context.Context, change [16]byte) ([]Comment, error) {
	rows, err := s.q(ctx).Query(ctx, "SELECT "+commentColumns+" FROM rookery.change_comments WHERE change = $1 ORDER BY created_at, id", change)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Comment{}
	for rows.Next() {
		c, err := scanComment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Sources) indexChange(ctx context.Context, r Repository, c Change) {
	if s.o.Entities == nil {
		return
	}
	if _, err := s.o.Entities.Register(context.WithoutCancel(ctx), "", entities.Record{URI: c.URI(),
		Title: fmt.Sprintf("#%d %s", c.Number, c.Title), Subtitle: r.Name, Icon: "git-pull-request", Space: r.Space,
		Parent: r.URI(), SearchText: c.Description}); err != nil {
		s.log.Warn("cannot index a change request", "change", c.URI(), "err", err)
	}
}

// tellReviewers tells people newly asked to review, who may view the
// repository, other than who asked.
func (s *Sources) tellReviewers(ctx context.Context, r Repository, c Change, by string, people []string) {
	acc := s.o.Platform.Access()
	for _, p := range people {
		if p == by || !strings.HasPrefix(p, "user:") {
			continue
		}
		if l, err := acc.Level(ctx, p, r.URI()); err != nil || l < api.LevelView {
			continue
		}
		if _, err := s.o.Platform.Notify().Send(ctx, api.Notification{To: p, Kind: TellReview,
			Title: fmt.Sprintf("Review %s #%d", r.Name, c.Number), Body: c.Title, Link: c.URI(), From: by,
			Data: api.Values{"repository": r.URI(), "change": c.URI()}}); err != nil {
			s.log.Warn("cannot tell a reviewer", "change", c.URI(), "to", p, "err", err)
		}
	}
}
