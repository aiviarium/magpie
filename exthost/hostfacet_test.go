package exthost

import "testing"

func TestOwnKind(t *testing.T) {
	for kind, ok := range map[string]bool{"notes.reindex": true, "notes.a.b": true, "notes.": false, "notes": false,
		"other.reindex": false, "notesx.reindex": false} {
		if err := ownKind("notes", kind); (err == nil) != ok {
			t.Errorf("ownKind(notes, %q): %v", kind, err)
		}
	}
	if ownKind("", ".x") == nil {
		t.Error("a token of no plugin handles a kind")
	}
}
