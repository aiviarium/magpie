package plugins

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/web"
	"github.com/aiviarium/sparrow/go/websign"

	"github.com/aiviarium/rookery/platform/seal"
)

// HostAPI is the range of the client host's API a client half is built
// for (the hostApi of its web-module entry): the UI kit came with 3.3.0,
// and Sparrow's clients refuse a module whose range leaves them out.
const HostAPI = "^3.3.0"

// certificateLife is how long a plugin's certificate is valid; it is
// made again at every start.
const certificateLife = 365 * 24 * time.Hour

// Signer signs plugins' client halves (Web Profile 9.5). Rookery's root
// key is made at the first start and kept sealed; each plugin has a
// publisher key of its own, which the root certifies for the namespace
// rookery.p.<plugin>. and which signs its modules. A client that embeds
// the root key accepts a plugin's module only in that plugin's namespace.
type Signer struct {
	store Store
	key   *seal.Key
	root  ed25519.PrivateKey

	mu    sync.Mutex
	pubs  map[string]ed25519.PrivateKey
	certs map[string]*websign.Certificate
	now   func() time.Time
}

const sealContext = "rookery.web_keys:"

// NewSigner loads the root key, or makes it.
func NewSigner(ctx context.Context, st Store, key *seal.Key) (*Signer, error) {
	s := &Signer{store: st, key: key, pubs: map[string]ed25519.PrivateKey{}, certs: map[string]*websign.Certificate{}, now: time.Now}
	root, err := s.loadKey(ctx, "root")
	if err != nil {
		return nil, fmt.Errorf("the web root key: %w", err)
	}
	s.root = root
	return s, nil
}

func (s *Signer) loadKey(ctx context.Context, name string) (ed25519.PrivateKey, error) {
	sealed, ok, err := s.store.Key(ctx, name)
	if err != nil {
		return nil, err
	}
	if !ok {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		if sealed, err = s.store.AddKey(ctx, name, s.key.Seal(priv.Seed(), sealContext+name)); err != nil {
			return nil, err
		}
	}
	seed, err := s.key.Open(sealed, sealContext+name)
	if err != nil {
		return nil, err
	}
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("web key %s is not an Ed25519 seed", name)
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// RootPublic is the root public key, which the client build embeds and
// the hub may check ref.web against (hub.Options.WebRoots).
func (s *Signer) RootPublic() []byte { return s.root.Public().(ed25519.PublicKey) }

// Namespace is the module namespace of a plugin.
func Namespace(plugin string) string { return "rookery.p." + plugin + "." }

// ModuleID is the id of a plugin's client half.
func ModuleID(plugin string) string { return Namespace(plugin) + "client" }

// publisher returns a plugin's key and certificate.
func (s *Signer) publisher(ctx context.Context, plugin string) (ed25519.PrivateKey, *websign.Certificate, error) {
	s.mu.Lock()
	k, c := s.pubs[plugin], s.certs[plugin]
	s.mu.Unlock()
	if k != nil {
		return k, c, nil
	}
	k, err := s.loadKey(ctx, "plugin:"+plugin)
	if err != nil {
		return nil, nil, err
	}
	c, err = websign.SignCertificate(s.root, k.Public().(ed25519.PublicKey), Namespace(plugin), s.now().Add(certificateLife).Unix())
	if err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	s.pubs[plugin], s.certs[plugin] = k, c
	s.mu.Unlock()
	return k, c, nil
}

// Module is a signed client half.
type Module struct {
	Entry cbor.Raw // the web-module entry, with its signature
	Hash  []byte   // the file's, 0x01 || SHA-256
	File  []byte
}

// Sign signs a plugin's client half, a single-file ES module.
func (s *Signer) Sign(ctx context.Context, plugin, version string, file []byte) (*Module, error) {
	k, _, err := s.publisher(ctx, plugin)
	if err != nil {
		return nil, err
	}
	hash := websign.FileHash(file)
	m := &websign.Module{ID: ModuleID(plugin), Version: version, Hash: hash, Fields: map[string]cbor.Raw{
		"id":      cbor.AppendText(nil, ModuleID(plugin)),
		"version": cbor.AppendText(nil, version),
		"hash":    cbor.AppendBytes(nil, hash),
		"url":     cbor.AppendText(nil, web.FileName(hash, "js")), // fetched as it is
		"deps":    cbor.AppendArrayHead(nil, 0),
		"hostApi": cbor.AppendText(nil, HostAPI),
		"load":    cbor.AppendText(nil, "lazy"),
	}}
	if err := websign.SignModule(m, k); err != nil {
		return nil, err
	}
	entry, err := m.Encode()
	if err != nil {
		return nil, err
	}
	if _, err := web.DecodeEntry(entry); err != nil {
		return nil, fmt.Errorf("the client half's entry: %w", err)
	}
	return &Module{Entry: entry, Hash: hash, File: file}, nil
}

// Keys is the value of web.keys: the certificates of the plugins named.
func (s *Signer) Keys(ctx context.Context, plugins []string) (cbor.Raw, error) {
	sorted := append([]string(nil), plugins...)
	sort.Strings(sorted)
	b := cbor.AppendArrayHead(nil, len(sorted))
	for _, p := range sorted {
		_, c, err := s.publisher(ctx, p)
		if err != nil {
			return nil, err
		}
		b = cbor.AppendRaw(b, c.Encode())
	}
	return b, nil
}

// WebExtension is the hub document's ref.web: web.keys with the
// certificates of the plugins named.
func (s *Signer) WebExtension(ctx context.Context, plugins []string) ([]byte, error) {
	keys, err := s.Keys(ctx, plugins)
	if err != nil {
		return nil, err
	}
	b := cbor.AppendMapHead(nil, 1)
	b = cbor.AppendText(b, web.AnnKeys)
	return cbor.AppendRaw(b, keys), nil
}

// WriteModule puts a module's file in dir, named by its hash, where the
// hub's web server finds it (web.ModuleDir).
func WriteModule(dir string, m *Module) error {
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	p := filepath.Join(dir, web.EncodeHash(m.Hash)+".js")
	if _, err := os.Stat(p); err == nil {
		return nil
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, m.File, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}
