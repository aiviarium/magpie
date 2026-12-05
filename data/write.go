package data

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/filter"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/dyn"
	"github.com/aiviarium/rookery/platform/internal/ids"
	"github.com/aiviarium/rookery/platform/jobs"
)

// FieldOp is a change to one field that needs no old value from the
// caller.
type FieldOp struct {
	Field string
	Op    string // increment, append, removeValue, unset
	Value api.Value
}

// Insert is a row to insert.
type Insert struct {
	Collection Ref
	Space      *[16]byte
	Values     api.Values
}

// Update changes fields of a row.
type Update struct {
	Collection Ref
	ID         [16]byte
	Patch      api.Values
	Ops        []FieldOp
	IfRev      *uint64
}

// Upsert inserts a row or updates the one whose On fields match.
type Upsert struct {
	Collection Ref
	Space      *[16]byte
	On         []string
	Values     api.Values
}

// Delete deletes a row: to the trash, or for good with Purge.
type Delete struct {
	Collection Ref
	ID         [16]byte
	Purge      bool
	IfRev      *uint64
}

// Restore takes a row out of the trash.
type Restore struct {
	Collection Ref
	ID         [16]byte
}

// Publish is a topic message a batch publishes when it commits. The
// caller checks that the topic is the actor's.
type Publish struct {
	Topic   string
	Payload api.Value
}

// Enqueue is a job a batch enqueues when it commits. The caller checks
// that the kind is the actor's.
type Enqueue struct {
	Kind    string
	Params  api.Values
	Subject string
}

// Op is one write of a batch: exactly one field is set.
type Op struct {
	Insert  *Insert
	Update  *Update
	Upsert  *Upsert
	Delete  *Delete
	Restore *Restore
	Publish *Publish
	Enqueue *Enqueue
}

// Result is what one write gave: a row, a topic seq or a job.
type Result struct {
	Collection Ref
	Row        *Row
	Published  uint64
	Job        *[16]byte
}

// OpError is the failure of one op of a batch.
type OpError struct {
	Index int
	Err   error
}

func (e *OpError) Error() string { return fmt.Sprintf("ops[%d]: %v", e.Index, e.Err) }
func (e *OpError) Unwrap() error { return e.Err }

// Limits of writes.
const (
	MaxBatch      = 500
	MaxImport     = 500
	IdempotentFor = 24 * time.Hour
)

// change is a row write the feed records when the transaction commits.
type change struct {
	c           *Collection
	id          [16]byte
	op          string
	rev         uint64
	space, user *[16]byte
}

// wtx is a write transaction.
type wtx struct {
	d       *Data
	tx      pgx.Tx
	actor   api.Actor
	whos    map[string]who
	changes []change
}

func (t *wtx) who(ctx context.Context, ns string) (who, error) {
	if w, ok := t.whos[ns]; ok {
		return w, nil
	}
	w, err := t.d.resolve(ctx, t.actor, ns)
	if err == nil {
		t.whos[ns] = w
	}
	return w, err
}

// target is the collection a write is to, with who writes it.
func (t *wtx) target(ctx context.Context, ref Ref) (*Collection, who, error) {
	if ref.Namespace == Rookery && !t.actor.Trusted() {
		return nil, who{}, fmt.Errorf("the collections of rookery are not written through rookery.data: %w", api.ErrDenied)
	}
	c, err := t.d.Collection(ctx, ref.Namespace, ref.Name)
	if err != nil {
		return nil, who{}, err
	}
	w, err := t.who(ctx, ref.Namespace)
	if err != nil {
		return nil, who{}, err
	}
	if err := t.d.checkCollection(c, w); err != nil {
		return nil, who{}, err
	}
	return c, w, nil
}

// write runs f in a transaction, under an idempotency key when there is
// one: a repeat of the same request with the key answers as the first
// did (with the rows as they are now), another request with it is
// invalid.
func (d *Data) write(ctx context.Context, a api.Actor, key, method string, request any, f func(ctx context.Context, t *wtx) ([]Result, error)) ([]Result, error) {
	var out []Result
	err := dbtx.Begin(ctx, d.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		t := &wtx{d: d, tx: tx, actor: a, whos: map[string]who{}}
		var scope, hash string
		if key != "" {
			if len(key) > 200 {
				return fmt.Errorf("an idempotency key is at most 200 bytes: %w", api.ErrInvalid)
			}
			scope = a.Principal + "\n" + a.Plugin
			raw, err := json.Marshal(request)
			if err != nil {
				return err
			}
			h := sha256.Sum256(append([]byte(method+"\n"), raw...))
			hash = hex.EncodeToString(h[:])
			if _, err := tx.Exec(ctx, "DELETE FROM rookery.idempotency WHERE scope = $1 AND key = $2 AND expires_at < now()", scope, key); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `INSERT INTO rookery.idempotency (scope, key, request_hash, response, expires_at)
				VALUES ($1, $2, $3, 'null', now() + $4::interval) ON CONFLICT DO NOTHING`,
				scope, key, hash, fmt.Sprintf("%d seconds", int(IdempotentFor.Seconds())))
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				var was, resp string
				if err := tx.QueryRow(ctx, "SELECT request_hash, response::text FROM rookery.idempotency WHERE scope = $1 AND key = $2",
					scope, key).Scan(&was, &resp); err != nil {
					return err
				}
				if was != hash {
					return fmt.Errorf("the idempotency key %q was used for another request: %w", key, api.ErrInvalid)
				}
				out, err = d.replay(ctx, tx, resp)
				return err
			}
		}
		var err error
		if out, err = f(ctx, t); err != nil {
			return err
		}
		if err := t.flush(ctx); err != nil {
			return err
		}
		if key != "" {
			resp, err := recordOf(out)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "UPDATE rookery.idempotency SET response = $3::jsonb WHERE scope = $1 AND key = $2",
				scope, key, resp); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, writeErr(err)
	}
	return out, nil
}

