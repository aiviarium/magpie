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

	"github.com/aiviarium/magpie/data"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/filter"
	"github.com/aiviarium/magpie/internal/dyn"
	"github.com/aiviarium/magpie/internal/ids"
	"github.com/aiviarium/magpie/jobs"
	"github.com/aiviarium/magpie/pg/dbtx"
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
	// followed counts the rows a delete-for-good reached through references.
	followed int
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
func (t *wtx) target(ctx context.Context, ref data.Ref) (*Collection, who, error) {
	if ref.Namespace == data.Magpie && !t.actor.Trusted() {
		return nil, who{}, fmt.Errorf("the collections of magpie are not written through magpie.data: %w", api.ErrDenied)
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
func (d *Data) write(ctx context.Context, a api.Actor, key, method string, request any, f func(ctx context.Context, t *wtx) ([]data.Result, error)) ([]data.Result, error) {
	var out []data.Result
	err := dbtx.Begin(ctx, d.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		t := &wtx{d: d, tx: tx, actor: a, whos: map[string]who{}}
		var scope, hash string
		if key != "" {
			if len(key) > 200 {
				return fmt.Errorf("an idempotency key is at most 200 bytes: %w", api.ErrInvalid)
			}
			scope = a.Principal
			raw, err := json.Marshal(request)
			if err != nil {
				return err
			}
			h := sha256.Sum256(append([]byte(method+"\n"), raw...))
			hash = hex.EncodeToString(h[:])
			if _, err := tx.Exec(ctx, "DELETE FROM magpie.idempotency WHERE scope = $1 AND key = $2 AND expires_at < now()", scope, key); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `INSERT INTO magpie.idempotency (scope, key, request_hash, response, expires_at)
				VALUES ($1, $2, $3, 'null', now() + $4::interval) ON CONFLICT DO NOTHING`,
				scope, key, hash, fmt.Sprintf("%d seconds", int(data.IdempotentFor.Seconds())))
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				var was, resp string
				if err := tx.QueryRow(ctx, "SELECT request_hash, response::text FROM magpie.idempotency WHERE scope = $1 AND key = $2",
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
			if _, err := tx.Exec(ctx, "UPDATE magpie.idempotency SET response = $3::jsonb WHERE scope = $1 AND key = $2",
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
	App        string `json:"p,omitempty"`
	Collection string `json:"c,omitempty"`
	ID         string `json:"id,omitempty"`
	Published  uint64 `json:"seq,omitempty"`
	Job        string `json:"job,omitempty"`
}

func recordOf(rs []data.Result) (string, error) {
	out := make([]recorded, len(rs))
	for i, r := range rs {
		switch {
		case r.Row != nil:
			out[i] = recorded{App: r.Collection.Namespace, Collection: r.Collection.Name, ID: ids.Hex(r.Row.ID)}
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
func (d *Data) replay(ctx context.Context, tx pgx.Tx, resp string) ([]data.Result, error) {
	var rec []recorded
	if err := json.Unmarshal([]byte(resp), &rec); err != nil {
		return nil, err
	}
	out := make([]data.Result, len(rec))
	for i, r := range rec {
		switch {
		case r.ID != "":
			id, _ := ids.Parse(r.ID)
			ref := data.Ref{Namespace: r.App, Name: r.Collection}
			out[i].Collection = ref
			row := data.Row{ID: id}
			if c, err := d.Collection(ctx, r.App, r.Collection); err == nil {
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
	if err := t.tx.QueryRow(ctx, "UPDATE magpie.change_counter SET seq = seq + $1 RETURNING seq", len(t.changes)).Scan(&last); err != nil {
		return err
	}
	first := last - int64(len(t.changes)) + 1
	b := &pgx.Batch{}
	for i, ch := range t.changes {
		by := t.whos[ch.c.App].by()
		b.Queue(`INSERT INTO magpie.changes (seq, app, collection, id, op, rev, space_id, user_id, by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			first+int64(i), ch.c.App, ch.c.Def.Name, ch.id, ch.op, int64(ch.rev), ch.space, ch.user, by)
	}
	return t.tx.SendBatch(ctx, b).Close()
}

func (t *wtx) record(c *Collection, op string, r *data.Row) {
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
	_, err = t.tx.Exec(ctx, `INSERT INTO magpie.history (app, collection, row_id, rev, op, changes, principal)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7)`, c.App, c.Def.Name, id, int64(rev), op, string(raw), w.by())
	return err
}

func writeErr(err error) error {
	var oe *data.OpError
	if errors.As(err, &oe) {
		return &data.OpError{Index: oe.Index, Err: writeErr(oe.Err)}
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
func (d *Data) Insert(ctx context.Context, a api.Actor, in data.Insert, key string) (data.Row, error) {
	return one(d.write(ctx, a, key, "insert", in, func(ctx context.Context, t *wtx) ([]data.Result, error) {
		r, err := t.insert(ctx, in)
		return []data.Result{r}, err
	}))
}

// Update changes fields of a row.
func (d *Data) Update(ctx context.Context, a api.Actor, u data.Update, key string) (data.Row, error) {
	return one(d.write(ctx, a, key, "update", u, func(ctx context.Context, t *wtx) ([]data.Result, error) {
		r, err := t.update(ctx, u)
		return []data.Result{r}, err
	}))
}

// Upsert inserts a row or updates the one whose On fields match.
func (d *Data) Upsert(ctx context.Context, a api.Actor, u data.Upsert, key string) (data.Row, error) {
	return one(d.write(ctx, a, key, "upsert", u, func(ctx context.Context, t *wtx) ([]data.Result, error) {
		r, _, err := t.upsert(ctx, u)
		return []data.Result{r}, err
	}))
}

// Delete deletes a row, to the trash when its collection has one.
func (d *Data) Delete(ctx context.Context, a api.Actor, del data.Delete) (data.Row, error) {
	return one(d.write(ctx, a, "", "delete", del, func(ctx context.Context, t *wtx) ([]data.Result, error) {
		r, err := t.delete(ctx, del)
		return []data.Result{r}, err
	}))
}

// Restore takes a row out of the trash.
func (d *Data) Restore(ctx context.Context, a api.Actor, r data.Restore) (data.Row, error) {
	return one(d.write(ctx, a, "", "restore", r, func(ctx context.Context, t *wtx) ([]data.Result, error) {
		res, err := t.restore(ctx, r)
		return []data.Result{res}, err
	}))
}

// Purge deletes a row for good, from the trash too.
func (d *Data) Purge(ctx context.Context, a api.Actor, ref data.Ref, id [16]byte) (data.Row, error) {
	return d.Delete(ctx, a, data.Delete{Collection: ref, ID: id, Purge: true})
}

func one(rs []data.Result, err error) (data.Row, error) {
	if err != nil {
		return data.Row{}, err
	}
	return *rs[0].Row, nil
}

// Batch runs writes, topic messages and jobs in one transaction: all of
// them or none. Only an app publishes and enqueues in a batch.
func (d *Data) Batch(ctx context.Context, a api.Actor, ops []data.Op, key string) ([]data.Result, error) {
	if len(ops) == 0 || len(ops) > data.MaxBatch {
		return nil, fmt.Errorf("a batch has 1 to %d ops: %w", data.MaxBatch, api.ErrInvalid)
	}
	return d.write(ctx, a, key, "batch", ops, func(ctx context.Context, t *wtx) ([]data.Result, error) {
		out := make([]data.Result, len(ops))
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
				return nil, &data.OpError{Index: i, Err: err}
			}
		}
		return out, nil
	})
}

func (t *wtx) publish(ctx context.Context, p data.Publish) (data.Result, error) {
	if !t.node() {
		return data.Result{}, fmt.Errorf("only an app's node publishes in a batch: %w", api.ErrDenied)
	}
	if p.Topic == "" || len(p.Topic) > 200 {
		return data.Result{}, fmt.Errorf("a topic is 1 to 200 bytes: %w", api.ErrInvalid)
	}
	raw, err := dyn.Marshal(p.Payload)
	if err != nil {
		return data.Result{}, fmt.Errorf("%v: %w", err, api.ErrInvalid)
	}
	if _, err := t.tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, $2))", p.Topic, int64(1128370324)); err != nil {
		return data.Result{}, err
	}
	var seq int64
	err = t.tx.QueryRow(ctx, `INSERT INTO magpie.topic_messages (topic, payload, published_by) VALUES ($1, $2::jsonb, $3) RETURNING seq`,
		p.Topic, string(raw), t.by()).Scan(&seq)
	return data.Result{Published: uint64(seq)}, err
}

func (t *wtx) by() string { return t.actor.Principal }

// node reports whether a node, or Magpie itself, writes: people's batches
// neither publish nor enqueue.
func (t *wtx) node() bool { return t.actor.Trusted() || strings.HasPrefix(t.actor.Principal, "node:") }

func (t *wtx) enqueue(ctx context.Context, e data.Enqueue) (data.Result, error) {
	if !t.node() {
		return data.Result{}, fmt.Errorf("only an app's node enqueues in a batch: %w", api.ErrDenied)
	}
	if err := jobs.CheckKind(e.Kind); err != nil {
		return data.Result{}, err
	}
	params := e.Params
	if params == nil {
		params = api.Values{}
	}
	raw, err := dyn.Marshal(params)
	if err != nil {
		return data.Result{}, fmt.Errorf("%v: %w", err, api.ErrInvalid)
	}
	var subject *string
	if e.Subject != "" {
		subject = &e.Subject
	}
	id := ids.New()
	_, err = t.tx.Exec(ctx, `INSERT INTO magpie.jobs (id, kind, subject, params, state, max_attempts, created_by)
		VALUES ($1, $2, $3, $4::jsonb, 'queued', 1, $5)`, id, e.Kind, subject, string(raw), t.by())
	return data.Result{Job: &id}, err
}

// ---- insert

func (t *wtx) insert(ctx context.Context, in data.Insert) (data.Result, error) {
	c, w, err := t.target(ctx, in.Collection)
	if err != nil {
		return data.Result{}, err
	}
	r, err := t.insertRow(ctx, c, w, in.Space, in.Values)
	return data.Result{Collection: in.Collection, Row: r}, err
}

// rowScope is the space or user a new row belongs to, once the caller
// may write there.
func (t *wtx) rowScope(ctx context.Context, c *Collection, w who, space *[16]byte) (*[16]byte, *[16]byte, error) {
	need := data.Level(c.Def.AccessOf().Write)
	switch c.Def.ScopeOf() {
	case data.ScopeSpace:
		if space == nil {
			return nil, nil, fmt.Errorf("a row of %s.%s is in a space; name it: %w", c.App, c.Def.Name, api.ErrInvalid)
		}
		var n int
		if err := t.tx.QueryRow(ctx, "SELECT count(*) FROM magpie.spaces WHERE id = $1", *space).Scan(&n); err != nil {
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
			if l < data.Level(c.Def.AccessOf().Read) {
				return nil, nil, fmt.Errorf("no space %s: %w", filter.FormatUUID(*space), api.ErrNotFound)
			}
			return nil, nil, fmt.Errorf("writing in this space needs %s: %w", need, api.ErrDenied)
		}
		return space, nil, nil
	case data.ScopeUser:
		if space != nil {
			return nil, nil, fmt.Errorf("%s.%s holds a person's rows, in no space: %w", c.App, c.Def.Name, api.ErrInvalid)
		}
		if w.user == nil {
			return nil, nil, fmt.Errorf("only a person has rows of %s.%s: %w", c.App, c.Def.Name, api.ErrDenied)
		}
		return nil, w.user, nil
	}
	if space != nil {
		return nil, nil, fmt.Errorf("%s.%s is global, in no space: %w", c.App, c.Def.Name, api.ErrInvalid)
	}
	l, err := t.d.levelOn(ctx, w, data.AppURI(c.App))
	if err != nil {
		return nil, nil, err
	}
	if l < need {
		return nil, nil, fmt.Errorf("adding to %s.%s needs %s on %s: %w", c.App, c.Def.Name, need, data.AppURI(c.App), api.ErrDenied)
	}
	return nil, nil, nil
}

func scopeKey(s data.Scope, space, user *[16]byte) string {
	switch {
	case s == data.ScopeSpace && space != nil:
		return ids.Hex(*space)
	case s == data.ScopeUser && user != nil:
		return ids.Hex(*user)
	}
	return ""
}

func (t *wtx) insertRow(ctx context.Context, c *Collection, w who, space *[16]byte, vals api.Values) (*data.Row, error) {
	space, user, err := t.rowScope(ctx, c, w, space)
	if err != nil {
		return nil, err
	}
	for name := range vals {
		if c.Def.Field(name) == nil {
			return nil, fmt.Errorf("%s.%s has no field %s: %w", c.App, c.Def.Name, name, api.ErrInvalid)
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
	norm := api.Values{}
	changes := map[string]any{}
	for i := range c.Def.Fields {
		f := &c.Def.Fields[i]
		v, set := vals[f.Name]
		if f.Type == "sequence" {
			if set && v != nil {
				return nil, fmt.Errorf("%s is a sequence, which the store numbers: %w", f.Name, api.ErrInvalid)
			}
			per := seqPer(f, &c.Def)
			scope := scopeKey(per, space, user)
			if f.Group != "" {
				gv, ok := vals[f.Group]
				if !ok || gv == nil {
					return nil, fmt.Errorf("%s numbers per %s, which is not set: %w", f.Name, f.Group, api.ErrInvalid)
				}
				ngv, err := c.Def.Field(f.Group).Normalize(gv)
				if err != nil {
					return nil, err
				}
				if ngv == nil {
					return nil, fmt.Errorf("%s numbers per %s, which is not set: %w", f.Name, f.Group, api.ErrInvalid)
				}
				scope = "g:" + fmt.Sprint(ngv)
			}
			var n int64
			if err := t.tx.QueryRow(ctx, `INSERT INTO magpie.sequences (app, collection, field, scope_key, value) VALUES ($1, $2, $3, $4, 1)
				ON CONFLICT (app, collection, field, scope_key) DO UPDATE SET value = magpie.sequences.value + 1 RETURNING value`,
				c.App, c.Def.Name, f.Name, scope).Scan(&n); err != nil {
				return nil, err
			}
			cols = append(cols, quote(f.Name))
			params = append(params, a.add(n))
			continue
		}
		if !set && len(f.Default) > 0 {
			if v, err = data.DecodeJSON(f.Default); err != nil {
				return nil, err
			}
		}
		nv, err := f.Normalize(v)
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
		norm[f.Name] = nv
		changes[f.Name] = map[string]any{"a": v}
		cols = append(cols, quote(f.Name))
		params = append(params, a.add(nv)+"::"+f.SQLType())
	}
	if err := t.checkRefs(ctx, c, norm, func(name string) bool { _, ok := norm[name]; return ok }); err != nil {
		return nil, err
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
	if c.Def.ScopeOf() == data.ScopeGlobal && !c.Def.IsLog() {
		if _, err := t.tx.Exec(ctx, "INSERT INTO magpie.owners (resource, principal) VALUES ($1, $2) ON CONFLICT DO NOTHING",
			RowURI(c.App, c.Def.Name, r.ID), w.by()); err != nil {
			return nil, err
		}
	}
	t.record(c, "insert", r)
	if err := t.history(ctx, c, w, "insert", r.Rev, r.ID, changes); err != nil {
		return nil, err
	}
	return r, nil
}

// checkRefs holds reference fields to rows that exist: each field with a
// collection, whose value is set and changed, names a live row of it.
func (t *wtx) checkRefs(ctx context.Context, c *Collection, vals api.Values, changed func(name string) bool) error {
	for i := range c.Def.Fields {
		f := &c.Def.Fields[i]
		if f.Type != "ref" || f.Collection == "" || !changed(f.Name) {
			continue
		}
		v, set := vals[f.Name]
		if !set || v == nil {
			continue
		}
		nv, err := f.Normalize(v)
		if err != nil {
			return err
		}
		s, _ := nv.(string)
		if s == "" {
			continue
		}
		_, idText, err := filter.ParseReference(s)
		if err != nil {
			return fmt.Errorf("%s: %v: %w", f.Name, err, api.ErrInvalid)
		}
		id, ok := filter.ParseUUID(idText)
		if !ok {
			return fmt.Errorf("%s: %q names no row: %w", f.Name, s, api.ErrInvalid)
		}
		tc, err := t.d.Collection(ctx, c.App, f.Collection)
		if err != nil {
			return err
		}
		q := "SELECT 1 FROM " + tc.Table + " WHERE id = $1"
		if tc.Def.Trash {
			q += " AND deleted_at IS NULL"
		}
		q += " FOR KEY SHARE"
		var one int
		err = t.tx.QueryRow(ctx, q, id).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%s names %s, which isn't in %s: %w", f.Name, s, f.Collection, api.ErrNotFound)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// ---- update

// lock reads a row for a write, locked, and checks the caller may read
// it (else it is not found) and holds need on it.
func (t *wtx) lock(ctx context.Context, c *Collection, w who, id [16]byte, need api.Level) (*data.Row, error) {
	return t.lockAs(ctx, c, w, id, need, false)
}

// lockAs is lock, without the caller's level checks when trusted: a delete
// that follows references acts for a caller who already held delete on the
// row that led it here.
func (t *wtx) lockAs(ctx context.Context, c *Collection, w who, id [16]byte, need api.Level, trusted bool) (*data.Row, error) {
	rows, err := t.tx.Query(ctx, "SELECT "+c.columns("")+" FROM "+c.Table+" WHERE id = $1 FOR UPDATE", id)
	if err != nil {
		return nil, err
	}
	got, err := c.scan(rows)
	if err != nil {
		return nil, err
	}
	notFound := fmt.Errorf("no row %s in %s.%s: %w", filter.FormatUUID(id), c.App, c.Def.Name, api.ErrNotFound)
	if len(got) == 0 {
		return nil, notFound
	}
	r := &got[0]
	if trusted {
		return r, nil
	}
	l, err := t.d.rowLevel(ctx, c, w, r.Space, r.User, r.ID)
	if err != nil {
		return nil, err
	}
	if l < data.Level(c.Def.AccessOf().Read) {
		return nil, notFound
	}
	if l < need {
		return nil, fmt.Errorf("this needs %s on the row: %w", need, api.ErrDenied)
	}
	return r, nil
}

func checkRev(r *data.Row, want *uint64) error {
	if want != nil && *want != r.Rev {
		return fmt.Errorf("the row is at revision %d, not %d: %w", r.Rev, *want, api.ErrConflict)
	}
	return nil
}

func (t *wtx) update(ctx context.Context, u data.Update) (data.Result, error) {
	c, w, err := t.target(ctx, u.Collection)
	if err != nil {
		return data.Result{}, err
	}
	r, err := t.updateRow(ctx, c, w, u.ID, u.Patch, u.Ops, u.IfRev)
	return data.Result{Collection: u.Collection, Row: r}, err
}

func (t *wtx) updateRow(ctx context.Context, c *Collection, w who, id [16]byte, patch api.Values, ops []data.FieldOp, ifRev *uint64) (*data.Row, error) {
	return t.updateRowAs(ctx, c, w, id, patch, ops, ifRev, false)
}

// updateRowAs is updateRow, without the caller's level checks when trusted,
// for a write a delete that follows references makes on its behalf.
func (t *wtx) updateRowAs(ctx context.Context, c *Collection, w who, id [16]byte, patch api.Values, ops []data.FieldOp, ifRev *uint64, trusted bool) (*data.Row, error) {
	if c.Def.IsLog() {
		return nil, fmt.Errorf("the rows of a log are only appended: %w", api.ErrInvalid)
	}
	old, err := t.lockAs(ctx, c, w, id, data.Level(c.Def.AccessOf().Write), trusted)
	if err != nil {
		return nil, err
	}
	if old.DeletedAt != nil && !trusted {
		return nil, fmt.Errorf("the row %s is in the trash; restore it first: %w", filter.FormatUUID(id), api.ErrNotFound)
	}
	if err := checkRev(old, ifRev); err != nil {
		return nil, err
	}
	next := api.Values{}
	for k, v := range old.Values {
		next[k] = v
	}
	groups := map[string]string{}
	for i := range c.Def.Fields {
		f := &c.Def.Fields[i]
		if f.Type == "sequence" && f.Group != "" {
			groups[f.Group] = f.Name
		}
	}
	for name, v := range patch {
		f := c.Def.Field(name)
		if f == nil {
			return nil, fmt.Errorf("%s.%s has no field %s: %w", c.App, c.Def.Name, name, api.ErrInvalid)
		}
		if f.Type == "sequence" {
			return nil, fmt.Errorf("%s is a sequence, which the store numbers: %w", name, api.ErrInvalid)
		}
		if seq, ok := groups[name]; ok {
			return nil, fmt.Errorf("%s groups %s's numbers and can't change: %w", name, seq, api.ErrInvalid)
		}
		next[name] = v
	}
	for _, op := range ops {
		f := c.Def.Field(op.Field)
		if f == nil {
			return nil, fmt.Errorf("%s.%s has no field %s: %w", c.App, c.Def.Name, op.Field, api.ErrInvalid)
		}
		if _, both := patch[op.Field]; both {
			return nil, fmt.Errorf("%s is in both patch and ops: %w", op.Field, api.ErrInvalid)
		}
		if seq, ok := groups[op.Field]; ok {
			return nil, fmt.Errorf("%s groups %s's numbers and can't change: %w", op.Field, seq, api.ErrInvalid)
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
	changedRefs := map[string]bool{}
	for i := range c.Def.Fields {
		f := &c.Def.Fields[i]
		if f.Type == "sequence" {
			continue
		}
		nv, err := f.Normalize(next[f.Name])
		if err != nil {
			return nil, err
		}
		ov, _ := f.Normalize(old.Values[f.Name])
		if reflect.DeepEqual(nv, ov) {
			continue
		}
		if f.Collection != "" {
			changedRefs[f.Name] = true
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
			sets = append(sets, quote(f.Name)+" = "+a.add(nv)+"::"+f.SQLType())
		}
	}
	if len(sets) == 0 {
		return old, nil
	}
	if err := t.checkRefs(ctx, c, next, func(name string) bool { return changedRefs[name] }); err != nil {
		return nil, err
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
func checkTransition(f *data.FieldDef, old, nw api.Value) error {
	if f.Type != "enum" || f.Transitions == nil || old == nil {
		return nil
	}
	from, _ := old.(string)
	to, _ := nw.(string)
	if from == to {
		return nil
	}
	if nw != nil && data.Contains(f.Transitions[from], to) {
		return nil
	}
	if nw == nil {
		to = "null"
	}
	return fmt.Errorf("%s cannot go from %s to %s: %w", f.Name, from, to, api.ErrInvalid)
}

func applyOp(f *data.FieldDef, old api.Value, op data.FieldOp) (api.Value, error) {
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
	case "max":
		switch f.Type {
		case "integer":
			n, ok := intOf(op.Value)
			if !ok {
				return nil, bad("it takes an integer")
			}
			if old == nil {
				return n, nil
			}
			o, ok := intOf(old)
			if !ok {
				return nil, bad("the field is not a number")
			}
			if n > o {
				return n, nil
			}
			return o, nil
		case "number":
			n, ok := floatOf(op.Value)
			if !ok {
				return nil, bad("it takes a number")
			}
			if old == nil {
				return n, nil
			}
			o, ok := floatOf(old)
			if !ok {
				return nil, bad("the field is not a number")
			}
			if n > o {
				return n, nil
			}
			return o, nil
		case "datetime":
			nv, err := f.Normalize(op.Value)
			if err != nil || nv == nil {
				return nil, bad("it takes an instant")
			}
			if old == nil {
				return nv, nil
			}
			ov, err := f.Normalize(old)
			if err != nil || ov == nil {
				return nil, bad("the field is not an instant")
			}
			nt, ot := nv.(time.Time), ov.(time.Time)
			if nt.After(ot) {
				return nt, nil
			}
			return ot, nil
		}
		return nil, bad("only numbers and instants take max")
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
			all = all && data.Contains(u, n)
		}
		if all {
			return true
		}
	}
	return false
}

func (t *wtx) upsert(ctx context.Context, u data.Upsert) (data.Result, bool, error) {
	c, w, err := t.target(ctx, u.Collection)
	if err != nil {
		return data.Result{}, false, err
	}
	r, inserted, err := t.upsertRow(ctx, c, w, u.Space, u.On, u.Values)
	return data.Result{Collection: u.Collection, Row: r}, inserted, err
}

func (t *wtx) upsertRow(ctx context.Context, c *Collection, w who, space *[16]byte, on []string, vals api.Values) (*data.Row, bool, error) {
	if c.Def.IsLog() {
		return nil, false, fmt.Errorf("the rows of a log are only appended: %w", api.ErrInvalid)
	}
	if len(on) == 0 || !c.uniqueOn(on) {
		return nil, false, fmt.Errorf("upsert on %s, which is no unique key of %s.%s: %w", strings.Join(on, ", "), c.App, c.Def.Name, api.ErrInvalid)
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
	switch c.Def.ScopeOf() {
	case data.ScopeSpace:
		conds = append(conds, "space_id = "+a.add(*sp)+"::uuid")
	case data.ScopeUser:
		conds = append(conds, "user_id = "+a.add(*user)+"::uuid")
	}
	conds = append(conds, "deleted_at IS NULL")
	for _, name := range on {
		f := c.Def.Field(name)
		nv, err := f.Normalize(vals[name])
		if err != nil {
			return nil, false, err
		}
		if nv == nil {
			return nil, false, fmt.Errorf("upsert needs a value for %s: %w", name, api.ErrInvalid)
		}
		col, p := quote(name), a.add(nv)+"::"+f.SQLType()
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
		if !data.Contains(on, k) {
			patch[k] = v
		}
	}
	r, err := t.updateRow(ctx, c, w, id, patch, nil, nil)
	return r, false, err
}

// ---- delete, restore

func (t *wtx) delete(ctx context.Context, del data.Delete) (data.Result, error) {
	c, w, err := t.target(ctx, del.Collection)
	if err != nil {
		return data.Result{}, err
	}
	return t.deleteRow(ctx, c, w, del.ID, del.Purge, del.IfRev, false, 0)
}

// deleteRow deletes a row, to the trash or for good. A delete for good
// follows the references to it first; trusted skips the caller's level
// checks, for rows a cascade or a set-null reached from a delete the
// caller was allowed to make.
func (t *wtx) deleteRow(ctx context.Context, c *Collection, w who, id [16]byte, purge bool, ifRev *uint64, trusted bool, depth int) (data.Result, error) {
	need := data.Level(c.Def.AccessOf().Delete)
	if purge {
		need = api.LevelManage
	}
	old, err := t.lockAs(ctx, c, w, id, need, trusted)
	if err != nil {
		return data.Result{}, err
	}
	if err := checkRev(old, ifRev); err != nil {
		return data.Result{}, err
	}
	res := data.Result{Collection: data.Ref{Namespace: c.App, Name: c.Def.Name}}
	if c.Def.Trash && !purge {
		if old.DeletedAt != nil {
			res.Row = old
			return res, nil
		}
		rows, err := t.tx.Query(ctx, "UPDATE "+c.Table+" SET deleted_at = now(), rev = rev + 1, updated_at = now(), updated_by = $2 WHERE id = $1 RETURNING "+
			c.columns(""), id, w.by())
		if err != nil {
			return res, err
		}
		got, err := c.scan(rows)
		if err != nil {
			return res, err
		}
		res.Row = &got[0]
		t.record(c, "delete", res.Row)
		return res, t.history(ctx, c, w, "delete", res.Row.Rev, id, map[string]any{"deletedAt": map[string]any{"a": *res.Row.DeletedAt}})
	}
	if err := t.follow(ctx, c, w, id, depth); err != nil {
		return res, err
	}
	if _, err := t.tx.Exec(ctx, "DELETE FROM "+c.Table+" WHERE id = $1", id); err != nil {
		return res, err
	}
	if c.Def.ScopeOf() == data.ScopeGlobal {
		uri := RowURI(c.App, c.Def.Name, id)
		for _, q := range []string{"DELETE FROM magpie.grants WHERE resource = $1", "DELETE FROM magpie.owners WHERE resource = $1",
			"DELETE FROM magpie.parents WHERE resource = $1 OR parent = $1"} {
			if _, err := t.tx.Exec(ctx, q, uri); err != nil {
				return res, err
			}
		}
	}
	op := "delete"
	if purge || old.DeletedAt != nil {
		op = "purge"
	}
	res.Row = old
	t.record(c, op, old)
	return res, nil
}

// MaxFollow is how many rows one delete for good reaches through
// references, and MaxFollowDepth how deep they may nest.
const (
	MaxFollow      = 10000
	MaxFollowDepth = 32
)

// follow does what the references to a row do when it is removed for
// good: cascade removes the referring rows, set null clears the field, and
// restrict refuses the removal.
func (t *wtx) follow(ctx context.Context, c *Collection, w who, id [16]byte, depth int) error {
	if depth > MaxFollowDepth {
		return fmt.Errorf("the delete reaches too many rows: %w", api.ErrInvalid)
	}
	defs, err := t.d.Declared(ctx, c.App)
	if err != nil {
		return err
	}
	for _, def := range defs {
		d := newCollection(c.App, def)
		for i := range d.Def.Fields {
			f := &d.Def.Fields[i]
			if f.Type != "ref" || f.Collection != c.Def.Name {
				continue
			}
			uri := f.To + "://" + ids.Hex(id)
			switch f.OnDeleteOf() {
			case "restrict":
				var n int64
				if err := t.tx.QueryRow(ctx, "SELECT count(*) FROM "+d.Table+" WHERE "+quote(f.Name)+" = $1 AND id <> $2", uri, id).Scan(&n); err != nil {
					return err
				}
				if n > 0 {
					return fmt.Errorf("%d rows of %s.%s still refer to it: %w", n, d.App, d.Def.Name, api.ErrConflict)
				}
			case "setNull":
				rows, err := t.tx.Query(ctx, "SELECT id FROM "+d.Table+" WHERE "+quote(f.Name)+" = $1 AND id <> $2 FOR UPDATE", uri, id)
				if err != nil {
					return err
				}
				got, err := pgx.CollectRows(rows, pgx.RowTo[[16]byte])
				if err != nil {
					return err
				}
				for _, rid := range got {
					t.followed++
					if t.followed > MaxFollow {
						return fmt.Errorf("the delete reaches too many rows: %w", api.ErrInvalid)
					}
					if _, err := t.updateRowAs(ctx, d, w, rid, api.Values{f.Name: nil}, nil, nil, true); err != nil && !errors.Is(err, api.ErrNotFound) {
						return err
					}
				}
			case "cascade":
				rows, err := t.tx.Query(ctx, "SELECT id FROM "+d.Table+" WHERE "+quote(f.Name)+" = $1 AND id <> $2", uri, id)
				if err != nil {
					return err
				}
				got, err := pgx.CollectRows(rows, pgx.RowTo[[16]byte])
				if err != nil {
					return err
				}
				for _, rid := range got {
					t.followed++
					if t.followed > MaxFollow {
						return fmt.Errorf("the delete reaches too many rows: %w", api.ErrInvalid)
					}
					// A row another path of this delete already removed is gone, not missing.
					if _, err := t.deleteRow(ctx, d, w, rid, true, nil, true, depth+1); err != nil && !errors.Is(err, api.ErrNotFound) {
						return err
					}
				}
			}
		}
	}
	return nil
}

func (t *wtx) restore(ctx context.Context, rs data.Restore) (data.Result, error) {
	c, w, err := t.target(ctx, rs.Collection)
	if err != nil {
		return data.Result{}, err
	}
	old, err := t.lock(ctx, c, w, rs.ID, data.Level(c.Def.AccessOf().Delete))
	if err != nil {
		return data.Result{}, err
	}
	res := data.Result{Collection: rs.Collection, Row: old}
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

// Import inserts or upserts up to 500 rows, each on its own: a row that
// fails is reported by index and the rest commit.
func (d *Data) Import(ctx context.Context, a api.Actor, im data.Import) (data.ImportResult, error) {
	var out data.ImportResult
	if len(im.Rows) > data.MaxImport {
		return out, fmt.Errorf("an import has at most %d rows: %w", data.MaxImport, api.ErrInvalid)
	}
	_, err := d.write(ctx, a, "", "import", nil, func(ctx context.Context, t *wtx) ([]data.Result, error) {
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
				out.Failed = append(out.Failed, data.ImportFailure{Index: i, Err: writeErr(err)})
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
