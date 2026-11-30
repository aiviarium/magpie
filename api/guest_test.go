package api

import "testing"

func TestGuestOf(t *testing.T) {
	for p, want := range map[string][2]string{
		"peer:otherhub/user:g1": {"otherhub", "g1"},
		"peer:a.example/user:x": {"a.example", "x"},
	} {
		hub, sub, ok := GuestOf(p)
		if !ok || hub != want[0] || sub != want[1] {
			t.Errorf("GuestOf(%q) = %q %q %v", p, hub, sub, ok)
		}
	}
	for _, p := range []string{"user:g1", "peer:otherhub", "peer:/user:g1", "peer:h/node:n", "peer:h/user:", "peer:h/user:a/b", "group:x"} {
		if _, _, ok := GuestOf(p); ok {
			t.Errorf("GuestOf(%q) is a guest", p)
		}
	}
}
