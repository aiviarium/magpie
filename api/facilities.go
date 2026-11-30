package api

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/aiviarium/sparrow/go/value"
)

// More errors every implementation returns; test with errors.Is.
var (
	// ErrConflict means a condition the call named no longer holds: a
	// lease another holds, a fence or revision that moved on, a claim
	// that lapsed. The caller reads again and decides.
	ErrConflict = errors.New("conflict")
	// ErrPrecondition means the thing is not in the state the call needs,
	// such as retrying a job that has not ended.
	ErrPrecondition = errors.New("failed precondition")
	// ErrDenied means the caller may not do this.
	ErrDenied = errors.New("permission denied")
)

// Value is a value whose type is known only at run time, as the
// interfaces' Value carries it: nil, bool, int64, float64, string,
// []byte, time.Time, UUID, []any of values, or Values.
type Value = any

// Values are values by name.
type Values = map[string]any

// UUID is a UUID value inside a Value, told apart from bytes: Sparrow's
// own, so values pass between facets and the platform unchanged.
type UUID = value.UUID

// Failure is an error as data: a core status code (core 8) and what went
// wrong, such as why a job failed.
type Failure struct {
	Code    uint64
	Message string
	// Reason is a stable dotted code for programs, when there is one.
	Reason string
}

// FailureError is an error that carries a failure as it is, such as a
// job handler's error with its own code and reason.
type FailureError struct{ Failure Failure }

func (e *FailureError) Error() string { return e.Failure.Message }

// Fail returns an error with a core status code and a reason.
func Fail(code uint64, reason, message string) error {
	return &FailureError{Failure{Code: code, Reason: reason, Message: message}}
}

// Progress says how far some work is.
type Progress struct {
	Done  uint64
	Total uint64 // 0 when not known
	Note  string
}

// Actor is who a call acts for.
type Actor struct {
	// Principal is user:<sub>, node:<id>, or "local" on the local socket.
	Principal string
	// Groups are the groups the hub holds for the principal and
	// forwards with the call, such as group:admin.
	Groups []string
	// Local is set for the local socket: break-glass, root or the
	// rookery account, holding every level.
	Local bool
	// Plugin is set when a plugin's host half makes the call through the
	// extension host: the plugin's id. Principal is then the person the
	// invocation serves (user:<sub>), or "" when it serves no one, as in
	// a job or a schedule. A plugin's own names are its namespace, and
	// it reaches what the person may reach, as far as its grants allow.
	Plugin string
	// Permissions are, for a plugin, those its manifest asks for: they
	// say which of the platform's facets it may call.
	Permissions []string
}

// ForPlugin reports whether a plugin's host half acts.
func (a Actor) ForPlugin() bool { return a.Plugin != "" }

// System is the actor of Rookery's own work, such as its jobs. It holds
// every level.
var System = Actor{Principal: "node:rookery"}

// Trusted reports whether the actor holds every level whatever the
// grants say: the local socket and Rookery itself.
func (a Actor) Trusted() bool {
	return a.Plugin == "" && (a.Local || a.Principal == System.Principal)
}

// Facilities are the platform's parts that the domain, plugins and other
// callers share: jobs and leases, topics, events, notifications, stored
// values, secrets, grants on resources, the audit record, and people and
// groups.
type Facilities interface {
	Jobs() Jobs
	Leases() Leases
	Topics() Topics
	Events() Events
	Notify() Notify
	Storage() Storage
	Secrets() Secrets
	Access() Access
	Audit() Audit
	Users() Users
}

// ---- jobs

// JobState is where a job is.
type JobState string

// Job states.
const (
	JobQueued    JobState = "queued"
	JobRunning   JobState = "running"
	JobSucceeded JobState = "succeeded"
	JobFailed    JobState = "failed"
	JobCancelled JobState = "cancelled"
)

// Done reports whether the state is final.
func (s JobState) Done() bool { return s == JobSucceeded || s == JobFailed || s == JobCancelled }

// Job is a job's record.
type Job struct {
	ID              [16]byte // a UUIDv7
	Kind            string
	Subject         string // a resource URI, or ""
	State           JobState
	Params          Values
	Result          Value
	Failure         *Failure
	Progress        *Progress
	Attempt         int // the current or last attempt, from 1; 0 before the first
	MaxAttempts     int
	CancelRequested bool
	LogSize         uint64 // the seq of its last log item
	CreatedAt       time.Time
	CreatedBy       string // a principal
	RunAt           *time.Time
	StartedAt       *time.Time
	FinishedAt      *time.Time
	Parent          *[16]byte
}

