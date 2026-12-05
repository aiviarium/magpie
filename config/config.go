// Package config reads Magpie's server config, server.json, which
// `magpie server install` writes and `magpie serve` reads.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/aiviarium/sparrow/go/names"
)

// Paths of an installed server.
const (
	// Account is the system account magpie serve runs as.
	Account = "magpie"
	// ServerFile is server.json.
	ServerFile = "/etc/magpie/server.json"
	// SocketPath is the local socket, for root and the magpie account.
	SocketPath = "/run/magpie/local.sock"
	// DefaultSlice is the slice of the hub's document Magpie controls.
	DefaultSlice = "magpie"
	// LinkSecret is the name of the slice secret node magpie's link
	// credential is kept under at the hub.
	LinkSecret = "magpie-link"
)

// Server is server.json.
type Server struct {
	// DataDir holds blobs and, under secrets/, the files Magpie makes.
	DataDir string `json:"dataDir"`
	// SecretKeyFile is the sealing key.
	SecretKeyFile string   `json:"secretKeyFile"`
	Database      Database `json:"database"`
	Hub           Hub      `json:"hub"`
	Access        Access   `json:"access"`
	Documents     Docs     `json:"documents"`
	Release       Release  `json:"release"`
	Settings      Settings `json:"settings"`
}

// Database says where the store is.
type Database struct {
	// URLFile holds the postgres:// URL, which is a secret.
	URLFile string `json:"urlFile"`
}

// Hub says how Magpie reaches its hub.
type Hub struct {
	// Link is the hub's node link, sparrow://node?url=…&id=magpie&pin=….
	Link string `json:"link"`
	// KeyFile is the controller's Ed25519 key, made on first start: the
	// hub knows it as key:<fingerprint>, which holds manage on the
	// slice's facet.
	KeyFile string `json:"keyFile"`
	// Slice is the slice Magpie controls (default magpie).
	Slice string `json:"slice,omitempty"`
	// LinkCredentialFile is node magpie's link credential, made on first
	// start (default DataDir/secrets/link-credential).
	LinkCredentialFile string `json:"linkCredentialFile,omitempty"`
}

// Access names the hub's groups that use and manage Magpie.
type Access struct {
	// Admins manage every magpie.* facet and administer Magpie.
	Admins []string `json:"admins"`
	// Members use every magpie.* facet.
	Members []string `json:"members"`
}

// Docs configures live documents.
type Docs struct {
	// Bun is the Bun that runs the replica; without it the live methods
	// answer unavailable.
	Bun string `json:"bun,omitempty"`
}

// Release says where newer releases come from.
type Release struct {
	Repo string `json:"repo,omitempty"`
	URL  string `json:"url,omitempty"`
}

// Settings are the server's values of settings: defaults just above the
// declared ones, and values fixed over every layer.
type Settings struct {
	Defaults map[string]json.RawMessage `json:"defaults,omitempty"`
	Fixed    map[string]json.RawMessage `json:"fixed,omitempty"`
}

// Read reads a JSON file into v, refusing unknown fields.
func Read(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// ReadServer reads and checks server.json, and fills in its defaults.
func ReadServer(path string) (*Server, error) {
	var c Server
	if err := Read(path, &c); err != nil {
		return nil, err
	}
	if err := c.check(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

func (c *Server) check() error {
	switch {
	case c.DataDir == "":
		return errors.New("dataDir is required")
	case c.SecretKeyFile == "":
		return errors.New("secretKeyFile is required")
	case c.Database.URLFile == "":
		return errors.New("database.urlFile is required")
	case c.Hub.Link == "":
		return errors.New("hub.link is required: the hub's sparrow://node link")
	case c.Hub.KeyFile == "":
		return errors.New("hub.keyFile is required")
	}
	if c.Hub.Slice == "" {
		c.Hub.Slice = DefaultSlice
	}
	if !names.IsNodeID(c.Hub.Slice) || strings.Contains(c.Hub.Slice, ".") {
		return fmt.Errorf("hub.slice: %q is not a slice ID", c.Hub.Slice)
	}
	if c.Hub.LinkCredentialFile == "" {
		c.Hub.LinkCredentialFile = filepath.Join(c.DataDir, "secrets", "link-credential")
	}
	for _, g := range append(append([]string{}, c.Access.Admins...), c.Access.Members...) {
		if !strings.HasPrefix(g, "group:") || !names.IsPrincipal(g) {
			return fmt.Errorf("access: %q is not a group (group:<name>@<issuer>)", g)
		}
	}
	return nil
}

// ReadSecret reads a secret file, trimmed.
func ReadSecret(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(string(b))
	if v == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return v, nil
}
