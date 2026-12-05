// Package issues keeps the issues of spaces with a key, such as projects
// and teams (rookery.issues): numbered by the key (ROOK-12), in workflow
// states from the space's settings, ordered by hand for boards, with
// comments, relations, labels, cycles, saved views and their activity.
//
// The caller (the facet) has checked the actor's level on the space; this
// package keeps the records and their side effects in step: each issue's
// resource issue://<32 hex> sits in its space's, so the space's grants
// reach it and its description document; it is an entity, so it shows in
// search and mentions, with issue://<key> as an alias; and people are
// told of what concerns them through Notify.
package issues

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/documents"
	"github.com/aiviarium/rookery/platform/entities"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/ids"
	"github.com/aiviarium/rookery/platform/internal/rank"
	"github.com/aiviarium/rookery/platform/settings"
)

// Scheme is the URI scheme of issues.
const Scheme = "issue"

// URI is an issue's resource and entity URI.
func URI(id [16]byte) string { return Scheme + "://" + ids.Hex(id) }

// KeyURI is the alias of an issue's entity by its key.
func KeyURI(key string) string { return Scheme + "://" + key }

// SpaceURI is a space's resource.
func SpaceURI(id [16]byte) string { return "space://" + ids.Hex(id) }

// Limits.
const (
	MaxTitle     = 1024
	MaxAssignees = 20
	MaxLabels    = 50
	MaxComment   = 64 << 10
)

// Signals tells of changes by key, as the store's listener hears them.
type Signals interface {
	Signal(ctx context.Context, key string) <-chan struct{}
}

// Options configure New.
type Options struct {
	Pool     *pgxpool.Pool
	Platform api.Facilities
	// Settings resolves a space's workflow; nil gives every space the
	// default workflow.
	Settings *settings.Settings
	// Entities indexes issues; nil leaves them out of search.
	Entities *entities.Entities
	// Documents holds descriptions; nil makes issues without one.
	Documents *documents.Documents
	// Signals wakes watches; nil polls.
	Signals Signals
	// Poll is how often a watch looks for changes without a signal
	// (default 2 s; 200 ms without Signals).
	Poll time.Duration
	Log  *slog.Logger
}

// Issues are the issues on Postgres.
type Issues struct {
	o   Options
	log *slog.Logger
}

// New makes the issues. It starts nothing.
func New(o Options) (*Issues, error) {
	if o.Pool == nil || o.Platform == nil {
		return nil, errors.New("issues: a pool and the facilities are required")
	}
	log := o.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Issues{o: o, log: log}, nil
}

// Priorities, as stored: 0 is none, then urgent to low.
var Priorities = []string{"none", "urgent", "high", "medium", "low"}

// Issue is an issue's record.
type Issue struct {
	ID          [16]byte
	Space       [16]byte
	SpaceKey    string
	Number      int64
	Title       string
	State       string
	Category    string
	Priority    int
	Estimate    *float64
	Due         string // YYYY-MM-DD, or ""
	Cycle       *[16]byte
	Parent      *[16]byte
	Rank        string
	Description *[16]byte
	Assignees   []string
	Labels      [][16]byte
	Relations   []Relation
	Subscribers []string
	CreatedBy   string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	StartedAt   *time.Time
	CompletedAt *time.Time
	CanceledAt  *time.Time
}

// Key is the issue's key, such as ROOK-12.
func (i Issue) Key() string { return i.SpaceKey + "-" + strconv.FormatInt(i.Number, 10) }

// URI is the issue's URI.
func (i Issue) URI() string { return URI(i.ID) }

// Subscribed reports whether a person is told of the issue's changes.
func (i Issue) Subscribed(principal string) bool { return slices.Contains(i.Subscribers, principal) }

const issueColumns = `i.id, i.space_id, coalesce(s.key, ''), i.number, i.title, i.state, i.category, i.priority, i.estimate,
	coalesce(to_char(i.due, 'YYYY-MM-DD'), ''), i.cycle, i.parent, i.rank, i.description, i.created_by, i.created_at,
	i.updated_at, i.started_at, i.completed_at, i.canceled_at`

const issueFrom = ` FROM rookery.issues i JOIN rookery.spaces s ON s.id = i.space_id`

func scanIssue(r pgx.Row) (Issue, error) {
	var i Issue
	err := r.Scan(&i.ID, &i.Space, &i.SpaceKey, &i.Number, &i.Title, &i.State, &i.Category, &i.Priority, &i.Estimate,
		&i.Due, &i.Cycle, &i.Parent, &i.Rank, &i.Description, &i.CreatedBy, &i.CreatedAt, &i.UpdatedAt,
		&i.StartedAt, &i.CompletedAt, &i.CanceledAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return i, fmt.Errorf("no such issue: %w", api.ErrNotFound)
	}
	return i, err
}

func (s *Issues) q(ctx context.Context) dbtx.Querier { return dbtx.On(ctx, s.o.Pool) }