// NewJob is a job to enqueue.
type NewJob struct {
	Kind    string
	Subject string
	Params  Values
	// IdempotencyKey, if set, makes enqueueing again with the same kind
	// and key return the first job.
	IdempotencyKey string
	// RunAt delays the job; zero runs it at once.
	RunAt time.Time
	// MaxAttempts is how many attempts it gets: 0 takes the handler's,
	// or 1 when no handler in this process runs the kind.
	MaxAttempts int
	CreatedBy   string
	Parent      *[16]byte
}

// JobQuery selects jobs, newest first. Zero fields select everything.
type JobQuery struct {
	Kinds     []string
	Subject   string
	States    []JobState
	CreatedBy string
	Parent    *[16]byte
	Limit     int    // 0 is the implementation's default (50); at most 500
	After     string // from JobPage.Next
}

// JobPage is a page of jobs.
type JobPage struct {
	Jobs []Job
	Next string // "" on the last page
}

// Log levels.
const (
	LogDebug = "debug"
	LogInfo  = "info"
	LogWarn  = "warn"
	LogError = "error"
)

// LogLine is a line a job writes.
type LogLine struct {
	Level  string // debug, info, warn or error
	Text   string
	Fields Values
}

// LogItem is a line of a job's log, as kept.
type LogItem struct {
	Seq     uint64 // from 1
	At      time.Time
	Attempt int
	LogLine
}

// JobHandler runs the jobs of one kind inside this process.
type JobHandler interface {
	// Run runs one attempt. Its result is the job's result; an error
	// fails the attempt, and it runs again after a wait while attempts
	// are left. An error that wraps a *Failure keeps its code. ctx ends
	// when the job is cancelled or this process stops leading.
	Run(ctx context.Context, run JobRun) (Value, error)
}

// JobHandlerFunc is a JobHandler.
type JobHandlerFunc func(ctx context.Context, run JobRun) (Value, error)

// Run implements JobHandler.
func (f JobHandlerFunc) Run(ctx context.Context, run JobRun) (Value, error) { return f(ctx, run) }

// HandlerOptions say how the jobs of a kind run.
type HandlerOptions struct {
	// MaxAttempts is how many attempts a job gets (default 3).
	MaxAttempts int
	// Once marks work that is not safe to repeat, such as an apply: its
	// jobs get one attempt, and one that a stopped server left running
	// fails as interrupted for a person to retry.
	Once bool
}

// JobRun is one attempt of a job, as its handler sees it.
type JobRun interface {
	Job() Job
	// Log writes lines to the job's log.
	Log(ctx context.Context, lines ...LogLine) error
	// Progress says how far the job is.
	Progress(ctx context.Context, p Progress) error
}

// Claimed is a job the worker took.
type Claimed struct {
	Job        Job
	Fence      uint64
	LeaseUntil time.Time
}

// Reported is what a worker learns when it renews its claim.
type Reported struct {
	LeaseUntil      time.Time
	CancelRequested bool
}

// Jobs are jobs and the handlers in this process that run them.
type Jobs interface {
	Enqueue(ctx context.Context, j NewJob) (Job, error)
	Get(ctx context.Context, id [16]byte) (Job, error)
	List(ctx context.Context, q JobQuery) (JobPage, error)
	// Cancel ends a queued job at once and asks a running one to stop.
	Cancel(ctx context.Context, id [16]byte) (Job, error)
	// Retry enqueues a failed or cancelled job again with the same
	// parameters, as a new job whose parent is the old one; ErrPrecondition
	// for a job that has not ended so.
	Retry(ctx context.Context, id [16]byte, by string) (Job, error)
	// Log returns log items after a seq, at most limit (0: 1000).
	Log(ctx context.Context, id [16]byte, after uint64, limit int) ([]LogItem, error)
	// Changed receives a value, coalesced, after the job changes: its
	// state, its log or its progress, until ctx ends.
	Changed(ctx context.Context, id [16]byte) <-chan struct{}

	// Handle registers the handler of a kind in this process, replacing
	// one before. Work runs it.
	Handle(kind string, h JobHandler, o HandlerOptions)
	// Unhandle removes the handler of a kind. Its queued jobs wait.
	Unhandle(kind string)
	// FailQueued fails every queued job whose kind starts with kindPrefix,
	// such as a plugin's on uninstall, and answers how many.
	FailQueued(ctx context.Context, kindPrefix string, why Failure) (int, error)
	// Handles reports whether a handler in this process runs a kind.
	Handles(kind string) bool
	// Work claims and runs the jobs of the registered kinds until ctx
	// ends. Only the leader works: it first ends what a stopped leader
	// left running.
	Work(ctx context.Context) error
}

