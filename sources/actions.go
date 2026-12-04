package sources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/dyn"
	"github.com/aiviarium/rookery/platform/internal/ids"
)

// ---- statuses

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

// name is a status's or action's name in its namespace.
var name = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)

// PostStatus sets a namespace's status of a name on a target, replacing
// the one it had.
func (s *Sources) PostStatus(ctx context.Context, st Status) (Status, error) {
	t, err := s.CheckTarget(ctx, st.Target)
	if err != nil {
		return st, err
	}
	st.Target = t
	switch {
	case !name.MatchString(st.Name):
		return st, fmt.Errorf("a status's name is lowercase letters, digits, ., - and _: %w", api.ErrInvalid)
	case !slices.Contains(StatusStates, st.State):
		return st, fmt.Errorf("no such state as %q: %w", st.State, api.ErrInvalid)
	}
	if st.Summary, err = line("summary", st.Summary, MaxTitle, true); err != nil {
		return st, err
	}
	if st.DetailsURL, err = line("details link", st.DetailsURL, MaxLocator, false); err != nil {
		return st, err
	}
	if len(st.Log) > MaxLog {
		// The end of a log says why it failed.
		st.Log = st.Log[len(st.Log)-MaxLog:]
	}
	data, err := jsonOf(st.Data)
	if err != nil {
		return st, err
	}
	err = dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var before *string
		err := tx.QueryRow(ctx, `SELECT state FROM rookery.source_statuses WHERE repository = $1 AND target_key = $2 AND namespace = $3 AND name = $4`,
			t.Repository, t.key(), st.Namespace, st.Name).Scan(&before)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO rookery.source_statuses (repository, target_key, kind, ref, change, namespace, name, state,
			summary, details_url, log, data, by) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::jsonb, $13)
			ON CONFLICT (repository, target_key, namespace, name) DO UPDATE SET state = EXCLUDED.state, summary = EXCLUDED.summary,
			  details_url = EXCLUDED.details_url, log = EXCLUDED.log, data = EXCLUDED.data, by = EXCLUDED.by, at = now()
			RETURNING at`, t.Repository, t.key(), t.Kind, nullable(t.Ref), t.Change, st.Namespace, st.Name, st.State, st.Summary,
			nullable(st.DetailsURL), nullable(st.Log), data, st.By).Scan(&st.At); err != nil {
			return err
		}
		// The timeline tells of a status that moved, not of each repeat.
		if before != nil && *before == st.State {
			return nil
		}
		_, err = s.record(ctx, tx, Event{Target: t, Kind: "rookery.status", Namespace: st.Namespace, Actor: st.By,
			Summary: st.Namespace + "/" + st.Name + ": " + st.State + ", " + st.Summary, Link: st.DetailsURL,
			Data: api.Values{"name": st.Name, "state": st.State}})
		return err
	})
	return st, err
}

// Statuses are the statuses on a target, by namespace and name.
func (s *Sources) Statuses(ctx context.Context, t Target) ([]Status, error) {
	t, err := s.CheckTarget(ctx, t)
	if err != nil {
		return nil, err
	}
	rows, err := s.q(ctx).Query(ctx, `SELECT namespace, name, state, summary, details_url, log, data, by, at FROM rookery.source_statuses
		WHERE repository = $1 AND target_key = $2 ORDER BY namespace, name`, t.Repository, t.key())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Status{}
	for rows.Next() {
		st := Status{Target: t}
		var details, log *string
		var data []byte
		if err := rows.Scan(&st.Namespace, &st.Name, &st.State, &st.Summary, &details, &log, &data, &st.By, &st.At); err != nil {
			return nil, err
		}
		st.DetailsURL, st.Log = deref(details), deref(log)
		if st.Data, err = valueOf(data); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// ---- actions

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

// DeclareAction offers an action, or replaces the namespace's of the same
// id.
func (s *Sources) DeclareAction(ctx context.Context, a Action) (Action, error) {
	if !name.MatchString(a.ID) {
		return a, fmt.Errorf("an action's id is lowercase letters, digits, ., - and _: %w", api.ErrInvalid)
	}
	var err error
	if a.Label, err = line("label", a.Label, 100, true); err != nil {
		return a, err
	}
	if a.Help, err = line("help", a.Help, MaxTitle, false); err != nil {
		return a, err
	}
	if a.Confirm, err = line("confirmation", a.Confirm, MaxTitle, false); err != nil {
		return a, err
	}
	if a.Group, err = line("group", a.Group, 100, false); err != nil {
		return a, err
	}
	if len(a.AppliesTo) == 0 {
		return a, fmt.Errorf("an action applies to something: %w", api.ErrInvalid)
	}
	for _, k := range a.AppliesTo {
		if !slices.Contains(TargetKinds, k) {
			return a, fmt.Errorf("no such kind of target as %q: %w", k, api.ErrInvalid)
		}
	}
	for _, c := range a.Categories {
		if err := checkCategory(c); err != nil {
			return a, err
		}
	}
	if len(a.Form) > MaxFields {
		return a, fmt.Errorf("a form has at most %d fields: %w", MaxFields, api.ErrInvalid)
	}
	seen := map[string]bool{}
	for n := range a.Form {
		f := &a.Form[n]
		switch {
		case !name.MatchString(f.Name) || seen[f.Name]:
			return a, fmt.Errorf("the form's field %q is not a unique lowercase name: %w", f.Name, api.ErrInvalid)
		case !slices.Contains(FieldKinds, f.Kind):
			return a, fmt.Errorf("no such kind of field as %q: %w", f.Kind, api.ErrInvalid)
		case f.Kind == "choice" && len(f.Choices) == 0:
			return a, fmt.Errorf("the choice field %s has no choices: %w", f.Name, api.ErrInvalid)
		}
		seen[f.Name] = true
		if f.Label, err = line("field's label", f.Label, 100, true); err != nil {
			return a, err
		}
		f.Def = nil
		if f.Default != nil {
			b, err := dyn.Marshal(f.Default)
			if err != nil {
				return a, err
			}
			f.Def = b
		}
	}
	form, err := json.Marshal(a.Form)
	if err != nil {
		return a, err
	}
	repos := a.Repositories
	if repos == nil {
		repos = [][16]byte{}
	}
	_, err = s.q(ctx).Exec(ctx, `INSERT INTO rookery.source_actions (namespace, id, label, help, applies_to, repositories, categories,
		abilities, form, confirm, grp) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10, $11)
		ON CONFLICT (namespace, id) DO UPDATE SET label = EXCLUDED.label, help = EXCLUDED.help, applies_to = EXCLUDED.applies_to,
		  repositories = EXCLUDED.repositories, categories = EXCLUDED.categories, abilities = EXCLUDED.abilities, form = EXCLUDED.form,
		  confirm = EXCLUDED.confirm, grp = EXCLUDED.grp, updated_at = now()`,
		a.Namespace, a.ID, a.Label, nullable(a.Help), a.AppliesTo, repos, nonNil(a.Categories), nonNil(a.Abilities), string(form),
		nullable(a.Confirm), nullable(a.Group))
	return a, err
}

func nonNil(ss []string) []string {
	if ss == nil {
		return []string{}
	}
	return ss
}

// RemoveAction takes a namespace's action away.
func (s *Sources) RemoveAction(ctx context.Context, namespace, id string) error {
	_, err := s.q(ctx).Exec(ctx, "DELETE FROM rookery.source_actions WHERE namespace = $1 AND id = $2", namespace, id)
	return err
}

const actionColumns = "namespace, id, label, help, applies_to, repositories, categories, abilities, form, confirm, grp"

func scanAction(row pgx.Row) (Action, error) {
	var a Action
	var help, confirm, group *string
	var form []byte
	err := row.Scan(&a.Namespace, &a.ID, &a.Label, &help, &a.AppliesTo, &a.Repositories, &a.Categories, &a.Abilities, &form, &confirm, &group)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, fmt.Errorf("no such action: %w", api.ErrNotFound)
	}
	if err != nil {
		return a, err
	}
	a.Help, a.Confirm, a.Group = deref(help), deref(confirm), deref(group)
	if err := json.Unmarshal(form, &a.Form); err != nil {
		return a, err
	}
	for n := range a.Form {
		if len(a.Form[n].Def) > 0 {
			if a.Form[n].Default, err = dyn.Unmarshal(a.Form[n].Def); err != nil {
				return a, err
			}
		}
	}
	return a, nil
}

// applies reports whether an action is offered on a target, whose change
// request, if any, is in category.
func (a Action) applies(t Target, category string) bool {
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

func (s *Sources) categoryOf(ctx context.Context, t Target) (string, error) {
	if t.Kind != TargetChange {
		return "", nil
	}
	var c string
	err := s.q(ctx).QueryRow(ctx, "SELECT category FROM rookery.change_requests WHERE id = $1", *t.Change).Scan(&c)
	return c, err
}

// Actions are the actions offered on a target, by namespace and label.
func (s *Sources) Actions(ctx context.Context, t Target) ([]Action, error) {
	t, err := s.CheckTarget(ctx, t)
	if err != nil {
		return nil, err
	}
	cat, err := s.categoryOf(ctx, t)
	if err != nil {
		return nil, err
	}
	rows, err := s.q(ctx).Query(ctx, "SELECT "+actionColumns+" FROM rookery.source_actions WHERE $1 = ANY (applies_to) ORDER BY namespace, label, id", t.Kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Action{}
	for rows.Next() {
		a, err := scanAction(rows)
		if err != nil {
			return nil, err
		}
		if a.applies(t, cat) {
			out = append(out, a)
		}
	}
	return out, rows.Err()
}

// ---- runs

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

// checkInput checks a run's input against its action's form.
func checkInput(form []Field, in api.Values) error {
	for k := range in {
		if !slices.ContainsFunc(form, func(f Field) bool { return f.Name == k }) {
			return fmt.Errorf("the form has no field %q: %w", k, api.ErrInvalid)
		}
	}
	for _, f := range form {
		v, ok := in[f.Name]
		if !ok || v == nil {
			if f.Required {
				return fmt.Errorf("the field %s is required: %w", f.Label, api.ErrInvalid)
			}
			continue
		}
		var good bool
		switch f.Kind {
		case "boolean":
			_, good = v.(bool)
		case "number":
			switch v.(type) {
			case int64, uint64, float64:
				good = true
			}
		case "choice":
			str, isStr := v.(string)
			good = isStr && slices.Contains(f.Choices, str)
		default:
			_, good = v.(string)
		}
		if !good {
			return fmt.Errorf("the field %s does not take that value: %w", f.Label, api.ErrInvalid)
		}
	}
	return nil
}

// Invoke records a run of a namespace's action on a target, for the
// namespace to answer.
func (s *Sources) Invoke(ctx context.Context, namespace, action string, t Target, in api.Values, by string) (Invocation, error) {
	t, err := s.CheckTarget(ctx, t)
	if err != nil {
		return Invocation{}, err
	}
	a, err := scanAction(s.q(ctx).QueryRow(ctx, "SELECT "+actionColumns+" FROM rookery.source_actions WHERE namespace = $1 AND id = $2",
		namespace, action))
	if err != nil {
		return Invocation{}, err
	}
	cat, err := s.categoryOf(ctx, t)
	if err != nil {
		return Invocation{}, err
	}
	if !a.applies(t, cat) {
		return Invocation{}, fmt.Errorf("the action %s.%s is not offered there: %w", namespace, action, api.ErrNotFound)
	}
	if in == nil {
		in = api.Values{}
	}
	if err := checkInput(a.Form, in); err != nil {
		return Invocation{}, err
	}
	input, err := dyn.Marshal(in)
	if err != nil {
		return Invocation{}, err
	}
	id := ids.New()
	err = dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO rookery.source_invocations (id, namespace, action, repository, kind, ref, change, input, by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9)`, id, namespace, action, t.Repository, t.Kind, nullable(t.Ref), t.Change,
			string(input), by); err != nil {
			return err
		}
		if _, err := s.record(ctx, tx, Event{Target: t, Kind: "rookery.action.invoked", Namespace: namespace, Actor: by,
			Summary: a.Label, Data: api.Values{"invocation": ids.Hex(id), "action": action}}); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "SELECT pg_notify('rookery_signals', $1)", SignalInvocations)
		return err
	})
	if err != nil {
		return Invocation{}, err
	}
	return s.Invocation(ctx, id)
}