// Get is an issue, with its assignees, labels, relations and subscribers.
func (s *Issues) Get(ctx context.Context, id [16]byte) (Issue, error) {
	i, err := scanIssue(s.q(ctx).QueryRow(ctx, "SELECT "+issueColumns+issueFrom+" WHERE i.id = $1", id))
	if err != nil {
		return i, err
	}
	list := []Issue{i}
	if err := s.fill(ctx, list); err != nil {
		return i, err
	}
	return list[0], nil
}

var keyForm = regexp.MustCompile(`^([A-Z][A-Z0-9]{1,9})-([1-9][0-9]{0,17})$`)

// ParseKey splits a key such as ROOK-12.
func ParseKey(key string) (spaceKey string, number int64, ok bool) {
	m := keyForm.FindStringSubmatch(key)
	if m == nil {
		return "", 0, false
	}
	n, err := strconv.ParseInt(m[2], 10, 64)
	return m[1], n, err == nil
}

// ByKey is an issue by its key.
func (s *Issues) ByKey(ctx context.Context, key string) (Issue, error) {
	sk, n, ok := ParseKey(key)
	if !ok {
		return Issue{}, fmt.Errorf("%q is not an issue's key, such as ROOK-12: %w", key, api.ErrInvalid)
	}
	var id [16]byte
	err := s.q(ctx).QueryRow(ctx, "SELECT i.id"+issueFrom+" WHERE s.key = $1 AND i.number = $2", sk, n).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Issue{}, fmt.Errorf("no issue %s: %w", key, api.ErrNotFound)
	}
	if err != nil {
		return Issue{}, err
	}
	return s.Get(ctx, id)
}

// fill loads the lists of issues: assignees, labels, relations and
// subscribers, in four queries for the lot.
func (s *Issues) fill(ctx context.Context, list []Issue) error {
	if len(list) == 0 {
		return nil
	}
	at := make(map[[16]byte]int, len(list))
	idList := make([][16]byte, len(list))
	for n, i := range list {
		at[i.ID], idList[n] = n, i.ID
		list[n].Assignees, list[n].Labels, list[n].Relations, list[n].Subscribers = []string{}, [][16]byte{}, []Relation{}, []string{}
	}
	q := s.q(ctx)
	strs := func(sql string, add func(n int, v string)) error {
		rows, err := q.Query(ctx, sql, idList)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id [16]byte
			var v string
			if err := rows.Scan(&id, &v); err != nil {
				return err
			}
			add(at[id], v)
		}
		return rows.Err()
	}
	if err := strs("SELECT issue, principal FROM rookery.issue_assignees WHERE issue = ANY($1) ORDER BY principal",
		func(n int, v string) { list[n].Assignees = append(list[n].Assignees, v) }); err != nil {
		return err
	}
	if err := strs("SELECT issue, principal FROM rookery.issue_subscribers WHERE issue = ANY($1) ORDER BY principal",
		func(n int, v string) { list[n].Subscribers = append(list[n].Subscribers, v) }); err != nil {
		return err
	}
	rows, err := q.Query(ctx, `SELECT k.issue, k.label FROM rookery.issue_label_links k JOIN rookery.issue_labels l ON l.id = k.label
		WHERE k.issue = ANY($1) ORDER BY lower(l.name)`, idList)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, label [16]byte
		if err := rows.Scan(&id, &label); err != nil {
			rows.Close()
			return err
		}
		list[at[id]].Labels = append(list[at[id]].Labels, label)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	return s.fillRelations(ctx, list, at, idList)
}

// ---- workflow

// Categories of workflow states.
const (
	CategoryBacklog   = "backlog"
	CategoryUnstarted = "unstarted"
	CategoryStarted   = "started"
	CategoryCompleted = "completed"
	CategoryCanceled  = "canceled"
)

// Categories are the categories, in their order.
var Categories = []string{CategoryBacklog, CategoryUnstarted, CategoryStarted, CategoryCompleted, CategoryCanceled}

// State is a state of a space's workflow.
type State struct {
	ID       string
	Name     string
	Category string
	Color    string
}

// StatesKey is the setting, in namespace rookery, that holds a space's
// workflow: a list of {id, name, category, color}.
const StatesKey = "rookery.issues.states"

// DefaultStates is the workflow of a space that sets none.
var DefaultStates = []State{
	{ID: "backlog", Name: "Backlog", Category: CategoryBacklog, Color: "#95a2b3"},
	{ID: "todo", Name: "Todo", Category: CategoryUnstarted, Color: "#e2e2e2"},
	{ID: "in-progress", Name: "In Progress", Category: CategoryStarted, Color: "#f2c94c"},
	{ID: "in-review", Name: "In Review", Category: CategoryStarted, Color: "#5e6ad2"},
	{ID: "done", Name: "Done", Category: CategoryCompleted, Color: "#4cb782"},
	{ID: "canceled", Name: "Canceled", Category: CategoryCanceled, Color: "#95a2b3"},
}