// ---- leases

// FencedLease is a held lease. The fence goes up each time it changes
// hands.
type FencedLease struct {
	Name      string
	Holder    string
	Fence     uint64
	ExpiresAt time.Time
}

// Leases are fenced locks for one worker at a time.
type Leases interface {
	// Acquire takes a lease that is free, lapsed or the holder's already
	// (which keeps its fence); ErrConflict while another holds it.
	Acquire(ctx context.Context, name, holder string, ttl time.Duration) (FencedLease, error)
	// Renew extends a lease the holder has at that fence; ErrConflict
	// once it lapsed or changed hands.
	Renew(ctx context.Context, name, holder string, fence uint64, ttl time.Duration) (FencedLease, error)
	// Release gives a lease up; releasing one not held is no error.
	Release(ctx context.Context, name, holder string, fence uint64) error
	// Inspect returns the lease, or nil when it is free.
	Inspect(ctx context.Context, name string) (*FencedLease, error)
}

// ---- topics

// TopicMessage is a message delivered to a subscription.
type TopicMessage struct {
	Seq         uint64
	PublishedAt time.Time
	PublishedBy string
	Attempt     int // how often it was delivered, from 1
	Payload     Value
}

// SubscriptionInfo is a subscription of a topic.
type SubscriptionInfo struct {
	Name        string
	Acked       uint64
	Lag         uint64
	DeadLetters uint64
}

// TopicInfo is a topic and its subscriptions.
type TopicInfo struct {
	Topic         string
	Head          uint64
	Subscriptions []SubscriptionInfo
}

// DeadLetter is a message a subscription gave up on.
type DeadLetter struct {
	Subscription string
	Seq          uint64
	Payload      Value
	Failure      Failure
	Attempts     int
	At           time.Time
}

// DeadLetterQuery selects dead letters.
type DeadLetterQuery struct {
	Topic        string
	Subscription string // "" for every subscription
	After        uint64
	Limit        int
}

// MaxDeliveries is how often a message is delivered to a subscription
// before it becomes a dead letter.
const MaxDeliveries = 10

// Topics are durable topics. Each subscription gets the messages after
// its cursor in order, one at a time: an ack moves the cursor on, a nack
// delivers the message again later, and after MaxDeliveries it becomes a
// dead letter and the cursor moves past it.
type Topics interface {
	// Publish appends messages in order and answers the seqs of the
	// first and the last.
	Publish(ctx context.Context, topic, by string, payloads []Value) (first, last uint64, err error)
	// Subscribe makes a subscription unless it exists: at the topic's
	// first kept message with fromStart, else after its newest.
	Subscribe(ctx context.Context, topic, subscription string, fromStart bool) error
	// Next is the message a subscription gets now, or nil; with a
	// message waiting for a retry, retryAt says when.
	Next(ctx context.Context, topic, subscription string) (msg *TopicMessage, retryAt time.Time, err error)
	// Ack is done with the message Next gave; ErrNotFound for another.
	Ack(ctx context.Context, topic, subscription string, seq uint64) error
	// Nack delivers it again after retryAfter (0: a wait that doubles
	// per delivery), or makes it a dead letter; dead says which.
	Nack(ctx context.Context, topic, subscription string, seq uint64, why Failure, retryAfter time.Duration) (dead bool, err error)
	Inspect(ctx context.Context, topic string) (TopicInfo, error)
	DeadLetters(ctx context.Context, q DeadLetterQuery) ([]DeadLetter, error)
	// Retry delivers a dead letter to its subscription again, before
	// newer messages.
	Retry(ctx context.Context, topic, subscription string, seq uint64) error
	// Discard throws a dead letter away; one not there is no error.
	Discard(ctx context.Context, topic, subscription string, seq uint64) error
	// Changed receives a value, coalesced, after something changes on a
	// topic, until ctx ends.
	Changed(ctx context.Context, topic string) <-chan struct{}
}

