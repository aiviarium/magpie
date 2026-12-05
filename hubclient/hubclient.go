// Package hubclient is the CLI's way to a hub: it signs in with the OpenID
// provider the hub names at /sparrow/auth, keeps the tokens in the user's
// config directory, and opens a session to the hub pinned to its key.
package hubclient

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiviarium/sparrow/go/client"
	"github.com/aiviarium/sparrow/go/compat"
	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/web"
)

// Timeout bounds every request.
const Timeout = 15 * time.Second

// DefaultRedirectPort is the loopback port of the sign-in's redirect.
const DefaultRedirectPort = 53682

// Config is the hub the CLI uses, in the user's client.json.
type Config struct {
	// Hub is the hub's https origin, such as https://hub.example.test:4443.
	Hub string `json:"hub"`
	// Pin is the hex SHA-256 of the hub's SubjectPublicKeyInfo; without
	// it the hub's certificate chain is checked.
	Pin string `json:"pin,omitempty"`
	// SignInCAPin is the hex SHA-256 of the SubjectPublicKeyInfo of the
	// CA that signs the sign-in's certificate, when that is Magpie's own.
	SignInCAPin  string `json:"signInCaPin,omitempty"`
	RedirectPort int    `json:"redirectPort,omitempty"`
}

// Dir is the CLI's directory in the user's config directory.
func Dir() (string, error) {
	d, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "magpie"), nil
}

// ConfigPath is client.json.
func ConfigPath() (string, error) {
	d, err := Dir()
	return filepath.Join(d, "client.json"), err
}

// ErrNoHub means the CLI has no hub yet.
var ErrNoHub = errors.New("no hub to talk to: run `magpie login --hub URL --pin PIN` first, or use --local on the server")

// LoadConfig reads client.json.
func LoadConfig() (Config, error) {
	var c Config
	p, err := ConfigPath()
	if err != nil {
		return c, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return c, ErrNoHub
	} else if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", p, err)
	}
	return c, c.Check()
}

// Check checks a config where it comes in.
func (c Config) Check() error {
	if !strings.HasPrefix(c.Hub, "https://") {
		return fmt.Errorf("the hub %q is not an https:// URL", c.Hub)
	}
	for _, p := range []string{c.Pin, c.SignInCAPin} {
		if p == "" {
			continue
		}
		if b, err := hex.DecodeString(p); err != nil || len(b) != sha256.Size {
			return fmt.Errorf("the pin %q is not 64 hex digits", p)
		}
	}
	return nil
}

// SaveConfig writes client.json.
func SaveConfig(c Config) error {
	p, err := ConfigPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	return os.WriteFile(p, append(b, '\n'), 0o600)
}

// Hub is one hub as the CLI reaches it.
type Hub struct {
	Config Config
	Tokens *client.Cache
	// Out is where sign-in tells the person what to do.
	Out io.Writer
	// OpenBrowser, if set, replaces opening a browser (tests).
	OpenBrowser func(string) error
	Version     string
}

// New makes a Hub with the token cache in the user's config directory.
func New(c Config) (*Hub, error) {
	d, err := Dir()
	if err != nil {
		return nil, err
	}
	return &Hub{Config: c, Tokens: &client.Cache{Path: filepath.Join(d, "tokens.json")}, Out: os.Stderr}, nil
}

func pin(s string) []byte {
	b, _ := hex.DecodeString(s)
	return b
}

func (h *Hub) hubHTTP() *http.Client {
	tc := &tls.Config{}
	if h.Config.Pin != "" {
		tc = client.PinnedTLS(pin(h.Config.Pin))
	}
	return &http.Client{Timeout: Timeout, Transport: &http.Transport{TLSClientConfig: tc}}
}

