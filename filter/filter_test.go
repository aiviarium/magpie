package filter

import (
	"encoding/json"
	"os"
	"sort"
	"strings"
	"testing"
)

// recording is one of testdata/*.json: a collection, rows, filters
// with the rows they match, and filters that are refused. Package data
// replays the same recordings in SQL on Postgres.
type recording struct {
	Collection map[string]any   `json:"collection"`
	Rows       []map[string]any `json:"rows"`
	Cases      []struct {
		Where   any   `json:"where"`
		Matches []any `json:"matches"`
	} `json:"cases"`
	Invalid []any `json:"invalid"`
}

func load(t *testing.T, name string) recording {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var v recording
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.UseNumber()
	if err := d.Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// fieldsOf is the fields of a recorded collection, system fields as the
// recordings name them.
func fieldsOf(c map[string]any) Map {
	m := Map{"id": {Type: UUID}, "createdAt": {Type: Datetime}, "createdBy": {Type: UUID}}
	if c["kind"] == "log" {
		m["seq"] = Kind{Type: Integer}
	} else {
		m["updatedAt"] = Kind{Type: Datetime}
		m["updatedBy"] = Kind{Type: UUID}
		m["rev"] = Kind{Type: Integer}
	}
	switch c["scope"] {
	case nil, "space":
		m["spaceId"] = Kind{Type: UUID}
	case "user":
		m["userId"] = Kind{Type: UUID}
	}
	if c["trash"] == true && c["kind"] != "log" {
		m["deletedAt"] = Kind{Type: Datetime}
	}
	for _, x := range c["fields"].([]any) {
		f := x.(map[string]any)
		to, _ := f["to"].(string)
		var k Kind
		switch f["type"] {
		case "bytes":
			k.Type = Bytes
		case "vector":
			k.Type = Vector
		case "blob", "text", "longtext", "path":
			k.Type = Text
		case "richtext":
			k.Type = Richtext
		case "integer", "sequence":
			k.Type = Integer
		case "number":
			k.Type = Number
		case "boolean":
			k.Type = Boolean
		case "date":
			k.Type = Date
		case "datetime":
			k.Type = Datetime
		case "enum":
			k.Type = Enum
			for _, v := range f["values"].([]any) {
				k.Values = append(k.Values, v.(string))
			}
		case "json":
			k.Type = JSON
		case "ref":
			k = Kind{Type: Ref, To: to}
		case "refs":
			k = Kind{Type: Refs, To: to}
		}
		m[f["name"].(string)] = k
	}
	return m
}

func strs(l []any) []string {
	out := make([]string, len(l))
	for i, x := range l {
		out[i] = x.(string)
	}
	return out
}

func TestRecordedMatchesAgreeWithTheStore(t *testing.T) {
	v := load(t, "filter.json")
	fields := fieldsOf(v.Collection)
	if len(v.Cases) != 35 {
		t.Fatalf("%d cases", len(v.Cases))
	}
	for _, c := range v.Cases {
		f, err := Parse(fields, c.Where)
		if err != nil {
			t.Fatalf("%v: %v", c.Where, err)
		}
		var got []string
		for _, r := range v.Rows {
			if f.Match(r) {
				got = append(got, r["title"].(string))
			}
		}
		want := strs(c.Matches)
		sort.Strings(got)
		sort.Strings(want)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s: got %v, want %v", show(c.Where), got, want)
		}
	}
}

func TestRecordedInvalidFiltersAreRefused(t *testing.T) {
	v := load(t, "filter.json")
	fields := fieldsOf(v.Collection)
	if len(v.Invalid) != 10 {
		t.Fatalf("%d invalid", len(v.Invalid))
	}
	for _, w := range v.Invalid {
		if _, err := Parse(fields, w); err == nil {
			t.Errorf("%s was accepted", show(w))
		}
	}
}

func TestLimits(t *testing.T) {
	fields := Map{"title": {Type: Text}}
	nested := func(depth int) any {
		var w any = map[string]any{}
		for i := 0; i < depth; i++ {
			w = map[string]any{"not": w}
		}
		return w
	}
	ors := func(n int) any {
		l := make([]any, n)
		for i := range l {
			l[i] = map[string]any{"title": "x"}
		}
		return map[string]any{"or": l}
	}
	ins := func(n int) any {
		l := make([]any, n)
		for i := range l {
			l[i] = "x"
		}
		return map[string]any{"title": map[string]any{"in": l}}
	}
	for _, c := range []struct {
		w  any
		ok bool
	}{{nested(16), true}, {nested(17), false}, {ors(255), true}, {ors(256), false}, {ins(1000), true}, {ins(1001), false}} {
		if _, err := Parse(fields, c.w); (err == nil) != c.ok {
			t.Errorf("%.60s: err %v", show(c.w), err)
		}
	}
}

func TestReferencesAndValues(t *testing.T) {
	if r, err := NormalizeRef("abc", "user"); err != nil || r != "user://abc" {
		t.Fatal(r, err)
	}
	for _, r := range []string{"x", "User://x", "user://", "user://a b", "user://a\n"} {
		if _, err := NormalizeRef(r, ""); err == nil {
			t.Errorf("%q accepted", r)
		}
	}
	if _, err := NormalizeRef("env://x", "user"); err == nil {
		t.Error("env://x accepted as user")
	}
	a, _ := ParseDatetime("2025-12-24T08:30:00+02:00")
	b, _ := ParseDatetime("2025-12-24T06:30:00Z")
	if !a.Equal(b) {
		t.Error("offsets")
	}
	if v, err := Bind(Kind{Type: Integer}, 1.0); err != nil || v.Int != 1 {
		t.Error(v, err)
	}
	if _, err := Bind(Kind{Type: Integer}, 1.5); err == nil {
		t.Error("1.5 is an integer")
	}
	if _, err := Bind(Kind{Type: Richtext}, []any{}); err == nil {
		t.Error("[] is rich text")
	}
	v, err := Bind(Kind{Type: Refs, To: "user"}, []any{"abc", "user://abc"})
	if err != nil || len(v.Texts) != 1 || v.Texts[0] != "user://abc" {
		t.Error(v, err)
	}
	if !All().Match(map[string]any{}) {
		t.Error("All")
	}
}

func replay(t *testing.T, name string) {
	v := load(t, name)
	fields := fieldsOf(v.Collection)
	for _, c := range v.Cases {
		f, err := Parse(fields, c.Where)
		if err != nil {
			t.Fatalf("%s: %v", show(c.Where), err)
		}
		got := []string{}
		for _, r := range v.Rows {
			if f.Match(r) {
				got = append(got, r["id"].(string))
			}
		}
		if strings.Join(got, ",") != strings.Join(strs(c.Matches), ",") {
			t.Errorf("%s: got %v, want %v", show(c.Where), got, c.Matches)
		}
	}
	for _, w := range v.Invalid {
		if _, err := Parse(fields, w); err == nil {
			t.Errorf("%s was accepted", show(w))
		}
	}
}

func TestBinaryVectors(t *testing.T) { replay(t, "binary.json") }

func TestLogVectors(t *testing.T) {
	fields := fieldsOf(load(t, "log.json").Collection)
	if _, ok := fields["rev"]; ok {
		t.Fatal("a log has no rev")
	}
	replay(t, "log.json")
}