type recorded struct {
	Plugin     string `json:"p,omitempty"`
	Collection string `json:"c,omitempty"`
	ID         string `json:"id,omitempty"`
	Published  uint64 `json:"seq,omitempty"`
	Job        string `json:"job,omitempty"`
}

func recordOf(rs []Result) (string, error) {
	out := make([]recorded, len(rs))
	for i, r := range rs {
		switch {
		case r.Row != nil:
			out[i] = recorded{Plugin: r.Collection.Namespace, Collection: r.Collection.Name, ID: ids.Hex(r.Row.ID)}
		case r.Job != nil:
			out[i] = recorded{Job: ids.Hex(*r.Job)}
		default:
			out[i] = recorded{Published: r.Published}
		}
	}
	b, err := json.Marshal(out)
	return string(b), err
}

// replay answers a repeated request: its rows as they are now (a row
// deleted for good since is its id alone).
func (d *Data) replay(ctx context.Context, tx pgx.Tx, resp string) ([]Result, error) {
	var rec []recorded
	if err := json.Unmarshal([]byte(resp), &rec); err != nil {
		return nil, err
	}
	out := make([]Result, len(rec))
	for i, r := range rec {
		switch {
		case r.ID != "":
			id, _ := ids.Parse(r.ID)
			ref := Ref{r.Plugin, r.Collection}
			out[i].Collection = ref
			row := Row{ID: id}
			if c, err := d.Collection(ctx, r.Plugin, r.Collection); err == nil {
				rows, err := tx.Query(ctx, "SELECT "+c.columns("")+" FROM "+c.Table+" WHERE id = $1", id)
				if err != nil {
					return nil, err
				}
				got, err := c.scan(rows)
				if err != nil {
					return nil, err
				}
				if len(got) == 1 {
					row = got[0]
				}
			}
			out[i].Row = &row
		case r.Job != "":
			id, _ := ids.Parse(r.Job)
			out[i].Job = &id
		default:
			out[i].Published = r.Published
		}
	}
	return out, nil
}