// ---- events

// Audience is who may receive an event. Zero is everyone.
type Audience struct {
	Principals []string // only these, when set
	Space      string   // only those who may view this space (space://<hex>), when set
}

// Event is an event, delivered at most once.
type Event struct {
	Name     string
	At       time.Time
	Source   string // the principal that sent it
	Payload  Value
	Audience Audience
}

// Events are delivered at most once to whoever listens now, in this
// process. Nothing is kept: use Topics when delivery matters.
type Events interface {
	// Publish sends an event and answers how many subscribers it reached
	// and how many were too far behind to take it.
	Publish(ctx context.Context, e Event) (delivered, dropped int)
	// Subscribe returns events whose names match (a name, or a prefix
	// ending in *) and whose audience includes the actor, until ctx ends.
	Subscribe(ctx context.Context, who Actor, names []string) <-chan Event
}

// ---- notify

// NotifyAction is an answer a notification offers.
type NotifyAction struct {
	ID    string
	Label string
}

// Notification is a notification in a person's inbox.
type Notification struct {
	ID        [16]byte
	To        string // the person's principal
	Kind      string
	Title     string
	Body      string
	Link      string
	Data      Values
	Actions   []NotifyAction
	From      string
	CreatedAt time.Time
	ReadAt    *time.Time
	Answer    string
}

// NotifyQuery selects a person's notifications, newest first.
type NotifyQuery struct {
	UnreadOnly bool
	Limit      int
	After      string
}

// NotificationPage is a page of notifications.
type NotificationPage struct {
	Notifications []Notification
	Unread        uint64
	Next          string
}

// NotifyPreference is how a person takes a kind of notification.
type NotifyPreference struct {
	Kind   string
	Muted  bool
	Native bool
}

// Notify is an inbox per person, by principal.
type Notify interface {
	// Send puts a notification in a person's inbox; nil when they muted
	// its kind. ErrNotFound for a person Rookery does not know.
	Send(ctx context.Context, n Notification) (*Notification, error)
	List(ctx context.Context, person string, q NotifyQuery) (NotificationPage, error)
	// MarkRead marks some notifications read, or all with no ids, and
	// answers how many changed.
	MarkRead(ctx context.Context, person string, ids [][16]byte) (int, error)
	// Answer gives one of a notification's answers, once: ErrInvalid for
	// one it does not offer, ErrPrecondition once answered.
	Answer(ctx context.Context, person string, id [16]byte, action string) (Notification, error)
	SetPreference(ctx context.Context, person string, p NotifyPreference) error
	Preferences(ctx context.Context, person string) ([]NotifyPreference, error)
	// Watch returns the person's new notifications as they come, until
	// ctx ends.
	Watch(ctx context.Context, person string) <-chan Notification
}

// ---- storage

// StorageScope is whose a stored value is.
type StorageScope string

// Storage scopes.
const (
	StorageGlobal StorageScope = "global"
	StorageSpace  StorageScope = "space"
	StorageUser   StorageScope = "user"
)

// StorageKey names a stored value.
type StorageKey struct {
	Namespace string
	Scope     StorageScope
	Owner     string // the space's id in hex for space, the person's principal for user; "" for global
	Key       string
}

// Entry is a stored value.
type Entry struct {
	Key       string
	Value     Value
	Revision  uint64
	UpdatedAt time.Time
}

// StorageList selects stored values by prefix, in key order.
type StorageList struct {
	Namespace string
	Scope     StorageScope
	Owner     string
	Prefix    string
	After     string
	Limit     int // 0: 100, at most 1000
}

// Storage is values by key with revisions.
type Storage interface {
	// Get returns the entry, or nil.
	Get(ctx context.Context, k StorageKey) (*Entry, error)
	// Set stores a value and answers its new revision. With ifRevision,
	// only while the key is at that revision (0: not there); else
	// ErrConflict.
	Set(ctx context.Context, k StorageKey, v Value, ifRevision *uint64) (uint64, error)
	// Delete removes a value and answers whether there was one;
	// ErrConflict when ifRevision does not hold.
	Delete(ctx context.Context, k StorageKey, ifRevision *uint64) (bool, error)
	List(ctx context.Context, l StorageList) (entries []Entry, next string, err error)
}

