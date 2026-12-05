package plain

import "testing"

func TestFromMarkdown(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"", ""},
		{"No markup at all", "No markup at all"},
		{"[Ada](user://0123) can you look?", "@Ada can you look?"},
		{"[@Ada](user://0123) can you look?", "@Ada can you look?"},
		{"See [the plan](https://example.test/plan) and [LP-1](issue://7).", "See the plan and LP-1."},
		{"A bare [](https://example.test/x) link", "A bare https://example.test/x link"},
		{"![the pad](https://example.test/pad.png) is built", "the pad is built"},
		{"[one](user://1) and [two](user://2)", "@one and @two"},
		{"Square [brackets] and (parentheses) stay", "Square [brackets] and (parentheses) stay"},
	} {
		if got := FromMarkdown(c.in); got != c.want {
			t.Errorf("FromMarkdown(%q) = %q; want %q", c.in, got, c.want)
		}
	}
}