const invocationColumns = "id, namespace, action, repository, kind, ref, change, input, by, state, message, at, resolved_at"

func scanInvocation(row pgx.Row) (Invocation, error) {
	var v Invocation
	var ref, msg *string
	var input []byte
	err := row.Scan(&v.ID, &v.Namespace, &v.Action, &v.Target.Repository, &v.Target.Kind, &ref, &v.Target.Change, &input, &v.By, &v.State,
		&msg, &v.At, &v.ResolvedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, fmt.Errorf("no such run of an action: %w", api.ErrNotFound)
	}
	if err != nil {
		return v, err
	}
	v.Target.Ref, v.Message = deref(ref), deref(msg)
	x, err := dyn.Unmarshal(input)
	if err != nil {
		return v, err
	}
	v.Input, _ = x.(api.Values)
	if v.Input == nil {
		v.Input = api.Values{}
	}
	return v, nil
}

// Invocation is a run of an action.
func (s *Sources) Invocation(ctx context.Context, id [16]byte) (Invocation, error) {
	return scanInvocation(s.q(ctx).QueryRow(ctx, "SELECT "+invocationColumns+" FROM rookery.source_invocations WHERE id = $1", id))
}

// Invocations sends a namespace's pending runs, then each new one, until
// ctx ends or send fails.
func (s *Sources) Invocations(ctx context.Context, namespace string, send func(Invocation) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	wake := s.wake(ctx, SignalInvocations)
	sent := map[[16]byte]bool{}
	for {
		rows, err := s.q(ctx).Query(ctx, "SELECT "+invocationColumns+` FROM rookery.source_invocations
			WHERE namespace = $1 AND state = 'pending' ORDER BY at, id LIMIT 500`, namespace)
		if err != nil {
			return err
		}
		var list []Invocation
		for rows.Next() {
			v, err := scanInvocation(rows)
			if err != nil {
				rows.Close()
				return err
			}
			list = append(list, v)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		pending := map[[16]byte]bool{}
		for _, v := range list {
			pending[v.ID] = true
			if sent[v.ID] {
				continue
			}
			sent[v.ID] = true
			if err := send(v); err != nil {
				return err
			}
		}
		// Forget what was answered, so the set stays as small as the queue.
		for id := range sent {
			if !pending[id] {
				delete(sent, id)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
		}
	}
}

// Resolve records a namespace's answer to a run of its action. Answering
// again with the same outcome is a no-op.
func (s *Sources) Resolve(ctx context.Context, namespace string, id [16]byte, succeeded bool, message, by string) (Invocation, error) {
	message, err := line("message", message, MaxTitle, false)
	if err != nil {
		return Invocation{}, err
	}
	state := RunFailed
	if succeeded {
		state = RunSucceeded
	}
	err = dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		v, err := scanInvocation(tx.QueryRow(ctx, "SELECT "+invocationColumns+" FROM rookery.source_invocations WHERE id = $1 FOR UPDATE", id))
		if err != nil {
			return err
		}
		switch {
		case v.Namespace != namespace:
			return fmt.Errorf("no such run of an action: %w", api.ErrNotFound)
		case v.State == state:
			return nil
		case v.State != RunPending:
			return fmt.Errorf("the run was already answered: %w", api.ErrPrecondition)
		}
		if _, err := tx.Exec(ctx, "UPDATE rookery.source_invocations SET state = $2, message = $3, resolved_at = now() WHERE id = $1",
			id, state, nullable(message)); err != nil {
			return err
		}
		summary := v.Action + " " + state
		if message != "" {
			summary += ": " + message
		}
		_, err = s.record(ctx, tx, Event{Target: v.Target, Kind: "rookery.action.resolved", Namespace: namespace, Actor: by,
			Summary: summary, Data: api.Values{"invocation": ids.Hex(id), "action": v.Action, "state": state}})
		return err
	})
	if err != nil {
		return Invocation{}, err
	}
	return s.Invocation(ctx, id)
}
