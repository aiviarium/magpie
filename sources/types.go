package sources

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/entities"
	"github.com/aiviarium/magpie/internal/ids"
)

// StatusStates are a status's states.
var StatusStates = []string{"pending", "running", "success", "failure", "error", "skipped", "neutral"}

// Status is a status a namespace set on a target.
type Status struct {
	Target     Target
	Namespace  string
	Name       string
	State      string
	Summary    string
	DetailsURL string
	Log        string
	Data       api.Value
	By         string
	At         time.Time
}

// FieldKinds are the kinds of form field.
var FieldKinds = []string{"text", "multiline", "number", "boolean", "choice", "principal", "branch", "revision"}

// TargetKinds are the kinds of target.
var TargetKinds = []string{TargetRepository, TargetRevision, TargetBranch, TargetChange}

// Field is a field of an action's form.
type Field struct {
	Name     string   `json:"name"`
	Label    string   `json:"label"`
	Kind     string   `json:"kind"`
	Help     string   `json:"help,omitempty"`
	Required bool     `json:"required,omitempty"`
	Choices  []string `json:"choices,omitempty"`
	// Default is kept as dyn's JSON, so it keeps its type.
	Default api.Value       `json:"-"`
	Def     json.RawMessage `json:"default,omitempty"`
}

// Action is an action a namespace offers.
type Action struct {
	Namespace    string
	ID           string
	Label        string
	Help         string
	AppliesTo    []string
	Repositories [][16]byte
	Categories   []string
	Abilities    []string
	Form         []Field
	Confirm      string
	Group        string
}

// The states of a run.
const (
	RunPending   = "pending"
	RunSucceeded = "succeeded"
	RunFailed    = "failed"
)

// Invocation is a run of an action.
type Invocation struct {
	ID         [16]byte
	Namespace  string
	Action     string
	Target     Target
	Input      api.Values
	By         string
	State      string
	Message    string
	At         time.Time
	ResolvedAt *time.Time
}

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
const TellReview = "magpie.sources.review"

// Reviewer is someone asked to review a change request, or who did.
type Reviewer struct {
	Principal string
	Requested bool
	Verdict   string // "" for none yet
	At        *time.Time
}

// External is where a change request lives outside Magpie.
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
	// Namespace is whose events these are: "" for Magpie's own.
	Namespace string
}

