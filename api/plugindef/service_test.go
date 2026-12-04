package plugindef_test

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/aiviarium/rookery/interfaces/idl"
	"github.com/aiviarium/rookery/platform/api/plugindef"
)

func iface(t *testing.T, name, version string) []byte {
	t.Helper()
	b := idl.New(name, version)
	b.Service(0, "Echo", "Echoes.").Method(0, "say", idl.String, idl.String, "Says it back.")
	i, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	enc, err := i.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	return enc
}

func withService(s *plugindef.Service) *plugindef.Definition {
	return &plugindef.Definition{Features: []plugindef.Feature{{ID: "agents", Label: "Agents", HostTypes: []string{"workstation"},
		Facet: plugindef.FeatureFacet("demo.agents", "1.0.0"), Service: s}}}
}

func TestServices(t *testing.T) {
	d := withService(&plugindef.Service{Command: []string{"demo-agents", "serve", "--stdio"}, Account: "agent", Facets: []string{"agents"}})
	b, err := d.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := plugindef.DecodeDefinition(b)
	if err != nil {
		t.Fatal(err)
	}
	s := got.Features[0].Service
	if s == nil || strings.Join(s.Command, " ") != "demo-agents serve --stdio" || s.Account != "agent" || s.Facets[0] != "agents" {
		t.Fatalf("the service came back as %+v", s)
	}

	for name, bad := range map[string]*plugindef.Service{
		"no program":       {Facets: []string{"a"}},
		"relative path":    {Command: []string{"bin/agents"}, Facets: []string{"a"}},
		"another account":  {Command: []string{"agents"}, Account: "operator", Facets: []string{"a"}},
		"no facet":         {Command: []string{"agents"}},
		"a bad facet name": {Command: []string{"agents"}, Facets: []string{"Agents.x"}},
		"a facet twice":    {Command: []string{"agents"}, Facets: []string{"a", "a"}},
	} {
		if bad.Account == "" {
			bad.Account = "agent"
		}
		b, err := withService(bad).Encode()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := plugindef.DecodeDefinition(b); err == nil {
			t.Errorf("%s: the definition was taken", name)
		}
	}
}

func TestInterfaces(t *testing.T) {
	doc := iface(t, "demo.agents", "1.2.0")
	d := &plugindef.Definition{Interfaces: []plugindef.InterfaceDoc{{File: "interfaces/agents.cbor", Document: doc}}}
	b, err := d.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := plugindef.DecodeDefinition(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Interfaces) != 1 || got.Interfaces[0].Interface.Name != "demo.agents" || string(got.Interfaces[0].Document) != string(doc) {
		t.Fatalf("the interfaces came back as %+v", got.Interfaces)
	}

	for name, docs := range map[string][]plugindef.InterfaceDoc{
		"rookery's own":         {{File: "a.cbor", Document: iface(t, "rookery.hosts", "1.0.0")}},
		"sparrow's":             {{File: "a.cbor", Document: iface(t, "sparrow.thing", "1.0.0")}},
		"not a document":        {{File: "a.cbor", Document: []byte{0x01, 0x02}}},
		"outside the folder":    {{File: "../a.cbor", Document: doc}},
		"not read":              {{File: "a.cbor"}},
		"one version twice":     {{File: "a.cbor", Document: doc}, {File: "b.cbor", Document: doc}},
		"too large a document":  {{File: "a.cbor", Document: make([]byte, plugindef.MaxInterfaceBytes+1)}},
		"an absolute file name": {{File: "/srv/a.cbor", Document: doc}},
	} {
		b, err := (&plugindef.Definition{Interfaces: docs}).Encode()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := plugindef.DecodeDefinition(b); err == nil {
			t.Errorf("%s: the definition was taken", name)
		}
	}
}

func TestReadInterfaces(t *testing.T) {
	doc := iface(t, "demo.agents", "1.0.0")
	tt, c := plugindef.SandboxTypes()
	// What the sandbox answers: the files, which plugin.ts may not read.
	evaluated := func(files ...string) any {
		docs := []any{}
		for _, f := range files {
			docs = append(docs, tt.MustStruct("InterfaceDocument", map[string]any{"file": f}))
		}
		return tt.MustStruct("PluginDefinition", map[string]any{"features": []any{}, "collections": []any{}, "webhooks": []any{},
			"migrates": false, "connections": []any{}, "schedules": []any{}, "spaceKinds": []any{}, "migratesData": false, "interfaces": docs})
	}
	folder := fstest.MapFS{"interfaces/agents.cbor": {Data: doc}, "notes.txt": {Data: []byte("not a document")}}
	v, err := plugindef.ReadInterfaces(tt, evaluated("interfaces/agents.cbor"), folder)
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.Encode(plugindef.TypeOf(tt, "PluginDefinition"), v)
	if err != nil {
		t.Fatal(err)
	}
	d, err := plugindef.DecodeDefinition(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Interfaces) != 1 || string(d.Interfaces[0].Document) != string(doc) {
		t.Fatalf("read %+v", d.Interfaces)
	}
	for _, f := range []string{"interfaces/missing.cbor", "notes.txt", "../agents.cbor"} {
		if _, err := plugindef.ReadInterfaces(tt, evaluated(f), folder); err == nil {
			t.Errorf("%s was read as an interface document", f)
		}
	}
}
