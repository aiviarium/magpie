// Package gen makes the files generated from the interface definitions:
// vectors/ holds each interface's canonical encoding, hash and test
// vectors, docs/ its reference, and the TypeScript files of the SDK and the
// API package (SDKFile, APIFile) their types. cmd/gen writes them, and a test
// fails when the files on disk are stale.
package gen

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform"
	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/schema"
	"github.com/aiviarium/sparrow/go/value"
)

// Dirs are the directories gen owns. Every file in them is generated.
var Dirs = []string{"vectors", "docs"}

// Vector is one test vector, in the style of Sparrow's test-vectors.
type Vector struct {
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Type        string    `json:"type"`
	Interface   string    `json:"interface,omitempty"`
	Diag        string    `json:"diag,omitempty"`
	CBOR        string    `json:"canonical_cbor,omitempty"`
	Hash        string    `json:"hash,omitempty"`
	FacetHash   string    `json:"facet_hash,omitempty"`
	Valid       *bool     `json:"expected_valid,omitempty"`
	Conforms    *bool     `json:"expected_conforms,omitempty"`
	Mismatch    *Mismatch `json:"expected_mismatch,omitempty"`
	TypeID      uint64    `json:"type_id,omitempty"`
	TypeName    string    `json:"type_name,omitempty"`
	ValueCBOR   string    `json:"cbor,omitempty"`
}

// Mismatch is the first difference Sparrow's conformance check reports.
type Mismatch struct {
	Space string `json:"space"`
	ID    uint64 `json:"id"`
}

// File is one interface's vector file.
type File struct {
	Generator string   `json:"generator"`
	Interface string   `json:"interface"`
	Version   string   `json:"version"`
	Hash      string   `json:"hash"`
	Vectors   []Vector `json:"vectors"`
}

// IndexEntry is one line of vectors/index.json.
type IndexEntry struct {
	Interface    string `json:"interface"`
	Version      string `json:"version"`
	Hash         string `json:"hash"`
	Implementers string `json:"implementers"`
	Vectors      string `json:"vectors"`
	Docs         string `json:"docs"`
	Types        int    `json:"types"`
	Services     int    `json:"services"`
	Methods      int    `json:"methods"`
	Sigils       int    `json:"sigils"`
}

const generator = "interfaces/cmd/gen"

func vectorPath(d *interfaces.Def) string { return "vectors/" + d.ID() + ".json" }
func docPath(d *interfaces.Def) string    { return "docs/" + d.ID() + ".md" }

// Files returns every generated file by its path under interfaces/.
func Files() (map[string][]byte, error) {
	out := map[string][]byte{}
	var index []IndexEntry
	list := cbor.AppendArrayHead(nil, len(interfaces.All()))
	for _, d := range interfaces.All() {
		if err := d.Err(); err != nil {
			return nil, err
		}
		iface := d.Interface()
		enc, err := iface.CanonicalBytes()
		if err != nil {
			return nil, err
		}
		list = cbor.AppendBytes(list, enc)
		f, err := vectors(d)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", d.ID(), err)
		}
		b, err := marshal(f)
		if err != nil {
			return nil, err
		}
		out[vectorPath(d)] = b
		out[docPath(d)] = []byte(Doc(d))
		methods := 0
		for _, s := range iface.Services {
			methods += len(s.Methods)
		}
		index = append(index, IndexEntry{
			Interface: d.ID(), Version: d.Version, Hash: hex.EncodeToString(d.Hash()), Implementers: d.Implementers,
			Vectors: vectorPath(d), Docs: docPath(d),
			Types: len(iface.Types), Services: len(iface.Services), Methods: methods, Sigils: len(iface.Sigils),
		})
	}
	b, err := marshal(index)
	if err != nil {
		return nil, err
	}
	out["vectors/index.json"] = b
	out["vectors/interfaces.cbor"] = list
	if out[PreviousPath], err = previousFile(nil); err != nil {
		return nil, err
	}
	out["docs/README.md"] = []byte(DocIndex())
	ts, err := TSFiles()
	if err != nil {
		return nil, err
	}
	for p, b := range ts {
		out[p] = b
	}
	return out, nil
}

func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(false)
	e.SetIndent("", "  ")
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func yes() *bool { b := true; return &b }
func no() *bool  { b := false; return &b }