// Setting declares StatesKey: a JSON list of states, at global and space
// scope, so a team's workflow reaches its projects.
var Setting = settings.Declaration{Namespace: "rookery", Key: StatesKey, Title: "Workflow states", Type: "json",
	Category: "Issues", Scopes: []settings.Scope{settings.ScopeGlobal, settings.ScopeSpace}, Default: StatesValue(DefaultStates),
	Description: "The states of a space's issues, in order: each {id, name, category, color}, with category one of backlog, unstarted, started, completed or canceled. New issues take the first."}

// StatesValue is a workflow as the setting holds it.
func StatesValue(states []State) api.Value {
	out := make([]any, len(states))
	for n, st := range states {
		m := api.Values{"id": st.ID, "name": st.Name, "category": st.Category}
		if st.Color != "" {
			m["color"] = st.Color
		}
		out[n] = m
	}
	return out
}

var stateID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)

// StatesOf reads a workflow from the setting's value.
func StatesOf(v api.Value) ([]State, error) {
	list, ok := v.([]any)
	if !ok || len(list) == 0 || len(list) > 50 {
		return nil, fmt.Errorf("%s is a list of 1 to 50 states: %w", StatesKey, api.ErrInvalid)
	}
	out := make([]State, 0, len(list))
	seen := map[string]bool{}
	for _, x := range list {
		m, ok := x.(api.Values)
		if !ok {
			return nil, fmt.Errorf("%s: each state is {id, name, category}: %w", StatesKey, api.ErrInvalid)
		}
		st := State{}
		st.ID, _ = m["id"].(string)
		st.Name, _ = m["name"].(string)
		st.Category, _ = m["category"].(string)
		st.Color, _ = m["color"].(string)
		switch {
		case !stateID.MatchString(st.ID):
			return nil, fmt.Errorf("%s: the state id %q is not lowercase letters, digits, - and _: %w", StatesKey, st.ID, api.ErrInvalid)
		case seen[st.ID]:
			return nil, fmt.Errorf("%s: the state %s is there twice: %w", StatesKey, st.ID, api.ErrInvalid)
		case st.Name == "":
			return nil, fmt.Errorf("%s: the state %s has no name: %w", StatesKey, st.ID, api.ErrInvalid)
		case !slices.Contains(Categories, st.Category):
			return nil, fmt.Errorf("%s: the state %s's category is not one of %s: %w", StatesKey, st.ID, strings.Join(Categories, ", "), api.ErrInvalid)
		}
		seen[st.ID] = true
		out = append(out, st)
	}
	return out, nil
}

// States is a space's workflow, from its settings (through its parents).
// A value that is not a workflow gives the default, and is logged.
func (s *Issues) States(ctx context.Context, space [16]byte) ([]State, error) {
	if s.o.Settings == nil {
		return DefaultStates, nil
	}
	r, err := s.o.Settings.Get(ctx, "rookery", StatesKey, settings.Target{Space: &space})
	if err != nil {
		return nil, err
	}
	states, err := StatesOf(r.Value)
	if err != nil {
		s.log.Warn("a space's workflow is not a list of states; it has the default", "space", ids.Hex(space), "err", err)
		return DefaultStates, nil
	}
	return states, nil
}

func stateIn(states []State, id string) (State, bool) {
	for _, st := range states {
		if st.ID == id {
			return st, true
		}
	}
	return State{}, false
}

// ---- spaces

// Space is what issues need of a space.
type Space struct {
	ID       [16]byte
	Key      string
	Archived bool
}

// SpaceOf is a space's key and whether it is archived. A space without a
// key, such as a personal one, holds no issues.
func (s *Issues) SpaceOf(ctx context.Context, id [16]byte) (Space, error) {
	sp := Space{ID: id}
	var key *string
	err := s.q(ctx).QueryRow(ctx, "SELECT key, archived FROM rookery.spaces WHERE id = $1", id).Scan(&key, &sp.Archived)
	if errors.Is(err, pgx.ErrNoRows) {
		return sp, fmt.Errorf("no such space: %w", api.ErrNotFound)
	}
	if err != nil {
		return sp, err
	}
	if key == nil {
		return sp, fmt.Errorf("the space has no key, so it holds no issues: %w", api.ErrPrecondition)
	}
	sp.Key = *key
	return sp, nil
}