// Update is what UpdateChange changes; nil leaves a field.
type Update struct {
	Title, Description, Source, Target, SourceRevision, State, Category, MergedRevision *string
	Draft                                                                               *bool
	Reviewers                                                                           *[]string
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

// The kinds of target.
const (
	TargetRepository = "repository"
	TargetRevision   = "revision"
	TargetBranch     = "branch"
	TargetChange     = "change"
)

// Target is what a status, action or event is about.
type Target struct {
	Repository [16]byte
	Kind       string
	// Ref is a revision's or branch's id, for those kinds.
	Ref string
	// Change is a change request, for that kind.
	Change *[16]byte
}

// Event is an entry of a timeline.
type Event struct {
	Seq    int64
	Target Target
	// Kind is what happened, such as magpie.change.opened.
	Kind      string
	Namespace string
	Actor     string
	At        time.Time
	Summary   string
	Link      string
	Data      api.Value
}

// EventQuery selects a timeline's events, oldest first.
type EventQuery struct {
	Repository [16]byte
	Change     *[16]byte
	After      int64
	Limit      int
}

// The URI schemes of repositories and change requests.
const (
	RepositoryScheme = "repository"
	ChangeScheme     = "change"
)

// Limits.
const (
	MaxName        = 200
	MaxLocator     = 2048
	MaxTitle       = 1024
	MaxText        = 64 << 10
	MaxRef         = 1024
	MaxReviewers   = 50
	MaxLog         = 64 << 10
	MaxFields      = 30
	DefaultPage    = 50
	MaxPage        = 200
	DefaultEvents  = 100
	MaxEvents      = 500
	MaxRepoListing = 1000
)

// Signals tells of changes by key, as the store's listener hears them.
type Signals interface {
	Signal(ctx context.Context, key string) <-chan struct{}
}

// The store's signals of the timeline and of new runs of actions.
const (
	SignalEvents      = "sources"
	SignalInvocations = "sources.invocations"
)

// Repository is a registered repository.
type Repository struct {
	ID          [16]byte
	Name        string
	Space       *[16]byte
	Provider    string
	Locator     string
	Description string
	CreatedAt   time.Time
	CreatedBy   string
}

// NewRepository is a repository to register.
type NewRepository struct {
	Name        string
	Space       *[16]byte
	Provider    string
	Locator     string
	Description string
	By          string
}

// RepoChange is what UpdateRepository changes; nil leaves a field.
type RepoChange struct {
	Name, Description, Locator *string
}

// What a space's source is.
const (
	KindRepository = "repository"
	KindFolder     = "folder"
	KindDocument   = "document"
)

// Limits of a space's sources.
const (
	MaxSources = 200
	MaxPath    = 4096
)

// Source is something a space works from: a repository, a folder at a
// facet that serves files, or a document, which is any entity. Magpie
// never resolves a folder's facet: a client calls it.
type Source struct {
	ID    [16]byte
	Space [16]byte
	Kind  string
	// Label is what a member named it for the space, or "".
	Label      string
	Repository *[16]byte
	Facet      string
	Path       string
	URI        string
	Position   int
	CreatedAt  time.Time
	CreatedBy  string
}

// NewSource is a source to add. The caller has checked the actor may use
// the space and reach the source.
type NewSource struct {
	Space      [16]byte
	Kind       string
	Label      string
	Repository *[16]byte
	Facet      string
	Path       string
	URI        string
	By         string
}

// applies reports whether an action is offered on a target, whose change
// request, if any, is in category.
func (a Action) Applies(t Target, category string) bool {
	switch {
	case !slices.Contains(a.AppliesTo, t.Kind):
		return false
	case len(a.Repositories) > 0 && !slices.Contains(a.Repositories, t.Repository):
		return false
	case t.Kind == TargetChange && len(a.Categories) > 0 && !slices.Contains(a.Categories, category):
		return false
	}
	return true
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

func (n *NewChange) Check() error {
	var err error
	if n.Title, err = Line("title", n.Title, MaxTitle, true); err != nil {
		return err
	}
	if n.Description, err = Text("description", n.Description); err != nil {
		return err
	}
	if n.Source, err = Line("source", n.Source, MaxRef, true); err != nil {
		return err
	}
	if n.Target, err = Line("target", n.Target, MaxRef, true); err != nil {
		return err
	}
	if n.SourceRevision, err = Line("source revision", n.SourceRevision, MaxRef, false); err != nil {
		return err
	}
	if n.Reviewers, err = CheckPeople(n.Reviewers); err != nil {
		return err
	}
	if n.Category == "" {
		n.Category = CategoryOpen
	}
	if err := CheckCategory(n.Category); err != nil {
		return err
	}
	if n.State == "" {
		n.State = n.Category
		if n.Draft && n.Category == CategoryOpen {
			n.State = "draft"
		}
	}
	if n.State, err = Line("state", n.State, 100, true); err != nil {
		return err
	}
	if n.External != nil {
		if n.External.System, err = Line("external system", n.External.System, 100, true); err != nil {
			return err
		}
		if n.External.ID, err = Line("external id", n.External.ID, MaxRef, true); err != nil {
			return err
		}
		if n.External.URL, err = Line("external url", n.External.URL, MaxLocator, false); err != nil {
			return err
		}
	}
	return nil
}

// key is the target as one text.
func (t Target) Key() string {
	if t.Kind == TargetChange && t.Change != nil {
		return "change:" + ids.Hex(*t.Change)
	}
	return t.Kind + ":" + t.Ref
}

// URI is the repository's URI.
func (r Repository) URI() string { return RepositoryURI(r.ID) }

func (n NewSource) Check() (NewSource, error) {
	label, err := Line("label", n.Label, MaxName, false)
	if err != nil {
		return n, err
	}
	n.Label = label
	switch n.Kind {
	case KindRepository:
		if n.Repository == nil || n.Facet != "" || n.Path != "" || n.URI != "" {
			return n, fmt.Errorf("a repository source names a repository, and only that: %w", api.ErrInvalid)
		}
	case KindFolder:
		if n.Facet == "" || n.Repository != nil || n.URI != "" {
			return n, fmt.Errorf("a folder source names a facet and a path, and only those: %w", api.ErrInvalid)
		}
		if !FacetName.MatchString(n.Facet) || len(n.Facet) > 200 {
			return n, fmt.Errorf("a folder's facet %q is not a facet's name: %w", n.Facet, api.ErrInvalid)
		}
		if !strings.HasPrefix(n.Path, "/") || path.Clean(n.Path) != n.Path || strings.ContainsRune(n.Path, 0) || len(n.Path) > MaxPath {
			return n, fmt.Errorf("a folder's path is absolute and clean, such as /srv/assets: %w", api.ErrInvalid)
		}
	case KindDocument:
		if n.Repository != nil || n.Facet != "" || n.Path != "" {
			return n, fmt.Errorf("a document source names an entity's URI, and only that: %w", api.ErrInvalid)
		}
		if _, _, err := entities.ParseURI(n.URI); err != nil {
			return n, err
		}
	default:
		return n, fmt.Errorf("a source is a repository, a folder or a document, not %q: %w", n.Kind, api.ErrInvalid)
	}
	return n, nil
}

func CheckCategory(c string) error {
	if !slices.Contains(Categories, c) {
		return fmt.Errorf("no such category as %q: %w", c, api.ErrInvalid)
	}
	return nil
}

func CheckPeople(people []string) ([]string, error) {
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

// RepositoryURI is a repository's resource and entity URI.
func RepositoryURI(id [16]byte) string { return RepositoryScheme + "://" + ids.Hex(id) }

// ChangeURI is a change request's entity URI.
func ChangeURI(id [16]byte) string { return ChangeScheme + "://" + ids.Hex(id) }

// line checks one line of text: trimmed, UTF-8, not empty when required,
// at most limit characters.
func Line(what, s string, limit int, required bool) (string, error) {
	s = strings.TrimSpace(s)
	switch {
	case !utf8.ValidString(s):
		return "", fmt.Errorf("the %s is not UTF-8: %w", what, api.ErrInvalid)
	case required && s == "":
		return "", fmt.Errorf("the %s is empty: %w", what, api.ErrInvalid)
	case utf8.RuneCountInString(s) > limit:
		return "", fmt.Errorf("the %s is longer than %d characters: %w", what, limit, api.ErrInvalid)
	case strings.ContainsAny(s, "\r\n"):
		return "", fmt.Errorf("the %s is one line: %w", what, api.ErrInvalid)
	}
	return s, nil
}

// text checks Markdown text.
func Text(what, s string) (string, error) {
	if !utf8.ValidString(s) || len(s) > MaxText {
		return "", fmt.Errorf("the %s is UTF-8 of at most %d bytes: %w", what, MaxText, api.ErrInvalid)
	}
	return strings.TrimSpace(s), nil
}

// FacetName is a Sparrow facet name: dot-separated parts of lowercase
// letters, digits, - and _.
var FacetName = regexp.MustCompile(`^[a-z][a-z0-9_-]*(\.[a-z0-9][a-z0-9_-]*)*$`)
