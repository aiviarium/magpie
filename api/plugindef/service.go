package plugindef

import (
	"bytes"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/aiviarium/sparrow/go/schema"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces/conform/sval"
)

// Service is a program rookeryd keeps running for an applied feature. It
// speaks Sparrow on its standard input and output, as the client, and
// rookeryd publishes the facets Facets names under the host's node.
type Service struct {
	// Command is the program and its arguments: an absolute path, or a
	// name looked up on the account's PATH.
	Command []string
	// Account is agent or root.
	Account string
	Facets  []string
}

// InterfaceDoc is an interface document a plugin brings: the file in its
// folder, and the document read from it.
type InterfaceDoc struct {
	File     string
	Document []byte
	// Interface is Document decoded.
	Interface *schema.Interface
}

const (
	// MaxInterfaces bounds the interface documents of one plugin.
	MaxInterfaces = 16
	// MaxInterfaceBytes bounds one interface document.
	MaxInterfaceBytes = 256 << 10
)

var serviceFacet = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)

// reservedInterface reports whether an interface name is one a plugin may
// not bring: Rookery's own and Sparrow's.
func reservedInterface(name string) bool {
	return name == "rookery" || strings.HasPrefix(name, "rookery.") || name == "sparrow" || strings.HasPrefix(name, "sparrow.")
}

func serviceIn(t *sval.Types, feature string, v any) (*Service, error) {
	if v == nil {
		return nil, nil
	}
	m, err := t.Fields("ServiceDefinition", v)
	if err != nil {
		return nil, err
	}
	s := &Service{Command: strs(sval.List(m, "command")), Account: sval.String(m, "account"), Facets: strs(sval.List(m, "facets"))}
	if s.Account == "" {
		s.Account = "agent"
	}
	if err := s.check(); err != nil {
		return nil, fmt.Errorf("feature %s: its service: %v", feature, err)
	}
	return s, nil
}

func (s *Service) check() error {
	switch {
	case len(s.Command) == 0 || s.Command[0] == "":
		return fmt.Errorf("it names no program")
	case s.Account != "agent" && s.Account != "root":
		return fmt.Errorf("it runs as %q, not agent or root", s.Account)
	case len(s.Facets) == 0:
		return fmt.Errorf("it publishes no facet")
	}
	if p := s.Command[0]; strings.Contains(p, "/") && !filepath.IsAbs(p) {
		return fmt.Errorf("the program %q is not an absolute path or a name on PATH", p)
	}
	seen := map[string]bool{}
	for _, f := range s.Facets {
		if !serviceFacet.MatchString(f) {
			return fmt.Errorf("the facet name %q is not lowercase letters, digits, - and _", f)
		}
		if seen[f] {
			return fmt.Errorf("it names the facet %s twice", f)
		}
		seen[f] = true
	}
	return nil
}

func (s *Service) value(t *sval.Types) (value.Struct, error) {
	return t.Struct("ServiceDefinition", map[string]any{"command": anys(s.Command), "account": s.Account, "facets": anys(s.Facets)})
}

// interfacesIn reads a definition's interface documents and checks them:
// each is a valid document of a name a plugin may bring, read from a file
// in the plugin's folder, and no two have the same name and version.
func interfacesIn(t *sval.Types, list []any) ([]InterfaceDoc, error) {
	if len(list) > MaxInterfaces {
		return nil, fmt.Errorf("it brings %d interface documents, more than %d", len(list), MaxInterfaces)
	}
	var out []InterfaceDoc
	seen := map[string]string{}
	for _, x := range list {
		m, err := t.Fields("InterfaceDocument", x)
		if err != nil {
			return nil, err
		}
		d := InterfaceDoc{File: sval.String(m, "file")}
		if !inFolder(d.File) {
			return nil, fmt.Errorf("the interface document %q is not a file in the plugin's folder", d.File)
		}
		b, _ := m["document"].([]byte)
		if len(b) == 0 {
			return nil, fmt.Errorf("the interface document %s was not read", d.File)
		}
		if err := d.decode(b); err != nil {
			return nil, err
		}
		key := d.Interface.Name + "@" + d.Interface.Version
		if f, ok := seen[key]; ok {
			return nil, fmt.Errorf("%s and %s are both %s", f, d.File, key)
		}
		seen[key] = d.File
		out = append(out, d)
	}
	return out, nil
}

func (d *InterfaceDoc) decode(b []byte) error {
	if len(b) > MaxInterfaceBytes {
		return fmt.Errorf("the interface document %s has %d bytes, more than %d", d.File, len(b), MaxInterfaceBytes)
	}
	i, err := schema.DecodeInterface(b)
	if err != nil {
		return fmt.Errorf("the interface document %s: %v", d.File, err)
	}
	if err := i.Validate(); err != nil {
		return fmt.Errorf("the interface document %s: %v", d.File, err)
	}
	if reservedInterface(i.Name) {
		return fmt.Errorf("the interface document %s is %s: rookery.* and sparrow.* are not a plugin's to bring", d.File, i.Name)
	}
	canon, err := i.CanonicalBytes()
	if err != nil {
		return fmt.Errorf("the interface document %s: %v", d.File, err)
	}
	d.Document, d.Interface = canon, i
	return nil
}

// inFolder reports whether p names a file inside a plugin's folder.
func inFolder(p string) bool {
	if p == "" || filepath.IsAbs(p) {
		return false
	}
	c := filepath.Clean(p)
	return c != "." && c != ".." && !strings.HasPrefix(c, "../")
}

// ReadInterfaces fills each interface document of an evaluated definition
// value (rookery.plugin@1 PluginDefinition) from its file in the plugin's
// folder: plugin.ts names the files, as it may not read them, and the
// documents are kept in the definition so they are reviewed with it.
func ReadInterfaces(t *sval.Types, def any, folder fs.FS) (any, error) {
	m, err := t.Fields("PluginDefinition", def)
	if err != nil {
		return nil, err
	}
	list := sval.List(m, "interfaces")
	if len(list) == 0 {
		return def, nil
	}
	if len(list) > MaxInterfaces {
		return nil, fmt.Errorf("it brings %d interface documents, more than %d", len(list), MaxInterfaces)
	}
	out := make([]any, 0, len(list))
	for _, x := range list {
		im, err := t.Fields("InterfaceDocument", x)
		if err != nil {
			return nil, err
		}
		file := sval.String(im, "file")
		if !inFolder(file) {
			return nil, fmt.Errorf("the interface document %q is not a file in the plugin's folder", file)
		}
		b, err := fs.ReadFile(folder, filepath.ToSlash(filepath.Clean(file)))
		if err != nil {
			return nil, fmt.Errorf("the interface document %s: %w", file, err)
		}
		d := InterfaceDoc{File: file}
		if err := d.decode(bytes.Clone(b)); err != nil {
			return nil, err
		}
		v, err := t.Struct("InterfaceDocument", map[string]any{"file": file, "document": d.Document})
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	fields := map[string]any{}
	for k, v := range m {
		fields[k] = v
	}
	fields["interfaces"] = out
	return t.Struct("PluginDefinition", fields)
}
