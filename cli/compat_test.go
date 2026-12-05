package cli

import (
	"crypto/sha256"
	"slices"
	"strings"
	"testing"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/compat"
	"github.com/aiviarium/sparrow/go/schema"

	"github.com/aiviarium/magpie/interfaces"
)

// annotated is a schema whose facets implement documents the hub holds,
// each given as [hash, name, version], with the hub's annotation of them.
func annotated(facets ...[3]any) *schema.Schema {
	s := &schema.Schema{}
	b := cbor.AppendMapHead(nil, len(facets))
	for i, f := range facets {
		h := f[0].([]byte)
		s.Facets = append(s.Facets, schema.Facet{ID: uint64(i + 1), Name: f[1].(string), Implements: h})
		b = cbor.AppendBytes(b, h)
		b = cbor.AppendArrayHead(b, 2)
		b = cbor.AppendText(b, f[1].(string))
		b = cbor.AppendText(b, f[2].(string))
	}
	s.Annotations = schema.Annotations{compat.InterfacesAnnotation: b}
	return s
}

func TestServerProblems(t *testing.T) {
	d := interfaces.Server
	other := func(s string) []byte { x := sha256.Sum256([]byte(s)); return x[:] }
	minor := func(v string) string {
		maj, _, _ := strings.Cut(d.Version, ".")
		return maj + "." + v
	}
	for _, c := range []struct {
		name   string
		schema *schema.Schema
		want   []compat.Kind
	}{
		{"the document it was built with", annotated([3]any{d.Hash(), d.Name, d.Version}), nil},
		{"nothing served: left to the command", &schema.Schema{}, nil},
		{"a newer minor, by the hub's annotation", annotated([3]any{other("newer"), d.Name, minor("99.0")}), nil},
		{"a newer major", annotated([3]any{other("major"), d.Name, "99.0.0"}), []compat.Kind{compat.NewerMajor}},
		{"a newer major beside the one it uses", annotated([3]any{d.Hash(), d.Name, d.Version}, [3]any{other("major"), d.Name, "99.0.0"}), nil},
	} {
		var got []compat.Kind
		for _, p := range serverProblems(c.schema) {
			got = append(got, p.Kind)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