func vectors(d *interfaces.Def) (*File, error) {
	iface := d.Interface()
	enc, err := iface.CanonicalBytes()
	if err != nil {
		return nil, err
	}
	diagText, err := Diag(enc)
	if err != nil {
		return nil, err
	}
	hash := hex.EncodeToString(d.Hash())
	id := d.ID()
	f := &File{Generator: generator, Interface: id, Version: d.Version, Hash: hash}
	f.Vectors = append(f.Vectors, Vector{
		Name: id + "/interface", Type: "interface",
		Description: fmt.Sprintf("The canonical interface document of %s %s (core 6.6). Its hash is a facet's implements.", d.Name, d.Version),
		Diag:        diagText, CBOR: hex.EncodeToString(enc), Hash: hash, Valid: yes(),
	})

	facet := conform.Facet(d, "")
	facet.ID = schema.FirstFreeFacetID
	if err := facet.Validate(); err != nil {
		return nil, err
	}
	fenc, err := facet.CanonicalBytes()
	if err != nil {
		return nil, err
	}
	fh, err := facet.Hash()
	if err != nil {
		return nil, err
	}
	f.Vectors = append(f.Vectors, Vector{
		Name: id + "/facet", Type: "facet", Interface: id + "/interface",
		Description: fmt.Sprintf("A facet that implements %s, as conform.Facet makes it, under facet ID %d: the interface's definitions, the core error-detail types, and implements.", id, facet.ID),
		CBOR:        hex.EncodeToString(fenc), FacetHash: hex.EncodeToString(fh), Conforms: yes(),
	})

	bad := facet.Clone()
	m := &bad.Services[0].Methods[0]
	if m.Input.Kind == schema.RefNamed && m.Input.ID == schema.TypeString {
		m.Input = schema.Named(schema.TypeBytes)
	} else {
		m.Input = schema.Named(schema.TypeString)
	}
	m.Flags &^= schema.MethodInputEnd
	if err := bad.Validate(); err != nil {
		return nil, fmt.Errorf("negative facet: %w", err)
	}
	mm := schema.Conforms(bad, iface)
	if mm == nil {
		return nil, fmt.Errorf("negative facet conforms")
	}
	benc, err := bad.CanonicalBytes()
	if err != nil {
		return nil, err
	}
	f.Vectors = append(f.Vectors, Vector{
		Name: id + "/facet-changed-input", Type: "facet", Interface: id + "/interface",
		Description: fmt.Sprintf("The same facet with the input of %s.%s changed. It claims the interface but does not conform.", bad.Services[0].Name, m.Name),
		CBOR:        hex.EncodeToString(benc), Conforms: no(), Mismatch: &Mismatch{Space: spaceName(mm.Space), ID: mm.ID},
	})

	codec, err := value.New(facet)
	if err != nil {
		return nil, err
	}
	s := &sampler{types: facet.TypeIndex()}
	for _, t := range iface.Types {
		ref := schema.Named(t.ID)
		v := s.ref(ref, "", 0)
		b, err := codec.Encode(ref, v)
		if err != nil {
			return nil, fmt.Errorf("sample %s: %w", t.Name, err)
		}
		back, err := codec.Decode(ref, b)
		if err != nil {
			return nil, fmt.Errorf("sample %s does not decode: %w", t.Name, err)
		}
		again, err := codec.Encode(ref, back)
		if err != nil || !bytes.Equal(again, b) {
			return nil, fmt.Errorf("sample %s does not round-trip: %v", t.Name, err)
		}
		dt, err := Diag(b)
		if err != nil {
			return nil, err
		}
		f.Vectors = append(f.Vectors, Vector{
			Name: id + "/value/" + t.Name, Type: "value", Interface: id + "/interface",
			Description: "A small " + t.Name + ": required fields filled, optional fields left out, a union's first variant.",
			TypeID:      t.ID, TypeName: t.Name, Diag: dt, ValueCBOR: hex.EncodeToString(b),
		})
	}
	return f, nil
}

func spaceName(s schema.Space) string {
	switch s {
	case schema.SpaceType:
		return "type"
	case schema.SpaceService:
		return "service"
	case schema.SpaceMethod:
		return "method"
	case schema.SpaceSigil:
		return "sigil"
	}
	return fmt.Sprint(s)
}