// ---- secrets

// RookeryNamespace holds Rookery's own secrets and stored values. The
// rookery.secrets facet refuses it to every caller: Rookery's code reaches
// its secrets through Secrets alone.
const RookeryNamespace = "rookery"

// MaxSecret is the largest secret.
const MaxSecret = 64 << 10

// SecretKey names a secret: its namespace (a plugin's id, or rookery for
// Rookery's own), its name, and its owner: "" for the namespace's own
// secret, a person's principal for theirs.
type SecretKey struct {
	Namespace string
	Name      string
	Owner     string
}

// Global reports whether the secret is the namespace's own.
func (k SecretKey) Global() bool { return k.Owner == "" }

// SecretInfo is a secret without its value.
type SecretInfo struct {
	Key       SecretKey
	UpdatedAt time.Time
	UpdatedBy string
}

// SecretQuery selects secrets. Zero fields select everything.
type SecretQuery struct {
	Namespace string
	// Owners are the owners to list: "" for the namespaces' own, a
	// principal for a person's. Nil lists every owner.
	Owners []string
}

// Secrets are values sealed at rest under a key Rookery holds outside the
// database (AES-256-GCM, naming the key by its id). Values come back only
// from Get; List names them. Who may reach which is the caller's to decide.
type Secrets interface {
	// Set stores a secret, new or changed; by is who set it.
	Set(ctx context.Context, k SecretKey, value []byte, by string) error
	// Get opens a secret; ErrNotFound when there is none.
	Get(ctx context.Context, k SecretKey) ([]byte, error)
	// List names secrets by namespace, name and owner.
	List(ctx context.Context, q SecretQuery) ([]SecretInfo, error)
	// Delete removes a secret and answers whether there was one.
	Delete(ctx context.Context, k SecretKey) (bool, error)
	// Rename gives a secret another name in its namespace and owner;
	// ErrExists when that name is taken, ErrNotFound when k is not there.
	Rename(ctx context.Context, k SecretKey, name, by string) error
}

// ---- access

// Level is a level on a resource. Each includes the ones before it.
type Level int

// Levels.
const (
	LevelNone Level = iota
	LevelView
	LevelUse
	LevelManage
)

// ParseLevel reads view, use or manage.
func ParseLevel(s string) (Level, bool) {
	switch s {
	case "view":
		return LevelView, true
	case "use":
		return LevelUse, true
	case "manage":
		return LevelManage, true
	}
	return LevelNone, false
}

func (l Level) String() string {
	switch l {
	case LevelView:
		return "view"
	case LevelUse:
		return "use"
	case LevelManage:
		return "manage"
	}
	return "none"
}

// ResourceGrant is a level a principal holds on a resource.
type ResourceGrant struct {
	Resource  string
	Principal string // user:…, group:…, node:… or * for everyone signed in
	Level     Level
	CreatedAt time.Time
	CreatedBy string
}

// ResourceGrants are who holds what on a resource.
type ResourceGrants struct {
	Owner     string
	Grants    []ResourceGrant
	Inherited []ResourceGrant // from the resources it is in
}

// Access is grants on resources, with owners and inheritance. A
// principal's level on a resource is the highest of the grants to it, to
// its groups and to * on the resource or one it is in, and manage for
// the owner of either; administrators hold manage everywhere.
type Access interface {
	// Grant gives a principal a level on a resource, replacing the one it
	// held there.
	Grant(ctx context.Context, g ResourceGrant) (ResourceGrant, error)
	// Revoke takes a grant away; ErrNotFound when there was none.
	Revoke(ctx context.Context, resource, principal string) error
	Grants(ctx context.Context, resource string) (ResourceGrants, error)
	// Level is the level a principal holds on a resource.
	Level(ctx context.Context, principal, resource string) (Level, error)
	// Filter returns those of resources the principal holds at least
	// level on, in their order.
	Filter(ctx context.Context, principal string, resources []string, level Level) ([]string, error)
	// SetOwner makes a principal the owner of a resource ("" clears it).
	SetOwner(ctx context.Context, resource, principal string) error
	// SetParent puts a resource in another, whose grants it inherits
	// ("" takes it out).
	SetParent(ctx context.Context, resource, parent string) error
	// Forget removes a resource's grants, owner and parent, as when it is
	// removed.
	Forget(ctx context.Context, resource string) error
}