// KeyedSpaces are the spaces with a key: those that hold issues.
func (s *Issues) KeyedSpaces(ctx context.Context) ([][16]byte, error) {
	rows, err := s.q(ctx).Query(ctx, "SELECT id FROM rookery.spaces WHERE key IS NOT NULL ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := [][16]byte{}
	for rows.Next() {
		var id [16]byte
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ---- writing

// NewIssue is an issue to make.
type NewIssue struct {
	Space       [16]byte
	Title       string
	Description string // Markdown, or ""
	State       string // "": the workflow's first
	Priority    int
	Estimate    *float64
	Due         string
	Cycle       *[16]byte
	Parent      *[16]byte
	Assignees   []string
	Labels      [][16]byte
	By          string
}

func checkTitle(t string) (string, error) {
	t = strings.TrimSpace(t)
	if t == "" || len(t) > MaxTitle {
		return "", fmt.Errorf("an issue's title is 1 to %d bytes: %w", MaxTitle, api.ErrInvalid)
	}
	return t, nil
}

// CheckDate checks a date of the form YYYY-MM-DD.
func CheckDate(what, d string) error {
	if _, err := time.Parse(time.DateOnly, d); err != nil {
		return fmt.Errorf("%s %q is not a date YYYY-MM-DD: %w", what, d, api.ErrInvalid)
	}
	return nil
}

func checkPeople(ps []string) ([]string, error) {
	if len(ps) > MaxAssignees {
		return nil, fmt.Errorf("an issue has at most %d assignees: %w", MaxAssignees, api.ErrInvalid)
	}
	out := []string{}
	for _, p := range ps {
		if !strings.HasPrefix(p, "user:") || len(p) <= len("user:") {
			return nil, fmt.Errorf("an assignee is a person, user:<sub>, not %q: %w", p, api.ErrInvalid)
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out, nil
}

func uniqueIDs(list [][16]byte) [][16]byte {
	out := [][16]byte{}
	for _, id := range list {
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	slices.SortFunc(out, func(a, b [16]byte) int { return strings.Compare(string(a[:]), string(b[:])) })
	return out
}

// inSpace checks that ids name rows of a table in a space.
func inSpace(ctx context.Context, tx pgx.Tx, table, what string, space [16]byte, list [][16]byte) error {
	if len(list) == 0 {
		return nil
	}
	var n int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM rookery."+table+" WHERE space_id = $1 AND id = ANY($2)", space, list).Scan(&n); err != nil {
		return err
	}
	if n != len(list) {
		return fmt.Errorf("a %s is not one of the issue's space: %w", what, api.ErrInvalid)
	}
	return nil
}

// Create makes an issue at the top of its space's manual order.
func (s *Issues) Create(ctx context.Context, n NewIssue) (Issue, error) {
	title, err := checkTitle(n.Title)
	if err != nil {
		return Issue{}, err
	}
	sp, err := s.SpaceOf(ctx, n.Space)
	if err != nil {
		return Issue{}, err
	}
	if sp.Archived {
		return Issue{}, fmt.Errorf("the space is archived: %w", api.ErrPrecondition)
	}
	states, err := s.States(ctx, n.Space)
	if err != nil {
		return Issue{}, err
	}
	st := states[0]
	if n.State != "" {
		var ok bool
		if st, ok = stateIn(states, n.State); !ok {
			return Issue{}, fmt.Errorf("the space's workflow has no state %q: %w", n.State, api.ErrInvalid)
		}
	}
	if n.Priority < 0 || n.Priority >= len(Priorities) {
		return Issue{}, fmt.Errorf("no such priority: %w", api.ErrInvalid)
	}
	if n.Due != "" {
		if err := CheckDate("the due date", n.Due); err != nil {
			return Issue{}, err
		}
	}
	assignees, err := checkPeople(n.Assignees)
	if err != nil {
		return Issue{}, err
	}
	labels := uniqueIDs(n.Labels)
	if len(labels) > MaxLabels {
		return Issue{}, fmt.Errorf("an issue has at most %d labels: %w", MaxLabels, api.ErrInvalid)
	}
	// The description's first state is made before anything is written:
	// Markdown needs the replica, and without it nothing is made.
	var initial []byte
	if s.o.Documents != nil {
		if n.Description != "" {
			c, _ := markdown(n.Description)
			if initial, err = s.o.Documents.Initial(ctx, c); err != nil {
				return Issue{}, fmt.Errorf("the description: %w", err)
			}
		} else if initial, err = s.o.Documents.Initial(ctx, nil); err != nil {
			initial = nil // the first editor adds the first paragraph
		}
	}
	id := ids.New()
	uri := URI(id)
	acc := s.o.Platform.Access()
	if err := acc.SetParent(ctx, uri, SpaceURI(n.Space)); err != nil {
		return Issue{}, err
	}
	now := time.Now()
	var started, completed, canceled *time.Time
	switch st.Category {
	case CategoryStarted:
		started = &now
	case CategoryCompleted:
		started, completed = &now, &now
	case CategoryCanceled:
		canceled = &now
	}
	err = dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := inSpace(ctx, tx, "issue_labels", "label", n.Space, labels); err != nil {
			return err
		}
		if n.Cycle != nil {
			if err := inSpace(ctx, tx, "issue_cycles", "cycle", n.Space, [][16]byte{*n.Cycle}); err != nil {
				return err
			}
		}
		if n.Parent != nil {
			if err := inSpace(ctx, tx, "issues", "parent issue", n.Space, [][16]byte{*n.Parent}); err != nil {
				return err
			}
		}
		var number int64
		if err := tx.QueryRow(ctx, `INSERT INTO rookery.issue_counters (space_id, last) VALUES ($1, 1)
			ON CONFLICT (space_id) DO UPDATE SET last = rookery.issue_counters.last + 1 RETURNING last`, n.Space).Scan(&number); err != nil {
			return err
		}
		var top *string
		if err := tx.QueryRow(ctx, `SELECT min(rank) FROM rookery.issues WHERE space_id = $1`, n.Space).Scan(&top); err != nil {
			return err
		}
		r := rank.Between("", deref(top))
		var due any
		if n.Due != "" {
			due = n.Due
		}
		if _, err := tx.Exec(ctx, `INSERT INTO rookery.issues (id, space_id, number, title, state, category, priority, estimate, due,
			cycle, parent, rank, created_by, created_at, updated_at, started_at, completed_at, canceled_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::date, $10, $11, $12, $13, $14, $14, $15, $16, $17)`,
			id, n.Space, number, title, st.ID, st.Category, n.Priority, n.Estimate, due, n.Cycle, n.Parent, r, n.By, now,
			started, completed, canceled); err != nil {
			return err
		}
		if err := setAssignees(ctx, tx, id, assignees); err != nil {
			return err
		}
		if err := setLabels(ctx, tx, id, labels); err != nil {
			return err
		}
		if err := subscribe(ctx, tx, id, append([]string{n.By}, assignees...)); err != nil {
			return err
		}
		return s.record(ctx, tx, id, n.Space, n.By, "created", nil, api.Values{"title": title})
	})
	if err != nil {
		_ = acc.Forget(context.WithoutCancel(ctx), uri)
		return Issue{}, err
	}
	if s.o.Documents != nil {
		doc, err := s.o.Documents.Create(ctx, documents.NewDocument{Parent: uri, Space: &n.Space, Title: title, CreatedBy: n.By, Initial: initial})
		if err != nil {
			s.log.Warn("an issue is made without its description", "issue", uri, "err", err)
		} else if _, err := s.q(ctx).Exec(ctx, "UPDATE rookery.issues SET description = $2 WHERE id = $1", id, doc.ID); err != nil {
			return Issue{}, err
		}
	}
	i, err := s.Get(ctx, id)
	if err != nil {
		return Issue{}, err
	}
	s.index(ctx, i, states)
	s.tellAssigned(ctx, i, n.By, assignees)
	return i, nil
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// markdown is Markdown as content for the documents' replica.
func markdown(md string) (documents.Content, error) {
	return json.Marshal(map[string]string{documents.FormatMarkdown: md})
}

func setAssignees(ctx context.Context, tx pgx.Tx, id [16]byte, people []string) error {
	if _, err := tx.Exec(ctx, "DELETE FROM rookery.issue_assignees WHERE issue = $1", id); err != nil {
		return err
	}
	if len(people) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, "INSERT INTO rookery.issue_assignees (issue, principal) SELECT $1, unnest($2::text[])", id, people)
	return err
}

func setLabels(ctx context.Context, tx pgx.Tx, id [16]byte, labels [][16]byte) error {
	if _, err := tx.Exec(ctx, "DELETE FROM rookery.issue_label_links WHERE issue = $1", id); err != nil {
		return err
	}
	if len(labels) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, "INSERT INTO rookery.issue_label_links (issue, label) SELECT $1, unnest($2::uuid[])", id, labels)
	return err
}

func subscribe(ctx context.Context, tx pgx.Tx, id [16]byte, people []string) error {
	var ps []string
	for _, p := range people {
		if strings.HasPrefix(p, "user:") && !slices.Contains(ps, p) {
			ps = append(ps, p)
		}
	}
	if len(ps) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO rookery.issue_subscribers (issue, principal) SELECT $1, unnest($2::text[])
		ON CONFLICT DO NOTHING`, id, ps)
	return err
}

// Change is changes to an issue; nil fields stay.
type Change struct {
	Title     *string
	State     *string
	Priority  *int
	Estimate  *float64
	Due       *string
	Cycle     *[16]byte
	Parent    *[16]byte
	Assignees *[]string
	Labels    *[][16]byte
	// Clear empties fields: estimate, due, cycle or parent.
	Clear []string
	By    string
}

// Clearable are the fields Change.Clear may name.
var Clearable = []string{"estimate", "due", "cycle", "parent"}

// Update changes an issue, recording each field that changed.
func (s *Issues) Update(ctx context.Context, id [16]byte, ch Change) (Issue, error) {
	for _, f := range ch.Clear {
		if !slices.Contains(Clearable, f) {
			return Issue{}, fmt.Errorf("%q is not a field to clear: %w", f, api.ErrInvalid)
		}
	}
	clear := func(f string) bool { return slices.Contains(ch.Clear, f) }
	var before Issue
	var states []State
	var newAssignees []string
	err := dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if before, err = s.lock(ctx, tx, id); err != nil {
			return err
		}
		if states, err = s.States(ctx, before.Space); err != nil {
			return err
		}
		sets, args := []string{}, []any{id}
		set := func(col string, v any) {
			args = append(args, v)
			sets = append(sets, fmt.Sprintf("%s = $%d", col, len(args)))
		}
		changed := false
		rec := func(kind string, old, new any) error {
			changed = true
			return s.record(ctx, tx, id, before.Space, ch.By, kind, old, new)
		}
		if ch.Title != nil {
			t, err := checkTitle(*ch.Title)
			if err != nil {
				return err
			}
			if t != before.Title {
				set("title", t)
				if err := rec("title", before.Title, t); err != nil {
					return err
				}
			}
		}
		if ch.State != nil && *ch.State != before.State {
			st, ok := stateIn(states, *ch.State)
			if !ok {
				return fmt.Errorf("the space's workflow has no state %q: %w", *ch.State, api.ErrInvalid)
			}
			for col, v := range stateDates(before, st.Category) {
				set(col, v)
			}
			set("state", st.ID)
			set("category", st.Category)
			if err := rec("state", before.State, st.ID); err != nil {
				return err
			}
		}
		if ch.Priority != nil && *ch.Priority != before.Priority {
			if *ch.Priority < 0 || *ch.Priority >= len(Priorities) {
				return fmt.Errorf("no such priority: %w", api.ErrInvalid)
			}
			set("priority", *ch.Priority)
			if err := rec("priority", Priorities[before.Priority], Priorities[*ch.Priority]); err != nil {
				return err
			}
		}
		if clear("estimate") || ch.Estimate != nil {
			var v *float64
			if !clear("estimate") {
				v = ch.Estimate
			}
			if !sameFloat(before.Estimate, v) {
				set("estimate", v)
				if err := rec("estimate", floatValue(before.Estimate), floatValue(v)); err != nil {
					return err
				}
			}
		}
		if clear("due") || ch.Due != nil {
			v := ""
			if !clear("due") {
				v = *ch.Due
				if err := CheckDate("the due date", v); err != nil {
					return err
				}
			}
			if v != before.Due {
				var due any
				if v != "" {
					due = v
				}
				args = append(args, due)
				sets = append(sets, fmt.Sprintf("due = $%d::date", len(args)))
				if err := rec("due", strValue(before.Due), strValue(v)); err != nil {
					return err
				}
			}
		}
		if clear("cycle") || ch.Cycle != nil {
			var v *[16]byte
			if !clear("cycle") {
				v = ch.Cycle
				if err := inSpace(ctx, tx, "issue_cycles", "cycle", before.Space, [][16]byte{*v}); err != nil {
					return err
				}
			}
			if !sameID(before.Cycle, v) {
				set("cycle", v)
				if err := rec("cycle", idValue(before.Cycle), idValue(v)); err != nil {
					return err
				}
			}
		}
		if clear("parent") || ch.Parent != nil {
			var v *[16]byte
			if !clear("parent") {
				v = ch.Parent
				if err := s.checkParent(ctx, tx, before, *v); err != nil {
					return err
				}
			}
			if !sameID(before.Parent, v) {
				set("parent", v)
				if err := rec("parent", idValue(before.Parent), idValue(v)); err != nil {
					return err
				}
			}
		}
		if ch.Assignees != nil {
			people, err := checkPeople(*ch.Assignees)
			if err != nil {
				return err
			}
			if !slices.Equal(people, before.Assignees) {
				if err := setAssignees(ctx, tx, id, people); err != nil {
					return err
				}
				if err := subscribe(ctx, tx, id, people); err != nil {
					return err
				}
				for _, p := range people {
					if !slices.Contains(before.Assignees, p) {
						newAssignees = append(newAssignees, p)
					}
				}
				if err := rec("assignees", strsValue(before.Assignees), strsValue(people)); err != nil {
					return err
				}
			}
		}
		if ch.Labels != nil {
			labels := uniqueIDs(*ch.Labels)
			if len(labels) > MaxLabels {
				return fmt.Errorf("an issue has at most %d labels: %w", MaxLabels, api.ErrInvalid)
			}
			if err := inSpace(ctx, tx, "issue_labels", "label", before.Space, labels); err != nil {
				return err
			}
			if !slices.Equal(labels, uniqueIDs(before.Labels)) {
				if err := setLabels(ctx, tx, id, labels); err != nil {
					return err
				}
				if err := rec("labels", idsValue(before.Labels), idsValue(labels)); err != nil {
					return err
				}
			}
		}
		if !changed {
			return nil
		}
		set("updated_at", time.Now())
		_, err = tx.Exec(ctx, "UPDATE rookery.issues SET "+strings.Join(sets, ", ")+" WHERE id = $1", args...)
		return err
	})
	if err != nil {
		return Issue{}, err
	}
	after, err := s.Get(ctx, id)
	if err != nil {
		return Issue{}, err
	}
	if after.Title != before.Title || after.State != before.State {
		s.index(ctx, after, states)
	}
	if after.Title != before.Title {
		s.retitle(ctx, after)
	}
	s.tellAssigned(ctx, after, ch.By, newAssignees)
	if after.State != before.State {
		s.tellState(ctx, after, ch.By, states)
	}
	return after, nil
}

// lock reads an issue and holds its row until the transaction ends.
func (s *Issues) lock(ctx context.Context, tx pgx.Tx, id [16]byte) (Issue, error) {
	i, err := scanIssue(tx.QueryRow(ctx, "SELECT "+issueColumns+issueFrom+" WHERE i.id = $1 FOR UPDATE OF i", id))
	if err != nil {
		return i, err
	}
	list := []Issue{i}
	if err := s.fill(ctx, list); err != nil {
		return i, err
	}
	return list[0], nil
}

// stateDates are the columns of dates a move to a category sets: the
// first start is kept, and completed and canceled hold only while the
// issue is in such a state.
func stateDates(i Issue, category string) map[string]any {
	now := time.Now()
	out := map[string]any{"completed_at": nil, "canceled_at": nil}
	switch category {
	case CategoryStarted:
		if i.StartedAt == nil {
			out["started_at"] = now
		}
	case CategoryCompleted:
		if i.StartedAt == nil {
			out["started_at"] = now
		}
		out["completed_at"] = now
		if i.CompletedAt != nil {
			out["completed_at"] = *i.CompletedAt
		}
	case CategoryCanceled:
		out["canceled_at"] = now
		if i.CanceledAt != nil {
			out["canceled_at"] = *i.CanceledAt
		}
	}
	return out
}

// checkParent refuses a parent in another space, and one that would make
// a loop of sub-issues.
func (s *Issues) checkParent(ctx context.Context, tx pgx.Tx, i Issue, parent [16]byte) error {
	if parent == i.ID {
		return fmt.Errorf("an issue is not its own sub-issue: %w", api.ErrInvalid)
	}
	if err := inSpace(ctx, tx, "issues", "parent issue", i.Space, [][16]byte{parent}); err != nil {
		return err
	}
	var loop bool
	err := tx.QueryRow(ctx, `WITH RECURSIVE up(id) AS (
		  SELECT $1::uuid UNION SELECT i.parent FROM rookery.issues i JOIN up ON i.id = up.id WHERE i.parent IS NOT NULL
		) SELECT EXISTS (SELECT 1 FROM up WHERE id = $2)`, parent, i.ID).Scan(&loop)
	if err != nil {
		return err
	}
	if loop {
		return fmt.Errorf("the parent is a sub-issue of this issue: %w", api.ErrInvalid)
	}
	return nil
}

// Move puts an issue in its space's manual order: right after after,
// right before before, between the two, or at the top with neither; and
// to a state, when one is given.
func (s *Issues) Move(ctx context.Context, id [16]byte, after, before *[16]byte, state *string, by string) (Issue, error) {
	var old Issue
	var states []State
	err := dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if old, err = s.lock(ctx, tx, id); err != nil {
			return err
		}
		// Ranks of a space change one at a time, so two moves don't both
		// take the same place.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('rookery.issues.rank:' || $1::uuid::text, 0))", old.Space); err != nil {
			return err
		}
		rankOf := func(other [16]byte) (string, error) {
			if other == id {
				return "", fmt.Errorf("an issue is not moved next to itself: %w", api.ErrInvalid)
			}
			var r string
			err := tx.QueryRow(ctx, "SELECT rank FROM rookery.issues WHERE id = $1 AND space_id = $2", other, old.Space).Scan(&r)
			if errors.Is(err, pgx.ErrNoRows) {
				return "", fmt.Errorf("the issue to move next to is not in the same space: %w", api.ErrInvalid)
			}
			return r, err
		}
		var lo, hi *string
		switch {
		case after != nil && before != nil:
			a, err := rankOf(*after)
			if err != nil {
				return err
			}
			b, err := rankOf(*before)
			if err != nil {
				return err
			}
			if a >= b {
				return fmt.Errorf("after must come before before: %w", api.ErrInvalid)
			}
			lo, hi = &a, &b
		case after != nil:
			a, err := rankOf(*after)
			if err != nil {
				return err
			}
			lo = &a
			if err := tx.QueryRow(ctx, "SELECT min(rank) FROM rookery.issues WHERE space_id = $1 AND rank > $2 AND id <> $3", old.Space, a, id).Scan(&hi); err != nil {
				return err
			}
		case before != nil:
			b, err := rankOf(*before)
			if err != nil {
				return err
			}
			hi = &b
			if err := tx.QueryRow(ctx, "SELECT max(rank) FROM rookery.issues WHERE space_id = $1 AND rank < $2 AND id <> $3", old.Space, b, id).Scan(&lo); err != nil {
				return err
			}
		default:
			if err := tx.QueryRow(ctx, "SELECT min(rank) FROM rookery.issues WHERE space_id = $1 AND id <> $2", old.Space, id).Scan(&hi); err != nil {
				return err
			}
		}
		r := rank.Between(deref(lo), deref(hi))
		sets, args := []string{"rank = $2", "updated_at = now()"}, []any{id, r}
		if err := s.record(ctx, tx, id, old.Space, by, "moved", old.Rank, r); err != nil {
			return err
		}
		if state != nil && *state != old.State {
			if states, err = s.States(ctx, old.Space); err != nil {
				return err
			}
			st, ok := stateIn(states, *state)
			if !ok {
				return fmt.Errorf("the space's workflow has no state %q: %w", *state, api.ErrInvalid)
			}
			args = append(args, st.ID, st.Category)
			sets = append(sets, fmt.Sprintf("state = $%d", len(args)-1), fmt.Sprintf("category = $%d", len(args)))
			for col, v := range stateDates(old, st.Category) {
				args = append(args, v)
				sets = append(sets, fmt.Sprintf("%s = $%d", col, len(args)))
			}
			if err := s.record(ctx, tx, id, old.Space, by, "state", old.State, st.ID); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, "UPDATE rookery.issues SET "+strings.Join(sets, ", ")+" WHERE id = $1", args...)
		return err
	})
	if err != nil {
		return Issue{}, err
	}
	i, err := s.Get(ctx, id)
	if err != nil {
		return Issue{}, err
	}
	if i.State != old.State {
		s.index(ctx, i, states)
		s.tellState(ctx, i, by, states)
	}
	return i, nil
}

// Delete removes an issue with its comments, relations, activity and
// description, and takes it out of the index. It reports whether there
// was one.
func (s *Issues) Delete(ctx context.Context, id [16]byte, by string) (bool, error) {
	var i Issue
	err := dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if i, err = s.lock(ctx, tx, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM rookery.issues WHERE id = $1", id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM rookery.issue_activity WHERE issue = $1", id); err != nil {
			return err
		}
		return s.record(ctx, tx, id, i.Space, by, "deleted", nil, nil)
	})
	if errors.Is(err, api.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if i.Description != nil && s.o.Documents != nil {
		if _, err := s.o.Documents.Delete(ctx, *i.Description); err != nil {
			s.log.Warn("cannot delete an issue's description", "issue", i.URI(), "err", err)
		}
	}
	if s.o.Entities != nil {
		for _, u := range []string{i.URI(), KeyURI(i.Key())} {
			if _, err := s.o.Entities.Remove(ctx, "", u); err != nil {
				s.log.Warn("cannot take an issue out of the index", "issue", u, "err", err)
			}
		}
	}
	return true, s.o.Platform.Access().Forget(ctx, i.URI())
}

// index registers the issue as an entity, with its key as an alias.
func (s *Issues) index(ctx context.Context, i Issue, states []State) {
	if s.o.Entities == nil {
		return
	}
	sub := i.Key()
	if st, ok := stateIn(states, i.State); ok {
		sub += " · " + st.Name
	}
	refs := []string{}
	if i.Parent != nil {
		refs = append(refs, URI(*i.Parent))
	}
	space := i.Space
	if _, err := s.o.Entities.Register(ctx, "", entities.Record{URI: i.URI(), Title: i.Title, Subtitle: sub, Icon: "issue",
		Space: &space, Refs: refs, SearchText: i.Key()}); err != nil {
		s.log.Warn("cannot index an issue", "issue", i.URI(), "err", err)
		return
	}
	if err := s.o.Entities.Alias(ctx, "", KeyURI(i.Key()), i.URI()); err != nil {
		s.log.Warn("cannot index an issue's key", "issue", i.URI(), "err", err)
	}
}

// retitle gives the description document the issue's title.
func (s *Issues) retitle(ctx context.Context, i Issue) {
	if i.Description == nil || s.o.Documents == nil {
		return
	}
	if _, err := s.o.Documents.Rename(ctx, *i.Description, i.Title, "node:rookery"); err != nil {
		s.log.Warn("cannot rename an issue's description", "issue", i.URI(), "err", err)
	}
}

// ---- values for activity

func strValue(s string) api.Value {
	if s == "" {
		return nil
	}
	return s
}

func floatValue(f *float64) api.Value {
	if f == nil {
		return nil
	}
	return *f
}

func idValue(id *[16]byte) api.Value {
	if id == nil {
		return nil
	}
	return ids.Hex(*id)
}

func strsValue(ss []string) api.Value {
	out := make([]any, len(ss))
	for n, s := range ss {
		out[n] = s
	}
	return out
}

func idsValue(list [][16]byte) api.Value {
	out := make([]any, len(list))
	for n, id := range list {
		out[n] = ids.Hex(id)
	}
	return out
}

func sameFloat(a, b *float64) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
func sameID(a, b *[16]byte) bool   { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// isUnique reports a unique violation.
func isUnique(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}
