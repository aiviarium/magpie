package issues

import (
	"math/rand/v2"
	"slices"
	"testing"
)

func TestBetween(t *testing.T) {
	for _, c := range []struct{ a, b string }{
		{"", ""}, {"", "V"}, {"V", ""}, {"V", "W"}, {"V", "V1"}, {"1", "2"}, {"", "1"}, {"", "01"},
		{"z", ""}, {"zz", ""}, {"Vz", "W"}, {"a0V", "a1"},
	} {
		r := Between(c.a, c.b)
		if !validRank(r) || r <= c.a || (c.b != "" && r >= c.b) {
			t.Errorf("Between(%q, %q) = %q", c.a, c.b, r)
		}
	}
}

// Inserting anywhere, again and again, keeps every rank valid, distinct
// and in the order of the inserts' places, and short.
func TestBetweenKeepsOrder(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	var ranks []string
	for i := range 3000 {
		at := rng.IntN(len(ranks) + 1)
		switch i % 3 { // the top and the bottom are where boards add most
		case 0:
			at = 0
		case 1:
			at = len(ranks)
		}
		a, b := "", ""
		if at > 0 {
			a = ranks[at-1]
		}
		if at < len(ranks) {
			b = ranks[at]
		}
		r := Between(a, b)
		if !validRank(r) || r <= a || (b != "" && r >= b) {
			t.Fatalf("Between(%q, %q) = %q", a, b, r)
		}
		ranks = slices.Insert(ranks, at, r)
	}
	if !slices.IsSorted(ranks) {
		t.Fatal("the ranks are out of order")
	}
	longest := 0
	for _, r := range ranks {
		longest = max(longest, len(r))
	}
	if longest > 64 {
		t.Fatalf("a rank grew to %d digits", longest)
	}
}
