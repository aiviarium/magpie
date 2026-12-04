package gen

import (
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/schema"
)

// TestFresh fails when vectors/ or docs/ differ from what the definitions
// generate. Run go run ./cmd/gen in interfaces/ to update them.
func TestFresh(t *testing.T) {
	want, err := Files()
	if err != nil {
		t.Fatal(err)
	}
	have, err := Read("../..")
	if err != nil {
		t.Fatal(err)
	}
	if stale := Stale(want, have); len(stale) > 0 {
		t.Fatalf("generated files are stale; run go run ./cmd/gen in interfaces/:\n  %s", strings.Join(stale, "\n  "))
	}
}

func TestCompatibleCatchesBreaks(t *testing.T) {
	want, err := Files()
	if err != nil {
		t.Fatal(err)
	}
	if err := Compatible(want); err != nil {
		t.Fatalf("the current files are not compatible with themselves: %v", err)
	}
	gone := map[string][]byte{"vectors/rookery.gone@1.json": []byte("{}")}
	if err := Compatible(gone); err == nil || !strings.Contains(err.Error(), "gone") {
		t.Fatalf("a dropped interface passes: %v", err)
	}
}

func TestDiag(t *testing.T) {
	for _, c := range []struct {
		hex  []byte
		want string
	}{
		{[]byte{0x83, 0x01, 0x20, 0x61, 0x61}, `[1, -1, "a"]`},
		{[]byte{0xa1, 0x01, 0xf5}, `{1: true}`},
		{[]byte{0xc1, 0x1a, 0x00, 0x00, 0x00, 0x01}, `1(1)`},
		{[]byte{0xf6}, `null`},
	} {
		got, err := Diag(c.hex)
		if err != nil || got != c.want {
			t.Errorf("Diag(%x) = %q, %v; want %q", c.hex, got, err, c.want)
		}
	}
}

// TestVectorsCheck reads the vectors back the way another implementation
// would, with Sparrow's decoders and checks.
func TestVectorsCheck(t *testing.T) {
	files, err := Files()
	if err != nil {
		t.Fatal(err)
	}
	d := cbor.NewDecoder(files["vectors/interfaces.cbor"])
	n, err := d.ArrayHead()
	if err != nil || n != len(interfaces.All()) {
		t.Fatalf("interfaces.cbor: %d items, %v", n, err)
	}
	for i := 0; i < n; i++ {
		b, err := d.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		iface, err := schema.DecodeInterface(b)
		if err == nil {
			err = iface.Validate()
		}
		if err != nil {
			t.Fatalf("interfaces.cbor item %d: %v", i, err)
		}
	}
	for _, def := range interfaces.All() {
		var f File
		if err := json.Unmarshal(files[vectorPath(def)], &f); err != nil {
			t.Fatal(err)
		}
		var iface *schema.Interface
		for _, v := range f.Vectors {
			raw, _ := hex.DecodeString(v.CBOR)
			switch v.Type {
			case "interface":
				iface, err = schema.DecodeInterface(raw)
				if err != nil {
					t.Fatal(err)
				}
				h, _ := iface.Hash()
				if hex.EncodeToString(h) != v.Hash {
					t.Fatalf("%s: hash differs", v.Name)
				}
			case "facet":
				fc, err := schema.DecodeFacet(raw)
				if err != nil {
					t.Fatal(err)
				}
				if got := schema.Conforms(fc, iface) == nil; got != *v.Conforms {
					t.Fatalf("%s: conforms %v, want %v", v.Name, got, *v.Conforms)
				}
			}
		}
	}
}

// An interface that takes a method out lists its ID as retired, and its
// earlier documents stay compatible predecessors, so hosts that implement
// them still link: rookery.host 1.7.0 had Terminals.update and
// Terminals.connect.
func TestRetiredIDsKeepPredecessors(t *testing.T) {
	prev, err := interfaces.Previous()
	if err != nil {
		t.Fatal(err)
	}
	var old *schema.Interface
	for _, p := range prev {
		if p.Name == "rookery.host" && p.Version == "1.7.0" {
			old = p
		}
	}
	if old == nil {
		t.Fatal("rookery.host 1.7.0 is not among the earlier documents")
	}
	cur := interfaces.Host
	if err := schema.Compatible(asFacet(old, nil), asFacet(cur.Interface(), cur.Retired())); err != nil {
		t.Fatalf("with its retired IDs: %v", err)
	}
	if err := schema.Compatible(asFacet(old, nil), asFacet(cur.Interface(), nil)); err == nil {
		t.Fatal("dropping a method without retiring it passes")
	}
}