// flush records the transaction's changes on the feed. The counter's row
// lock orders the writers, so the feed's seqs commit in order.
func (t *wtx) flush(ctx context.Context) error {
	if len(t.changes) == 0 {
		return nil
	}
	var last int64
	if err := t.tx.QueryRow(ctx, "UPDATE rookery.change_counter SET seq = seq + $1 RETURNING seq", len(t.changes)).Scan(&last); err != nil {
		return err
	}
	first := last - int64(len(t.changes)) + 1
	b := &pgx.Batch{}
	for i, ch := range t.changes {
		by := t.whos[ch.c.Plugin].by()
		b.Queue(`INSERT INTO rookery.changes (seq, plugin, collection, id, op, rev, space_id, user_id, by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			first+int64(i), ch.c.Plugin, ch.c.Def.Name, ch.id, ch.op, int64(ch.rev), ch.space, ch.user, by)
	}
	return t.tx.SendBatch(ctx, b).Close()
}

func (t *wtx) record(c *Collection, op string, r *Row) {
	t.changes = append(t.changes, change{c: c, id: r.ID, op: op, rev: r.Rev, space: r.Space, user: r.User})
}

// history records what a write changed, field by field.
func (t *wtx) history(ctx context.Context, c *Collection, w who, op string, rev uint64, id [16]byte, changes map[string]any) error {
	if !c.Def.History || c.Def.IsLog() {
		return nil
	}
	raw, err := dyn.Marshal(changes)
	if err != nil {
		return err
	}
	_, err = t.tx.Exec(ctx, `INSERT INTO rookery.history (plugin, collection, row_id, rev, op, changes, principal)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7)`, c.Plugin, c.Def.Name, id, int64(rev), op, string(raw), w.by())
	return err
}

func writeErr(err error) error {
	var oe *OpError
	if errors.As(err, &oe) {
		return &OpError{oe.Index, writeErr(oe.Err)}
	}
	switch {
	case isUnique(err):
		return fmt.Errorf("a row with these values exists: %v: %w", err, api.ErrExists)
	case isCheck(err):
		return fmt.Errorf("%v: %w", err, api.ErrInvalid)
	}
	return err
}

// ---- the writes one by one

// Insert inserts a row.
func (d *Data) Insert(ctx context.Context, a api.Actor, in Insert, key string) (Row, error) {
	return one(d.write(ctx, a, key, "insert", in, func(ctx context.Context, t *wtx) ([]Result, error) {
		r, err := t.insert(ctx, in)
		return []Result{r}, err
	}))
}

// Update changes fields of a row.
func (d *Data) Update(ctx context.Context, a api.Actor, u Update, key string) (Row, error) {
	return one(d.write(ctx, a, key, "update", u, func(ctx context.Context, t *wtx) ([]Result, error) {
		r, err := t.update(ctx, u)
		return []Result{r}, err
	}))
}

// Upsert inserts a row or updates the one whose On fields match.
func (d *Data) Upsert(ctx context.Context, a api.Actor, u Upsert, key string) (Row, error) {
	return one(d.write(ctx, a, key, "upsert", u, func(ctx context.Context, t *wtx) ([]Result, error) {
		r, _, err := t.upsert(ctx, u)
		return []Result{r}, err
	}))
}

// Delete deletes a row, to the trash when its collection has one.
func (d *Data) Delete(ctx context.Context, a api.Actor, del Delete) (Row, error) {
	return one(d.write(ctx, a, "", "delete", del, func(ctx context.Context, t *wtx) ([]Result, error) {
		r, err := t.delete(ctx, del)
		return []Result{r}, err
	}))
}

// Restore takes a row out of the trash.
func (d *Data) Restore(ctx context.Context, a api.Actor, r Restore) (Row, error) {
	return one(d.write(ctx, a, "", "restore", r, func(ctx context.Context, t *wtx) ([]Result, error) {
		res, err := t.restore(ctx, r)
		return []Result{res}, err
	}))
}

// Purge deletes a row for good, from the trash too.
func (d *Data) Purge(ctx context.Context, a api.Actor, ref Ref, id [16]byte) (Row, error) {
	return d.Delete(ctx, a, Delete{Collection: ref, ID: id, Purge: true})
}

func one(rs []Result, err error) (Row, error) {
	if err != nil {
		return Row{}, err
	}
	return *rs[0].Row, nil
}

// Batch runs writes, topic messages and jobs in one transaction: all of
// them or none. Only a plugin publishes and enqueues in a batch.
func (d *Data) Batch(ctx context.Context, a api.Actor, ops []Op, key string) ([]Result, error) {
	if len(ops) == 0 || len(ops) > MaxBatch {
		return nil, fmt.Errorf("a batch has 1 to %d ops: %w", MaxBatch, api.ErrInvalid)
	}
	return d.write(ctx, a, key, "batch", ops, func(ctx context.Context, t *wtx) ([]Result, error) {
		out := make([]Result, len(ops))
		for i, op := range ops {
			var err error
			switch {
			case op.Insert != nil:
				out[i], err = t.insert(ctx, *op.Insert)
			case op.Update != nil:
				out[i], err = t.update(ctx, *op.Update)
			case op.Upsert != nil:
				out[i], _, err = t.upsert(ctx, *op.Upsert)
			case op.Delete != nil:
				out[i], err = t.delete(ctx, *op.Delete)
			case op.Restore != nil:
				out[i], err = t.restore(ctx, *op.Restore)
			case op.Publish != nil:
				out[i], err = t.publish(ctx, *op.Publish)
			case op.Enqueue != nil:
				out[i], err = t.enqueue(ctx, *op.Enqueue)
			default:
				err = fmt.Errorf("an empty op: %w", api.ErrInvalid)
			}
			if err != nil {
				return nil, &OpError{i, err}
			}
		}
		return out, nil
	})
}

func (t *wtx) publish(ctx context.Context, p Publish) (Result, error) {
	if t.actor.Plugin == "" && !t.actor.Trusted() {
		return Result{}, fmt.Errorf("only a plugin publishes in a batch: %w", api.ErrDenied)
	}
	if p.Topic == "" || len(p.Topic) > 200 {
		return Result{}, fmt.Errorf("a topic is 1 to 200 bytes: %w", api.ErrInvalid)
	}
	raw, err := dyn.Marshal(p.Payload)
	if err != nil {
		return Result{}, fmt.Errorf("%v: %w", err, api.ErrInvalid)
	}
	if _, err := t.tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, $2))", p.Topic, int64(1128370324)); err != nil {
		return Result{}, err
	}
	var seq int64
	err = t.tx.QueryRow(ctx, `INSERT INTO rookery.topic_messages (topic, payload, published_by) VALUES ($1, $2::jsonb, $3) RETURNING seq`,
		p.Topic, string(raw), t.by()).Scan(&seq)
	return Result{Published: uint64(seq)}, err
}

func (t *wtx) by() string {
	if t.actor.Plugin != "" {
		return "plugin:" + t.actor.Plugin
	}
	return t.actor.Principal
}

func (t *wtx) enqueue(ctx context.Context, e Enqueue) (Result, error) {
	if t.actor.Plugin == "" && !t.actor.Trusted() {
		return Result{}, fmt.Errorf("only a plugin enqueues in a batch: %w", api.ErrDenied)
	}
	if err := jobs.CheckKind(e.Kind); err != nil {
		return Result{}, err
	}
	params := e.Params
	if params == nil {
		params = api.Values{}
	}
	raw, err := dyn.Marshal(params)
	if err != nil {
		return Result{}, fmt.Errorf("%v: %w", err, api.ErrInvalid)
	}
	var subject *string
	if e.Subject != "" {
		subject = &e.Subject
	}
	id := ids.New()
	_, err = t.tx.Exec(ctx, `INSERT INTO rookery.jobs (id, kind, subject, params, state, max_attempts, created_by)
		VALUES ($1, $2, $3, $4::jsonb, 'queued', 1, $5)`, id, e.Kind, subject, string(raw), t.by())
	return Result{Job: &id}, err
}

// ---- insert

func (t *wtx) insert(ctx context.Context, in Insert) (Result, error) {
	c, w, err := t.target(ctx, in.Collection)
	if err != nil {
		return Result{}, err
	}
	r, err := t.insertRow(ctx, c, w, in.Space, in.Values)
	return Result{Collection: in.Collection, Row: r}, err
}

// rowScope is the space or user a new row belongs to, once the caller
// may write there.
func (t *wtx) rowScope(ctx context.Context, c *Collection, w who, space *[16]byte) (*[16]byte, *[16]byte, error) {
	need := level(c.Def.access().Write)
	switch c.Def.scope() {
	case ScopeSpace:
		if space == nil {
			return nil, nil, fmt.Errorf("a row of %s.%s is in a space; name it: %w", c.Plugin, c.Def.Name, api.ErrInvalid)
		}
		var n int
		if err := t.tx.QueryRow(ctx, "SELECT count(*) FROM rookery.spaces WHERE id = $1", *space).Scan(&n); err != nil {
			return nil, nil, err
		}
		if n == 0 {
			return nil, nil, fmt.Errorf("no space %s: %w", filter.FormatUUID(*space), api.ErrNotFound)
		}
		l, err := t.d.levelOn(ctx, w, SpaceURI(*space))
		if err != nil {
			return nil, nil, err
		}
		if l < need {
			if l < level(c.Def.access().Read) {
				return nil, nil, fmt.Errorf("no space %s: %w", filter.FormatUUID(*space), api.ErrNotFound)
			}
			return nil, nil, fmt.Errorf("writing in this space needs %s: %w", need, api.ErrDenied)
		}
		return space, nil, nil
	case ScopeUser:
		if space != nil {
			return nil, nil, fmt.Errorf("%s.%s holds a person's rows, in no space: %w", c.Plugin, c.Def.Name, api.ErrInvalid)
		}
		if w.user == nil {
			return nil, nil, fmt.Errorf("only a person has rows of %s.%s: %w", c.Plugin, c.Def.Name, api.ErrDenied)
		}
		return nil, w.user, nil
	}
	if space != nil {
		return nil, nil, fmt.Errorf("%s.%s is global, in no space: %w", c.Plugin, c.Def.Name, api.ErrInvalid)
	}
	l, err := t.d.levelOn(ctx, w, PluginURI(c.Plugin))
	if err != nil {
		return nil, nil, err
	}
	if l < need {
		return nil, nil, fmt.Errorf("adding to %s.%s needs %s on %s: %w", c.Plugin, c.Def.Name, need, PluginURI(c.Plugin), api.ErrDenied)
	}
	return nil, nil, nil
}

func scopeKey(s Scope, space, user *[16]byte) string {
	switch {
	case s == ScopeSpace && space != nil:
		return ids.Hex(*space)
	case s == ScopeUser && user != nil:
		return ids.Hex(*user)
	}
	return ""
}

func (t *wtx) insertRow(ctx context.Context, c *Collection, w who, space *[16]byte, vals api.Values) (*Row, error) {
	space, user, err := t.rowScope(ctx, c, w, space)
	if err != nil {
		return nil, err
	}
	for name := range vals {
		if c.Def.Field(name) == nil {
			return nil, fmt.Errorf("%s.%s has no field %s: %w", c.Plugin, c.Def.Name, name, api.ErrInvalid)
		}
	}
	id := ids.New()
	var a args
	cols := []string{"id", "space_id", "user_id", "created_by"}
	params := []string{a.add(id), a.add(space), a.add(user), a.add(w.by())}
	if !c.Def.IsLog() {
		cols = append(cols, "updated_by")
		params = append(params, a.add(w.by()))
	}
	full := api.Values{}
	changes := map[string]any{}
	for i := range c.Def.Fields {
		f := &c.Def.Fields[i]
		v, set := vals[f.Name]
		if f.Type == "sequence" {
			if set && v != nil {
				return nil, fmt.Errorf("%s is a sequence, which the store numbers: %w", f.Name, api.ErrInvalid)
			}
			per := seqPer(f, &c.Def)
			var n int64
			if err := t.tx.QueryRow(ctx, `INSERT INTO rookery.sequences (plugin, collection, field, scope_key, value) VALUES ($1, $2, $3, $4, 1)
				ON CONFLICT (plugin, collection, field, scope_key) DO UPDATE SET value = rookery.sequences.value + 1 RETURNING value`,
				c.Plugin, c.Def.Name, f.Name, scopeKey(per, space, user)).Scan(&n); err != nil {
				return nil, err
			}
			cols = append(cols, quote(f.Name))
			params = append(params, a.add(n))
			continue
		}
		if !set && len(f.Default) > 0 {
			if v, err = decodeJSON(f.Default); err != nil {
				return nil, err
			}
		}
		nv, err := f.normalize(v)
		if err != nil {
			return nil, err
		}
		if nv == nil {
			if f.Required {
				return nil, fmt.Errorf("%s is required: %w", f.Name, api.ErrInvalid)
			}
			continue
		}
		full[f.Name] = v
		changes[f.Name] = map[string]any{"a": v}
		cols = append(cols, quote(f.Name))
		params = append(params, a.add(nv)+"::"+f.sqlType())
	}
	if !c.Def.IsLog() {
		cols = append(cols, "_search")
		params = append(params, "to_tsvector('simple', "+a.add(c.searchText(full))+")")
	}
	rows, err := t.tx.Query(ctx, fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s) RETURNING %s", c.Table, strings.Join(cols, ", "),
		strings.Join(params, ", "), c.columns("")), a...)
	if err != nil {
		return nil, err
	}
	got, err := c.scan(rows)
	if err != nil {
		return nil, err
	}
	r := &got[0]
	if c.Def.scope() == ScopeGlobal && !c.Def.IsLog() {
		if _, err := t.tx.Exec(ctx, "INSERT INTO rookery.owners (resource, principal) VALUES ($1, $2) ON CONFLICT DO NOTHING",
			RowURI(c.Plugin, c.Def.Name, r.ID), w.by()); err != nil {
			return nil, err
		}
	}
	t.record(c, "insert", r)
	if err := t.history(ctx, c, w, "insert", r.Rev, r.ID, changes); err != nil {
		return nil, err
	}
	return r, nil
}

// ---- update

// lock reads a row for a write, locked, and checks the caller may read
// it (else it is not found) and holds need on it.
func (t *wtx) lock(ctx context.Context, c *Collection, w who, id [16]byte, need api.Level) (*Row, error) {
	rows, err := t.tx.Query(ctx, "SELECT "+c.columns("")+" FROM "+c.Table+" WHERE id = $1 FOR UPDATE", id)
	if err != nil {
		return nil, err
	}
	got, err := c.scan(rows)
	if err != nil {
		return nil, err
	}
	notFound := fmt.Errorf("no row %s in %s.%s: %w", filter.FormatUUID(id), c.Plugin, c.Def.Name, api.ErrNotFound)
	if len(got) == 0 {
		return nil, notFound
	}
	r := &got[0]
	l, err := t.d.rowLevel(ctx, c, w, r.Space, r.User, r.ID)
	if err != nil {
		return nil, err
	}
	if l < level(c.Def.access().Read) {
		return nil, notFound
	}
	if l < need {
		return nil, fmt.Errorf("this needs %s on the row: %w", need, api.ErrDenied)
	}
	return r, nil
}

func checkRev(r *Row, want *uint64) error {
	if want != nil && *want != r.Rev {
		return fmt.Errorf("the row is at revision %d, not %d: %w", r.Rev, *want, api.ErrConflict)
	}
	return nil
}

func (t *wtx) update(ctx context.Context, u Update) (Result, error) {
	c, w, err := t.target(ctx, u.Collection)
	if err != nil {
		return Result{}, err
	}
	r, err := t.updateRow(ctx, c, w, u.ID, u.Patch, u.Ops, u.IfRev)
	return Result{Collection: u.Collection, Row: r}, err
}

func (t *wtx) updateRow(ctx context.Context, c *Collection, w who, id [16]byte, patch api.Values, ops []FieldOp, ifRev *uint64) (*Row, error) {
	if c.Def.IsLog() {
		return nil, fmt.Errorf("the rows of a log are only appended: %w", api.ErrInvalid)
	}
	old, err := t.lock(ctx, c, w, id, level(c.Def.access().Write))
	if err != nil {
		return nil, err
	}
	if old.DeletedAt != nil {
		return nil, fmt.Errorf("the row %s is in the trash; restore it first: %w", filter.FormatUUID(id), api.ErrNotFound)
	}
	if err := checkRev(old, ifRev); err != nil {
		return nil, err
	}
	next := api.Values{}
	for k, v := range old.Values {
		next[k] = v
	}
	for name, v := range patch {
		f := c.Def.Field(name)
		if f == nil {
			return nil, fmt.Errorf("%s.%s has no field %s: %w", c.Plugin, c.Def.Name, name, api.ErrInvalid)
		}
		if f.Type == "sequence" {
			return nil, fmt.Errorf("%s is a sequence, which the store numbers: %w", name, api.ErrInvalid)
		}
		next[name] = v
	}
	for _, op := range ops {
		f := c.Def.Field(op.Field)
		if f == nil {
			return nil, fmt.Errorf("%s.%s has no field %s: %w", c.Plugin, c.Def.Name, op.Field, api.ErrInvalid)
		}
		if _, both := patch[op.Field]; both {
			return nil, fmt.Errorf("%s is in both patch and ops: %w", op.Field, api.ErrInvalid)
		}
		v, err := applyOp(f, next[op.Field], op)
		if err != nil {
			return nil, err
		}
		next[op.Field] = v
	}
	var a args
	var sets []string
	changes := map[string]any{}
	for i := range c.Def.Fields {
		f := &c.Def.Fields[i]
		if f.Type == "sequence" {
			continue
		}
		nv, err := f.normalize(next[f.Name])
		if err != nil {
			return nil, err
		}
		ov, _ := f.normalize(old.Values[f.Name])
		if reflect.DeepEqual(nv, ov) {
			continue
		}
		if nv == nil && f.Required {
			return nil, fmt.Errorf("%s is required: %w", f.Name, api.ErrInvalid)
		}
		if err := checkTransition(f, old.Values[f.Name], next[f.Name]); err != nil {
			return nil, err
		}
		ch := map[string]any{}
		if old.Values[f.Name] != nil {
			ch["b"] = old.Values[f.Name]
		}
		if next[f.Name] != nil {
			ch["a"] = next[f.Name]
		}
		changes[f.Name] = ch
		if nv == nil {
			sets = append(sets, quote(f.Name)+" = NULL")
		} else {
			sets = append(sets, quote(f.Name)+" = "+a.add(nv)+"::"+f.sqlType())
		}
	}
	if len(sets) == 0 {
		return old, nil
	}
	sets = append(sets, "rev = rev + 1", "updated_at = now()", "updated_by = "+a.add(w.by()),
		"_search = to_tsvector('simple', "+a.add(c.searchText(next))+")")
	rows, err := t.tx.Query(ctx, fmt.Sprintf("UPDATE %s SET %s WHERE id = %s RETURNING %s", c.Table, strings.Join(sets, ", "),
		a.add(id), c.columns("")), a...)
	if err != nil {
		return nil, err
	}
	got, err := c.scan(rows)
	if err != nil {
		return nil, err
	}
	r := &got[0]
	t.record(c, "update", r)
	if err := t.history(ctx, c, w, "update", r.Rev, r.ID, changes); err != nil {
		return nil, err
	}
	return r, nil
}

// checkTransition holds an enum field to its transitions: a value with
// no entry is terminal, and a set value is not cleared.
func checkTransition(f *FieldDef, old, nw api.Value) error {
	if f.Type != "enum" || f.Transitions == nil || old == nil {
		return nil
	}
	from, _ := old.(string)
	to, _ := nw.(string)
	if from == to {
		return nil
	}
	if nw != nil && contains(f.Transitions[from], to) {
		return nil
	}
	if nw == nil {
		to = "null"
	}
	return fmt.Errorf("%s cannot go from %s to %s: %w", f.Name, from, to, api.ErrInvalid)
}

func applyOp(f *FieldDef, old api.Value, op FieldOp) (api.Value, error) {
	bad := func(why string) error {
		return fmt.Errorf("%s of %s, a %s field: %s: %w", op.Op, f.Name, f.Type, why, api.ErrInvalid)
	}
	switch op.Op {
	case "unset":
		return nil, nil
	case "increment":
		switch f.Type {
		case "integer":
			n, ok := intOf(op.Value)
			if !ok {
				return nil, bad("it takes an integer")
			}
			o, ok := intOf(old)
			if !ok {
				return nil, bad("the field is not set")
			}
			if (n > 0 && o > math.MaxInt64-n) || (n < 0 && o < math.MinInt64-n) {
				return nil, bad("it overflows")
			}
			return o + n, nil
		case "number":
			n, ok := floatOf(op.Value)
			if !ok {
				return nil, bad("it takes a number")
			}
			o, ok := floatOf(old)
			if !ok {
				return nil, bad("the field is not set")
			}
			return o + n, nil
		}
		return nil, bad("only numbers are incremented")
	case "append", "removeValue":
		if f.Type != "refs" && f.Type != "json" {
			return nil, bad("only lists take it")
		}
		var l []any
		switch x := old.(type) {
		case nil:
		case []any:
			l = append(l, x...)
		default:
			return nil, bad("the field holds no list")
		}
		v := op.Value
		if f.Type == "refs" {
			s, ok := v.(string)
			if !ok {
				return nil, bad("it takes a reference")
			}
			r, err := filter.NormalizeRef(s, f.To)
			if err != nil {
				return nil, bad(err.Error())
			}
			v = r
		}
		if op.Op == "append" {
			if f.Type == "refs" && containsValue(l, v) {
				return l, nil
			}
			return append(l, v), nil
		}
		out := []any{}
		for _, e := range l {
			if !reflect.DeepEqual(e, v) {
				out = append(out, e)
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("unknown field op %q: %w", op.Op, api.ErrInvalid)
}

func containsValue(l []any, v any) bool {
	for _, e := range l {
		if reflect.DeepEqual(e, v) {
			return true
		}
	}
	return false
}

func intOf(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case uint64:
		return int64(x), x <= math.MaxInt64
	case float64:
		return int64(x), x == math.Trunc(x) && math.Abs(x) < 9e15
	}
	return 0, false
}

func floatOf(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	case uint64:
		return float64(x), true
	}
	return 0, false
}

// ---- upsert

// uniqueOn reports whether fields are a unique key of the collection.
func (c *Collection) uniqueOn(on []string) bool {
	if len(on) == 1 {
		if f := c.Def.Field(on[0]); f != nil && f.Unique {
			return true
		}
	}
	for _, u := range c.Def.Unique {
		if len(u) != len(on) {
			continue
		}
		all := true
		for _, n := range on {
			all = all && contains(u, n)
		}
		if all {
			return true
		}
	}
	return false
}

func (t *wtx) upsert(ctx context.Context, u Upsert) (Result, bool, error) {
	c, w, err := t.target(ctx, u.Collection)
	if err != nil {
		return Result{}, false, err
	}
	r, inserted, err := t.upsertRow(ctx, c, w, u.Space, u.On, u.Values)
	return Result{Collection: u.Collection, Row: r}, inserted, err
}

func (t *wtx) upsertRow(ctx context.Context, c *Collection, w who, space *[16]byte, on []string, vals api.Values) (*Row, bool, error) {
	if c.Def.IsLog() {
		return nil, false, fmt.Errorf("the rows of a log are only appended: %w", api.ErrInvalid)
	}
	if len(on) == 0 || !c.uniqueOn(on) {
		return nil, false, fmt.Errorf("upsert on %s, which is no unique key of %s.%s: %w", strings.Join(on, ", "), c.Plugin, c.Def.Name, api.ErrInvalid)
	}
	sp, user, err := t.rowScope(ctx, c, w, space)
	if err != nil {
		return nil, false, err
	}
	// Upserts of a collection take turns, so two that match no row do
	// not both insert.
	if _, err := t.tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 7))", c.Table); err != nil {
		return nil, false, err
	}
	var a args
	var conds []string
	switch c.Def.scope() {
	case ScopeSpace:
		conds = append(conds, "space_id = "+a.add(*sp)+"::uuid")
	case ScopeUser:
		conds = append(conds, "user_id = "+a.add(*user)+"::uuid")
	}
	conds = append(conds, "deleted_at IS NULL")
	for _, name := range on {
		f := c.Def.Field(name)
		nv, err := f.normalize(vals[name])
		if err != nil {
			return nil, false, err
		}
		if nv == nil {
			return nil, false, fmt.Errorf("upsert needs a value for %s: %w", name, api.ErrInvalid)
		}
		col, p := quote(name), a.add(nv)+"::"+f.sqlType()
		if f.CaseInsensitive && len(on) == 1 {
			col, p = "lower("+col+")", "lower("+p+")"
		}
		conds = append(conds, col+" = "+p)
	}
	var id [16]byte
	err = t.tx.QueryRow(ctx, "SELECT id FROM "+c.Table+" WHERE "+strings.Join(conds, " AND ")+" LIMIT 1", a...).Scan(&id)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		r, err := t.insertRow(ctx, c, w, sp, vals)
		return r, true, err
	case err != nil:
		return nil, false, err
	}
	patch := api.Values{}
	for k, v := range vals {
		if !contains(on, k) {
			patch[k] = v
		}
	}
	r, err := t.updateRow(ctx, c, w, id, patch, nil, nil)
	return r, false, err
}

// ---- delete, restore

func (t *wtx) delete(ctx context.Context, del Delete) (Result, error) {
	c, w, err := t.target(ctx, del.Collection)
	if err != nil {
		return Result{}, err
	}
	need := level(c.Def.access().Delete)
	if del.Purge {
		need = api.LevelManage
	}
	old, err := t.lock(ctx, c, w, del.ID, need)
	if err != nil {
		return Result{}, err
	}
	if err := checkRev(old, del.IfRev); err != nil {
		return Result{}, err
	}
	res := Result{Collection: del.Collection}
	if c.Def.Trash && !del.Purge {
		if old.DeletedAt != nil {
			res.Row = old
			return res, nil
		}
		rows, err := t.tx.Query(ctx, "UPDATE "+c.Table+" SET deleted_at = now(), rev = rev + 1, updated_at = now(), updated_by = $2 WHERE id = $1 RETURNING "+
			c.columns(""), del.ID, w.by())
		if err != nil {
			return res, err
		}
		got, err := c.scan(rows)
		if err != nil {
			return res, err
		}
		res.Row = &got[0]
		t.record(c, "delete", res.Row)
		return res, t.history(ctx, c, w, "delete", res.Row.Rev, del.ID, map[string]any{"deletedAt": map[string]any{"a": *res.Row.DeletedAt}})
	}
	if _, err := t.tx.Exec(ctx, "DELETE FROM "+c.Table+" WHERE id = $1", del.ID); err != nil {
		return res, err
	}
	if c.Def.scope() == ScopeGlobal {
		uri := RowURI(c.Plugin, c.Def.Name, del.ID)
		for _, q := range []string{"DELETE FROM rookery.grants WHERE resource = $1", "DELETE FROM rookery.owners WHERE resource = $1",
			"DELETE FROM rookery.parents WHERE resource = $1 OR parent = $1"} {
			if _, err := t.tx.Exec(ctx, q, uri); err != nil {
				return res, err
			}
		}
	}
	op := "delete"
	if del.Purge || old.DeletedAt != nil {
		op = "purge"
	}
	res.Row = old
	t.record(c, op, old)
	return res, nil
}

func (t *wtx) restore(ctx context.Context, rs Restore) (Result, error) {
	c, w, err := t.target(ctx, rs.Collection)
	if err != nil {
		return Result{}, err
	}
	old, err := t.lock(ctx, c, w, rs.ID, level(c.Def.access().Delete))
	if err != nil {
		return Result{}, err
	}
	res := Result{Collection: rs.Collection, Row: old}
	if old.DeletedAt == nil {
		return res, nil
	}
	rows, err := t.tx.Query(ctx, "UPDATE "+c.Table+" SET deleted_at = NULL, rev = rev + 1, updated_at = now(), updated_by = $2 WHERE id = $1 RETURNING "+
		c.columns(""), rs.ID, w.by())
	if err != nil {
		return res, err
	}
	got, err := c.scan(rows)
	if err != nil {
		return res, err
	}
	res.Row = &got[0]
	t.record(c, "restore", res.Row)
	return res, t.history(ctx, c, w, "restore", res.Row.Rev, rs.ID, map[string]any{"deletedAt": map[string]any{"b": *old.DeletedAt}})
}

// ---- import

// Import is rows to import in one transaction.
type Import struct {
	Collection Ref
	Space      *[16]byte
	Rows       []api.Values
	Upsert     bool
	On         []string
}

// ImportFailure is a row that was not imported.
type ImportFailure struct {
	Index int
	Err   error
}

// ImportResult is how an import went.
type ImportResult struct {
	Inserted, Updated int
	Failed            []ImportFailure
}

// Import inserts or upserts up to 500 rows, each on its own: a row that
// fails is reported by index and the rest commit.
func (d *Data) Import(ctx context.Context, a api.Actor, im Import) (ImportResult, error) {
	var out ImportResult
	if len(im.Rows) > MaxImport {
		return out, fmt.Errorf("an import has at most %d rows: %w", MaxImport, api.ErrInvalid)
	}
	_, err := d.write(ctx, a, "", "import", nil, func(ctx context.Context, t *wtx) ([]Result, error) {
		c, w, err := t.target(ctx, im.Collection)
		if err != nil {
			return nil, err
		}
		if im.Upsert && !c.uniqueOn(im.On) {
			return nil, fmt.Errorf("upsert on %s, which is no unique key: %w", strings.Join(im.On, ", "), api.ErrInvalid)
		}
		for i, vals := range im.Rows {
			mark := len(t.changes)
			sp, err := t.tx.Begin(ctx)
			if err != nil {
				return nil, err
			}
			inner := *t
			inner.tx = sp
			inserted := true
			if im.Upsert {
				_, inserted, err = inner.upsertRow(ctx, c, w, im.Space, im.On, vals)
			} else {
				_, err = inner.insertRow(ctx, c, w, im.Space, vals)
			}
			t.changes = inner.changes
			if err != nil {
				if rerr := sp.Rollback(ctx); rerr != nil {
					return nil, rerr
				}
				t.changes = t.changes[:mark]
				out.Failed = append(out.Failed, ImportFailure{i, writeErr(err)})
				continue
			}
			if err := sp.Commit(ctx); err != nil {
				return nil, err
			}
			if inserted {
				out.Inserted++
			} else {
				out.Updated++
			}
		}
		return nil, nil
	})
	return out, err
}