// Compatible checks the definitions against the vector files on disk, the
// published state: within a major version an interface may only grow as
// core 6.7 allows, and an interface is never dropped. old maps paths to
// file contents.
func Compatible(old map[string][]byte) error {
	var problems []string
	seen := map[string]bool{}
	for _, d := range interfaces.All() {
		p := vectorPath(d)
		seen[p] = true
		b, ok := old[p]
		if !ok {
			continue
		}
		prev, err := decodeFile(b)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", p, err))
			continue
		}
		if prev.Hash == hex.EncodeToString(d.Hash()) {
			continue
		}
		cur := d.Interface()
		if err := schema.Compatible(asFacet(prev.iface, nil), asFacet(cur, d.Retired())); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", d.ID(), err))
		}
	}
	for p := range old {
		if strings.HasPrefix(p, "vectors/rookery.") && strings.HasSuffix(p, ".json") && !seen[p] {
			problems = append(problems, p+": the interface is gone")
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return fmt.Errorf("breaking changes:\n  %s", strings.Join(problems, "\n  "))
	}
	return nil
}

type decoded struct {
	Hash  string
	iface *schema.Interface
}

func decodeFile(b []byte) (*decoded, error) {
	var f File
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	for _, v := range f.Vectors {
		if v.Type != "interface" {
			continue
		}
		enc, err := hex.DecodeString(v.CBOR)
		if err != nil {
			return nil, err
		}
		i, err := schema.DecodeInterface(enc)
		if err != nil {
			return nil, err
		}
		return &decoded{Hash: f.Hash, iface: i}, nil
	}
	return nil, fmt.Errorf("no interface vector")
}

// asFacet is an interface as a facet, for core 6.7's compatibility check,
// with the IDs it retired. An earlier document is given none: retired
// only grows, so what the current one lists covers it.
func asFacet(i *schema.Interface, retired []schema.Retired) *schema.Facet {
	if retired == nil {
		retired = []schema.Retired{}
	}
	return &schema.Facet{ID: schema.FirstFreeFacetID, Name: i.Name, Version: i.Version, Types: i.Types, Services: i.Services, Sigils: i.Sigils, Retired: retired, Annotations: schema.Annotations{}}
}

// PreviousPath holds the earlier documents of the interfaces hosts
// implement (interfaces.HostSide), which the hub keeps accepting so a
// host with an older rookeryd still links (see interfaces/previous.go).
const PreviousPath = "vectors/previous.cbor"

// previousFile encodes the earlier documents: those already kept and
// extra ones, each a compatible predecessor of its interface's current
// document, never the current one, without repeats, by name then hash.
func previousFile(extra []*schema.Interface) ([]byte, error) {
	kept, err := interfaces.Previous()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", PreviousPath, err)
	}
	current := map[string]*interfaces.Def{}
	for _, d := range interfaces.HostSide() {
		current[d.ID()] = d
	}
	type entry struct {
		key string
		enc []byte
	}
	seen := map[string]bool{}
	var list []entry
	for _, p := range append(append([]*schema.Interface{}, kept...), extra...) {
		d := current[p.Name+"@"+schema.Major(p.Version)]
		if d == nil {
			continue
		}
		h, err := p.Hash()
		if err != nil {
			return nil, err
		}
		if bytes.Equal(h, d.Hash()) || seen[string(h)] {
			continue
		}
		if schema.Compatible(asFacet(p, nil), asFacet(d.Interface(), d.Retired())) != nil {
			continue // a breaking change left it behind
		}
		seen[string(h)] = true
		enc, err := p.CanonicalBytes()
		if err != nil {
			return nil, err
		}
		list = append(list, entry{p.Name + "\x00" + hex.EncodeToString(h), enc})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].key < list[j].key })
	b := cbor.AppendArrayHead(nil, len(list))
	for _, e := range list {
		b = cbor.AppendBytes(b, e.enc)
	}
	return b, nil
}

// WithPrevious adds to want's previous.cbor the documents that the
// vector files on disk (have) hold and the definitions have moved on
// from, so writing an additive change keeps the document it replaces.
func WithPrevious(want, have map[string][]byte) error {
	var extra []*schema.Interface
	if b, ok := have[PreviousPath]; ok {
		list, err := interfaces.DecodeList(b)
		if err != nil {
			return fmt.Errorf("%s: %w", PreviousPath, err)
		}
		extra = append(extra, list...)
	}
	for _, d := range interfaces.HostSide() {
		b, ok := have[vectorPath(d)]
		if !ok {
			continue
		}
		prev, err := decodeFile(b)
		if err != nil {
			return fmt.Errorf("%s: %w", vectorPath(d), err)
		}
		extra = append(extra, prev.iface)
	}
	b, err := previousFile(extra)
	if err != nil {
		return err
	}
	want[PreviousPath] = b
	return nil
}