// providerHTTP trusts the sign-in's certificate by its CA's pin: the CA
// comes last in the chain the sign-in sends.
func (h *Hub) providerHTTP() *http.Client {
	tc := &tls.Config{}
	if want := pin(h.Config.SignInCAPin); want != nil {
		tc.InsecureSkipVerify = true // replaced by the check below
		tc.VerifyConnection = func(cs tls.ConnectionState) error {
			certs := cs.PeerCertificates
			if len(certs) < 2 {
				return errors.New("the sign-in sent no CA certificate")
			}
			ca := certs[len(certs)-1]
			got := sha256.Sum256(ca.RawSubjectPublicKeyInfo)
			if subtle.ConstantTimeCompare(got[:], want) != 1 {
				return errors.New("the sign-in's CA does not match its pin")
			}
			roots := x509.NewCertPool()
			roots.AddCert(ca)
			_, err := certs[0].Verify(x509.VerifyOptions{Roots: roots, DNSName: cs.ServerName})
			return err
		}
	}
	return &http.Client{Timeout: Timeout, Transport: &http.Transport{TLSClientConfig: tc}}
}

// OIDC is the sign-in client for the hub's provider.
func (h *Hub) OIDC(ctx context.Context) (*client.OIDC, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(h.Config.Hub, "/")+"/sparrow/auth", nil)
	resp, err := h.hubHTTP().Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach the hub at %s: %w", h.Config.Hub, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the hub at %s answered %s for /sparrow/auth", h.Config.Hub, resp.Status)
	}
	var a web.AuthDiscovery
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&a); err != nil {
		return nil, err
	}
	if a.OIDC == nil || a.OIDC.Issuer == "" {
		return nil, fmt.Errorf("the hub at %s offers no OpenID sign-in", h.Config.Hub)
	}
	port := h.Config.RedirectPort
	if port == 0 {
		port = DefaultRedirectPort
	}
	return &client.OIDC{Issuer: a.OIDC.Issuer, ClientID: a.OIDC.ClientID, Scopes: a.OIDC.Scopes, HTTP: h.providerHTTP(),
		Command: "magpie login", RedirectPort: port, Out: h.Out, OpenBrowser: h.OpenBrowser}, nil
}

// Login signs in, with the device grant if device is set, and keeps the
// tokens.
func (h *Hub) Login(ctx context.Context, device bool) error {
	c, err := h.OIDC(ctx)
	if err != nil {
		return err
	}
	var t *client.Tokens
	if device {
		t, err = c.Device(ctx)
	} else {
		t, err = c.AuthCode(ctx)
	}
	if err != nil {
		return err
	}
	return h.Tokens.Put(c.Issuer, c.ClientID, t)
}

// Logout forgets the tokens.
func (h *Hub) Logout(ctx context.Context) error {
	c, err := h.OIDC(ctx)
	if err != nil {
		return err
	}
	return h.Tokens.Put(c.Issuer, c.ClientID, nil)
}

// Connect opens a session to the hub.
func (h *Hub) Connect(ctx context.Context) (*client.Conn, error) {
	c, err := h.OIDC(ctx)
	if err != nil {
		return nil, err
	}
	conn, err := client.Connect(ctx, client.Options{Base: h.Config.Hub, Tokens: &client.OIDCSource{OIDC: c, Cache: h.Tokens},
		Pin: pin(h.Config.Pin), Client: web.ClientInfo{Name: "magpie-cli", Version: h.Version},
		// Named, a hub of another protocol version is refused in words that
		// say which side to change.
		Session: session.Config{Client: compat.Self{Name: "magpie", Version: strings.TrimPrefix(h.Version, "v")}}})
	if errors.Is(err, client.ErrSignedOut) {
		return nil, errors.New("not signed in: run `magpie login`")
	}
	return conn, err
}

// Call makes a unary call by facet and method name on a session.
func Call(ctx context.Context, s *session.Session, facet, method string, in any) (any, error) {
	f := s.PeerFacet(facet)
	if f == nil {
		return nil, fmt.Errorf("the hub has no facet %s: is Magpie linked to it?", facet)
	}
	m, err := node.MethodByName(f, method)
	if err != nil {
		return nil, err
	}
	cc, err := s.Call(ctx, f.ID, m.ID, in, nil)
	if err != nil {
		return nil, err
	}
	return cc.Response(ctx)
}