// ---- audit

// AuditEntry is one thing done.
type AuditEntry struct {
	Seq     uint64
	At      time.Time
	Actor   string
	Via     string // the node it came through, when not the actor
	Action  string
	Subject string
	Details Values
	Outcome *Failure // nil: it succeeded
}

// AuditQuery selects entries, newest first.
type AuditQuery struct {
	Actor      string
	Actions    []string // names, or prefixes ending in *
	Subject    string
	Since      time.Time
	Until      time.Time
	FailedOnly bool
	Limit      int
	After      string
}

// AuditPage is a page of entries.
type AuditPage struct {
	Entries []AuditEntry
	Next    string
}

// Audit is the record of what was done. Entries are never changed.
type Audit interface {
	Record(ctx context.Context, e AuditEntry) (uint64, error)
	List(ctx context.Context, q AuditQuery) (AuditPage, error)
	// Since returns entries after a seq, oldest first, at most limit.
	Since(ctx context.Context, after uint64, actions []string, limit int) ([]AuditEntry, error)
	// Head is the seq of the newest entry.
	Head(ctx context.Context) (uint64, error)
	// Changed receives a value, coalesced, after an entry is recorded.
	Changed(ctx context.Context) <-chan struct{}
}

// ---- users

// User is a person, or a service account, as Rookery knows them.
type User struct {
	ID        [16]byte
	Principal string
	Name      string
	// Login is how they sign in at the identity provider, such as
	// ada@example.com; empty until the provider said.
	Login      string
	Email      string
	Disabled   bool
	Groups     [][16]byte
	CreatedAt  time.Time
	LastSeenAt *time.Time
	// Handle is what @mentions call them, lowercase and unique; empty
	// until they or their login give one.
	Handle   string
	Pronouns string
	// Avatar is the blob of their picture, nil without one.
	Avatar *[16]byte
}

// ProfileChange is what a person changes about themselves; nil fields
// stay, and empty ones take the value away.
type ProfileChange struct {
	Handle, Pronouns *string
	// Avatar is a blob for their picture; the zero id takes it away.
	Avatar *[16]byte
}

// Profile is what the identity provider says about a person.
type Profile struct {
	Name  string
	Login string
	Email string
}

// Group is a group of people that grants can name.
type Group struct {
	ID          [16]byte
	Principal   string // group:<name>
	Name        string
	Description string
	Builtin     bool
	Members     int
}

// AdminsGroup is the built-in group whose members hold manage on the
// installation.
const AdminsGroup = "admins"

// AdminGroup is the identity provider's group of administrators, which
// the hub forwards with a call (Actor.Groups).
const AdminGroup = "group:admin"

// IsAdmin is the one rule for who administers Rookery: a person in the
// identity provider's admin group, or in the built-in admins group, which
// serves installations without one and the first person seen. A plugin's
// call never is, even for an administrator.
func IsAdmin(ctx context.Context, users Users, a Actor) (bool, error) {
	if a.Plugin != "" {
		return false, nil
	}
	if slices.Contains(a.Groups, AdminGroup) {
		return true, nil
	}
	return users.IsAdmin(ctx, a.Principal)
}

// GuestOf reads a federated guest's principal, peer:<hub>/user:<sub>:
// someone a peer hub vouches for, who is not one of this server's people.
// A guest has no record and no personal settings, and reaches what grants
// to that principal give.
func GuestOf(principal string) (hub, sub string, ok bool) {
	rest, ok := strings.CutPrefix(principal, "peer:")
	if !ok {
		return "", "", false
	}
	hub, user, ok := strings.Cut(rest, "/")
	if !ok || hub == "" {
		return "", "", false
	}
	sub, ok = strings.CutPrefix(user, "user:")
	if !ok || sub == "" || strings.Contains(sub, "/") {
		return "", "", false
	}
	return hub, sub, true
}

// UserQuery selects people, by name.
type UserQuery struct {
	IncludeDisabled bool
	Limit           int
	After           string
}

// UserPage is a page of people.
type UserPage struct {
	Users []User
	Next  string
}

