package install

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/aiviarium/sparrow/go/compat"

	"github.com/aiviarium/magpie/release"
)

// sparrowReleases is a GitHub with two releases of Sparrow: the newest
// provides a protocol this Magpie does not speak, the one before suits it.
func sparrowReleases(t *testing.T) *release.Source {
	t.Helper()
	provides := map[string]string{}
	for k, v := range release.Manifest("1.0.0", "").Requires {
		provides[k] = strings.TrimPrefix(v, "^")
	}
	newer := map[string]string{}
	for k := range provides {
		newer[k] = "99.0.0"
	}
	files := map[string]map[string][]byte{}
	for tag, p := range map[string]map[string]string{"v0.4.0": newer, "v0.3.0": provides} {
		m, _ := json.Marshal(compat.Manifest{Schema: 1, Component: "sparrow", Version: strings.TrimPrefix(tag, "v"), Commit: "0123456789abcdef0123456789abcdef01234567", Provides: p, Requires: map[string]string{}})
		files[tag] = map[string][]byte{release.ManifestFile: m, "sparrow-linux-" + runtime.GOARCH: []byte("sparrow " + tag)}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/aiviarium/sparrow/releases", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"tag_name":"v0.5.0-rc.1","prerelease":true},{"tag_name":"v0.4.0"},{"tag_name":"v0.3.0"}]`))
	})
	mux.HandleFunc("/aiviarium/sparrow/releases/download/", func(w http.ResponseWriter, r *http.Request) {
		tag, name, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/aiviarium/sparrow/releases/download/"), "/")
		if name == "SHA256SUMS" {
			for n, b := range files[tag] {
				sum := sha256.Sum256(b)
				fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(sum[:]), n)
			}
			return
		}
		if b, ok := files[tag][name]; ok {
			_, _ = w.Write(b)
			return
		}
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &release.Source{Repo: SparrowRepo, API: srv.URL, Downloads: srv.URL, Warn: func(string) {}}
}

func ownHubInstaller(t *testing.T, a Answers) *Installer {
	t.Helper()
	e := newEnv(t)
	a.OwnHub = true
	o := e.options(a)
	o.Answers.Hub = ""
	o.Sparrow = sparrowReleases(t)
	i := &Installer{o: o, a: o.Answers, l: e.layout, sys: e.sys, out: &e.out}
	i.a.Defaults()
	if _, err := i.directories(context.Background()); err != nil {
		t.Fatal(err)
	}
	return i
}

// The hub is Sparrow's newest release that provides what Magpie
// requires, checked against its SHA256SUMS; installing it again changes
// nothing.
func TestSparrowRelease(t *testing.T) {
	i := ownHubInstaller(t, Answers{Host: "hub.example.test"})
	d, err := i.sparrow(context.Background())
	if err != nil || !strings.Contains(d, "v0.3.0") {
		t.Fatalf("%q %v", d, err)
	}
	if b, _ := os.ReadFile(i.l.Sparrow()); string(b) != "sparrow v0.3.0" {
		t.Fatalf("the program: %q", b)
	}
	if d, err := i.sparrow(context.Background()); err != nil || !strings.Contains(d, "up to date") {
		t.Fatalf("again: %q %v", d, err)
	}
}

func readHubConfig(t *testing.T, i *Installer) hubConfigFile {
	t.Helper()
	if _, err := i.hubConfig(context.Background()); err != nil {
		t.Fatal(err)
	}
	var c hubConfigFile
	b, err := os.ReadFile(i.l.hubConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

// The hub's config: self-signed for the host, or the operator's
// certificate; Magpie's own sign-in as its issuer, trusted by its CA, or
// another issuer with sign-in off. The bootstrap credential is made once.
func TestHubConfig(t *testing.T) {
	i := ownHubInstaller(t, Answers{Host: "hub.example.test"})
	c := readHubConfig(t, i)
	if !c.SelfSigned || c.TLS != nil || c.WebSocket != ":4443" || !c.Keys || !c.Web || len(c.Issuers) != 1 {
		t.Fatalf("self-signed: %+v", c)
	}
	is := c.Issuers[0]
	if is.Issuer != "https://hub.example.test:8443" || is.ID != "hub.example.test" || is.ClientID != "magpie-client" || is.CAFile == "" {
		t.Fatalf("the issuer: %+v", is)
	}
	if _, err := os.Stat(is.CAFile); err != nil {
		t.Fatalf("the sign-in's CA: %v", err)
	}
	if len(c.Bootstrap) != 1 || c.Bootstrap[0].Principal != hubBootstrap {
		t.Fatalf("the bootstrap: %+v", c.Bootstrap)
	}
	cred, _ := os.ReadFile(c.Bootstrap[0].CredentialFile)
	if d, _ := i.hubConfig(context.Background()); d != "up to date" {
		t.Fatalf("again: %q", d)
	}
	if again, _ := os.ReadFile(c.Bootstrap[0].CredentialFile); string(again) != string(cred) || len(cred) < 32 {
		t.Fatal("the bootstrap credential changed or is short")
	}

	i = ownHubInstaller(t, Answers{Host: "hub.example.test", TLSCert: "/etc/ssl/hub.crt", TLSKey: "/etc/ssl/hub.key"})
	c = readHubConfig(t, i)
	if c.SelfSigned || c.TLS == nil || c.TLS.Cert != "/etc/ssl/hub.crt" || c.Issuers[0].CAFile != "" {
		t.Fatalf("the operator's certificate: %+v", c)
	}

	i = ownHubInstaller(t, Answers{Host: "hub.example.test", NoSignIn: true, OIDCIssuer: "https://login.example.test", IssuerID: "login.example.test"})
	c = readHubConfig(t, i)
	if len(c.Issuers) != 1 || c.Issuers[0].Issuer != "https://login.example.test" || c.Issuers[0].ID != "login.example.test" {
		t.Fatalf("another issuer: %+v", c.Issuers)
	}
	if i.serverConfigValue().SignIn.Enabled {
		t.Fatal("sign-in is on with --no-sign-in")
	}
}

// The answers of --own-hub are checked together.
func TestOwnHubAnswers(t *testing.T) {
	for what, a := range map[string]Answers{
		"no host":               {OwnHub: true},
		"both hubs":             {OwnHub: true, Host: "hub.example.test", Hub: hubLink},
		"half a certificate":    {OwnHub: true, Host: "hub.example.test", TLSCert: "/c"},
		"no way to sign in":     {OwnHub: true, Host: "hub.example.test", NoSignIn: true},
		"one port for two":      {OwnHub: true, Host: "hub.example.test", HubPort: 9000, SignInPort: 9000},
		"an issuer and our own": {OwnHub: true, Host: "hub.example.test", OIDCIssuer: "https://login.example.test"},
	} {
		i := &Installer{a: a}
		i.a.Defaults()
		if err := i.check(); err == nil {
			t.Errorf("%s: no problem", what)
		}
	}
	i := &Installer{a: Answers{OwnHub: true, Host: "hub.example.test"}}
	i.a.Defaults()
	if err := i.check(); err != nil {
		t.Fatal(err)
	}
}
