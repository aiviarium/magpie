package plugins

import (
	"fmt"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/web"
	"github.com/aiviarium/sparrow/go/websign"
)

// OwnModule is a web module of Rookery's own, such as the console's.
type OwnModule struct {
	ID      string // such as rookery.console.web
	Version string // semver
	HostAPI string // the client host's API range it needs, such as ^3.3.0
	Eager   bool   // loaded at start rather than on demand
	File    []byte // a single-file ES module
}

// SignOwn signs one of Rookery's own web modules with the root key
// itself, so a client that trusts the root accepts it in any namespace
// without a certificate in web.keys (Web Profile 9.5). Plugins' modules
// never are: theirs is a publisher key per plugin, held to its namespace.
func (s *Signer) SignOwn(m OwnModule) (*Module, error) {
	if m.ID == "" || m.Version == "" || m.HostAPI == "" || len(m.File) == 0 {
		return nil, fmt.Errorf("a web module needs an id, a version, a hostApi range and a file")
	}
	load := "lazy"
	if m.Eager {
		load = "eager"
	}
	hash := websign.FileHash(m.File)
	wm := &websign.Module{ID: m.ID, Version: m.Version, Hash: hash, Fields: map[string]cbor.Raw{
		"id":      cbor.AppendText(nil, m.ID),
		"version": cbor.AppendText(nil, m.Version),
		"hash":    cbor.AppendBytes(nil, hash),
		"url":     cbor.AppendText(nil, web.FileName(hash, "js")),
		"deps":    cbor.AppendArrayHead(nil, 0),
		"hostApi": cbor.AppendText(nil, m.HostAPI),
		"load":    cbor.AppendText(nil, load),
	}}
	if err := websign.SignModule(wm, s.root); err != nil {
		return nil, err
	}
	entry, err := wm.Encode()
	if err != nil {
		return nil, err
	}
	if _, err := web.DecodeEntry(entry); err != nil {
		return nil, fmt.Errorf("the module's entry: %w", err)
	}
	return &Module{Entry: entry, Hash: hash, File: m.File}, nil
}