// Users are the people who call Rookery, and its groups.
type Users interface {
	// Seen records a call from a person: it makes their row on the first
	// one and keeps when they were last seen. While admins has no member,
	// the first person seen joins it.
	Seen(ctx context.Context, principal string) (User, error)
	// Record keeps what the identity provider says about a person: their
	// row is made when it is missing (someone invited who has not signed
	// in yet), and empty fields of p leave theirs as they are.
	Record(ctx context.Context, principal string, p Profile) (User, error)
	Get(ctx context.Context, id [16]byte) (User, error)
	GetByPrincipal(ctx context.Context, principal string) (User, error)
	List(ctx context.Context, q UserQuery) (UserPage, error)
	// Search finds people by words in their handle, name or email
	// address: handles that start with the text first, then names.
	Search(ctx context.Context, text string, limit int) ([]User, error)
	// SetProfile changes a person's own handle or pronouns; ErrExists for
	// a handle someone else has, ErrInvalid for a malformed one.
	SetProfile(ctx context.Context, id [16]byte, ch ProfileChange) (User, error)
	// SetDisabled stops a person, or lets them in again; ErrPrecondition
	// for the last administrator who is not disabled.
	SetDisabled(ctx context.Context, id [16]byte, disabled bool) (User, error)
	// IsAvatar reports whether a blob is someone's picture, which
	// everyone on the server may see.
	IsAvatar(ctx context.Context, blob [16]byte) (bool, error)
	// IsAdmin reports whether a principal is a member of admins.
	IsAdmin(ctx context.Context, principal string) (bool, error)
	// PrincipalsOf is the principals a principal acts as: itself, its
	// groups and *.
	PrincipalsOf(ctx context.Context, principal string) ([]string, error)

	Groups(ctx context.Context) ([]Group, error)
	CreateGroup(ctx context.Context, name, description string) (Group, error)
	// DeleteGroup removes a group and the grants that name it;
	// ErrPrecondition for a built-in group.
	DeleteGroup(ctx context.Context, id [16]byte) error
	AddMember(ctx context.Context, group, user [16]byte) error
	// RemoveMember takes a person out of a group; ErrPrecondition for the
	// last administrator.
	RemoveMember(ctx context.Context, group, user [16]byte) error
	Members(ctx context.Context, group [16]byte) ([]User, error)
}

// ---- the identity provider

// AccountState is where an account at the identity provider is.
type AccountState string

// The states of an account.
const (
	// AccountActive may sign in.
	AccountActive AccountState = "active"
	// AccountInactive was deactivated.
	AccountInactive AccountState = "inactive"
	// AccountInitial was invited and has not set up a password yet.
	AccountInitial AccountState = "initial"
	// AccountLocked was locked by too many wrong passwords.
	AccountLocked AccountState = "locked"
)

// Account is a person or a service account at the identity provider.
type Account struct {
	// Subject is the subject of their tokens: they are user:<Subject>.
	Subject string
	Name    string
	Login   string
	Email   string
	State   AccountState
	// Machine is a service account, not a person.
	Machine bool
}

// Invite is a person to add at the identity provider.
type Invite struct {
	Email string
	Name  string
	// Mail has the provider email the invitation, which needs mail set
	// up there; without it the answer holds a link to pass on.
	Mail bool
}

// Invited is a person just added.
type Invited struct {
	Account Account
	// Link sets the account up, once; empty when it was mailed.
	Link string
}

// IdentityProvider manages the accounts of the provider people sign in
// with. Rookery's groups and grants stay Rookery's: this is only who
// exists there. Zitadel's is the one implementation; with another OIDC
// provider there is none. Errors wrap ErrNotFound, ErrExists, ErrInvalid
// or ErrPrecondition where they apply.
type IdentityProvider interface {
	// Name names the provider, such as Zitadel.
	Name() string
	// Accounts lists the accounts, those who never signed in too, a page
	// at a time; next is "" on the last page.
	Accounts(ctx context.Context, limit int, after string) (accounts []Account, next string, err error)
	Account(ctx context.Context, subject string) (Account, error)
	Invite(ctx context.Context, in Invite) (Invited, error)
	// SetActive deactivates an account, or reactivates it.
	SetActive(ctx context.Context, subject string, active bool) (Account, error)
	Remove(ctx context.Context, subject string) error
	// ResetPassword starts a password reset: the provider mails a link
	// when mail is true, else it returns one to pass on.
	ResetPassword(ctx context.Context, subject string, mail bool) (link string, err error)
}
