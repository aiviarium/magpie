package data

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aiviarium/magpie/data"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/filter"
	"github.com/aiviarium/magpie/internal/ids"
	"github.com/aiviarium/magpie/pg/pgtest"
	"github.com/aiviarium/magpie/pg/store"
	"github.com/aiviarium/magpie/seal"
)

// The filter's recordings (platform/filter/testdata) replayed in SQL:
// what the in-memory matcher matches, Postgres matches too, and the
// recorded orders hold.

func openData(t *testing.T) (context.Context, *store.Store, *Data) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	kb := make([]byte, 32)
	_, _ = rand.Read(kb)
	key, _ := seal.NewKey(kb)
	st, err := store.Open(ctx, store.Options{URL: pgtest.URL(t), Key: key})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	d, err := New(Options{Pool: st.Pool(), Platform: st, Signals: st})
	if err != nil {
		t.Fatal(err)
	}
	return ctx, st, d
}

type sqlRecording struct {
	Collection map[string]any
	Rows       []map[string]any
	Cases      []struct {
		Where   any
		Matches []any
	}
	Invalid []any
	Orders  []struct {
		OrderBy []any
		Titles  []string
	}
}

func loadRecording(t *testing.T, name string) sqlRecording {
	t.Helper()
	b, err := os.ReadFile("../../filter/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	v, err := data.DecodeJSON(b)
	if err != nil {
		t.Fatal(err)
	}
	m := v.(map[string]any)
	var r sqlRecording
	r.Collection = m["collection"].(map[string]any)
	for _, x := range m["rows"].([]any) {
		r.Rows = append(r.Rows, x.(map[string]any))
	}
	for _, x := range m["cases"].([]any) {
		c := x.(map[string]any)
		r.Cases = append(r.Cases, struct {
			Where   any
			Matches []any
		}{c["where"], c["matches"].([]any)})
	}
	r.Invalid, _ = m["invalid"].([]any)
	if os, ok := m["orders"].([]any); ok {
		for _, x := range os {
			o := x.(map[string]any)
			var titles []string
			for _, s := range o["titles"].([]any) {
				titles = append(titles, s.(string))
			}
			r.Orders = append(r.Orders, struct {
				OrderBy []any
				Titles  []string
			}{o["orderBy"].([]any), titles})
		}
	}
	return r
}

// replaySQL installs a recording's collection, writes its rows as they
// are and runs its cases; key names a row in matches.
func replaySQL(t *testing.T, name, key string) {
	ctx, _, d := openData(t)
	rec := loadRecording(t, name)
	def := rec.Collection
	if def["name"] == nil {
		def["name"] = "rec"
	}
	for _, x := range def["fields"].([]any) {
		// The recordings' vectors have two dimensions, which the Rust
		// store did not need declared.
		if f := x.(map[string]any); f["type"] == "vector" && f["dimensions"] == nil {
			f["dimensions"] = 2
		}
	}
	manifest, _ := json.Marshal(map[string]any{"collections": []any{def}})
	if err := d.Install(ctx, "vec", mustDecl(string(manifest))); err != nil {
		t.Fatal(err)
	}
	c, err := d.Collection(ctx, "vec", def["name"].(string))
	if err != nil {
		t.Fatal(err)
	}
	idOf := map[string][16]byte{}
	nameOf := map[[16]byte]string{}
	uuidOf := func(v any) any {
		if v == nil {
			return nil
		}
		s := v.(string)
		if id, ok := filter.ParseUUID(s); ok {
			return id
		}
		if _, ok := idOf[s]; !ok {
			idOf[s] = ids.New()
		}
		return idOf[s]
	}
	for _, row := range rec.Rows {
		id := uuidOf(row["id"]).([16]byte)
		nameOf[id] = fmt.Sprint(row[key])
		var a args
		cols := []string{"id", "space_id", "user_id", "created_at", "created_by"}
		vals := []string{a.add(id), a.add(uuidOf(row["spaceId"])) + "::uuid", a.add(uuidOf(row["userId"])) + "::uuid",
			"coalesce(" + a.add(row["createdAt"]) + "::timestamptz, now())", a.add(strOr(row["createdBy"]))}
		if c.Def.IsLog() {
			cols = append(cols, "seq")
			vals = append(vals, a.add(row["seq"]))
		} else {
			cols = append(cols, "rev", "updated_at", "deleted_at")
			rev := row["rev"]
			if rev == nil {
				rev = int64(1)
			}
			vals = append(vals, a.add(rev), "coalesce("+a.add(row["updatedAt"])+"::timestamptz, now())", a.add(row["deletedAt"])+"::timestamptz")
		}
		for i := range c.Def.Fields {
			f := &c.Def.Fields[i]
			v := row[f.Name]
			if f.Type == "bytes" && v != nil {
				b, err := base64.StdEncoding.DecodeString(v.(string))
				if err != nil {
					t.Fatal(err)
				}
				v = b
			}
			var nv any
			if f.Type == "sequence" {
				nv = v
			} else if nv, err = f.Normalize(v); err != nil {
				t.Fatalf("%s of %v: %v", f.Name, row[key], err)
			}
			cols = append(cols, quote(f.Name))
			vals = append(vals, a.add(nv)+"::"+f.SQLType())
		}
		if _, err := d.o.Pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", c.Table, strings.Join(cols, ", "), strings.Join(vals, ", ")), a...); err != nil {
			t.Fatal(err)
		}
	}
	ref := data.Ref{Namespace: "vec", Name: c.Def.Name}
	// Here createdBy is the principal that wrote the row, never null and
	// not a uuid, so the recorded cases that rely on the Rust store's
	// nullable uuid are left out.
	byUUID := func(w any) bool {
		s := show(w)
		return strings.Contains(s, `"createdBy":null`) || strings.Contains(s, `"createdBy":"not-a-uuid"`)
	}
	for _, cs := range rec.Cases {
		if byUUID(cs.Where) {
			continue
		}
		p, err := d.Find(ctx, api.System, data.Query{Collection: ref, Where: cs.Where, Limit: data.MaxLimit})
		if err != nil {
			t.Errorf("%s: %v", show(cs.Where), err)
			continue
		}
		in := map[string]bool{}
		for _, r := range p.Rows {
			in[nameOf[r.ID]] = true
		}
		var got, want []string
		for _, r := range rec.Rows {
			if in[fmt.Sprint(r[key])] {
				got = append(got, fmt.Sprint(r[key]))
			}
		}
		for _, m := range cs.Matches {
			want = append(want, fmt.Sprint(m))
		}
		sort.Strings(got)
		sort.Strings(want)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s: got %v, want %v", show(cs.Where), got, want)
		}
		if n, err := d.Count(ctx, api.System, data.Query{Collection: ref, Where: cs.Where}); err != nil || int(n) != len(want) {
			t.Errorf("%s: count %d, %v", show(cs.Where), n, err)
		}
	}
	for _, w := range rec.Invalid {
		if byUUID(w) {
			continue
		}
		if _, err := d.Find(ctx, api.System, data.Query{Collection: ref, Where: w}); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("%s: %v", show(w), err)
		}
	}
	for _, o := range rec.Orders {
		if len(o.OrderBy) == 0 {
			// The recording's default order is the Rust store's; here it
			// is the id's.
			continue
		}
		var order []data.Order
		for _, x := range o.OrderBy {
			switch v := x.(type) {
			case string:
				order = append(order, data.Order{Field: v})
			case []any:
				order = append(order, data.Order{Field: v[0].(string), Descending: v[1] == "desc"})
			}
		}
		p, err := d.Find(ctx, api.System, data.Query{Collection: ref, OrderBy: order})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range p.Rows {
			got = append(got, nameOf[r.ID])
		}
		if strings.Join(got, ",") != strings.Join(o.Titles, ",") {
			t.Errorf("order %v: got %v, want %v", o.OrderBy, got, o.Titles)
		}
	}
}

func strOr(v any) string {
	s, _ := v.(string)
	return s
}

func show(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestRecordedFiltersInSQL(t *testing.T) { replaySQL(t, "filter.json", "title") }
func TestRecordedBinaryInSQL(t *testing.T)  { replaySQL(t, "binary.json", "id") }
func TestRecordedLogInSQL(t *testing.T)     { replaySQL(t, "log.json", "id") }
