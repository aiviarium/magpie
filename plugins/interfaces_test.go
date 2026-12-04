package plugins_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/aiviarium/rookery/interfaces/idl"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/api/plugindef"
	"github.com/aiviarium/rookery/platform/plugins"
)

// records is a plugins.Store that only lists.
type records []plugins.Record

func (r records) List(context.Context) ([]plugins.Record, error) { return r, nil }
func (records) Get(context.Context, string) (plugins.Record, error) {
	return plugins.Record{}, api.ErrNotFound
}
func (records) Put(context.Context, plugins.Record) error                    { return nil }
func (records) Delete(context.Context, string) error                         { return nil }
func (records) SetProblem(context.Context, string, string) error             { return nil }
func (records) Key(context.Context, string) ([]byte, bool, error)            { return nil, false, nil }
func (records) AddKey(_ context.Context, _ string, b []byte) ([]byte, error) { return b, nil }

func bringing(t *testing.T, id string, enabled bool, docs ...[]byte) plugins.Record {
	t.Helper()
	d := &plugindef.Definition{}
	for i, doc := range docs {
		d.Interfaces = append(d.Interfaces, plugindef.InterfaceDoc{File: "interfaces/" + string(rune('a'+i)) + ".cbor", Document: doc})
	}
	b, err := d.Encode()
	if err != nil {
		t.Fatal(err)
	}
	m := `{"id":"` + id + `","name":"Demo","version":"1.0.0","entry":{"definition":"plugin.ts"}}`
	return plugins.Record{ID: id, Version: "1.0.0", Manifest: []byte(m), Definition: b, Enabled: enabled}
}

func document(t *testing.T, name string) []byte {
	t.Helper()
	b := idl.New(name, "1.0.0")
	b.Service(0, "Demo", "A demo.").Method(0, "ping", idl.Unit, idl.Unit, "Answers.")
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

// The hub holds the interface documents of the enabled plugins, each once.
func TestManagerInterfaces(t *testing.T) {
	agents, boards, notes := document(t, "demo.agents"), document(t, "demo.boards"), document(t, "demo.notes")
	m := plugins.New(plugins.Options{Store: records{
		bringing(t, "second", true, boards, agents),
		bringing(t, "first", true, agents),
		bringing(t, "off", false, notes),
		{ID: "broken", Enabled: true, Manifest: []byte("{"), Definition: []byte{0x01}},
	}})
	got, err := m.Interfaces(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !bytes.Equal(got[0], agents) || !bytes.Equal(got[1], boards) {
		t.Fatalf("the hub would hold %d documents", len(got))
	}
}
