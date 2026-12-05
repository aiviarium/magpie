package dyn

import (
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/aiviarium/rookery/platform/api"
)

func TestRoundTrip(t *testing.T) {
	at := time.Date(2026, 11, 29, 10, 0, 0, 123000000, time.UTC)
	in := map[string]any{
		"null": nil, "t": true, "i": int64(-7), "f": 1.0, "g": 2.5, "s": "hé",
		"b": []byte{0, 1, 2}, "at": at, "u": api.UUID{1, 2, 3},
		"l":      []any{int64(1), "x", []any{}},
		"dollar": map[string]any{"$b": "not bytes"},
		"inf":    math.Inf(1),
	}
	b, err := Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := Unmarshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("round trip:\n in  %#v\n out %#v\n json %s", in, out, b)
	}
	if _, err := Marshal(struct{}{}); err == nil {
		t.Fatal("a struct is a value")
	}
}
