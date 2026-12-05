package install

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/aiviarium/sparrow/go/client"
	"github.com/aiviarium/sparrow/go/compat"
	"github.com/aiviarium/sparrow/go/names"

	"github.com/aiviarium/magpie/config"
	"github.com/aiviarium/magpie/release"
	"github.com/aiviarium/magpie/signin"
)

// The hub of --own-hub: a plain sparrow hub from Sparrow's newest release
// that suits this Magpie, as the unit magpie-hub.
const (
	// SparrowRepo is where Sparrow's releases are published.
	SparrowRepo = "aiviarium/sparrow"
	// hubBootstrapFile is the hub's bootstrap administrator's credential,
	// which the install uses once to add Magpie's slice.
	hubBootstrapFile = "hub-bootstrap"
	hubBootstrap     = "user:bootstrap"
	firstInviteFile  = "first-invite"
)

// hubDir is the hub's state; hubConfig its static config; addrFile where
// it writes its endpoints once it listens.
func (l Layout) hubDir() string    { return filepath.Join(l.Data, "hub") }
func (l Layout) hubConfig() string { return filepath.Join(l.Etc, "hub.json") }
func (l Layout) addrFile() string  { return filepath.Join(l.hubDir(), "addrs.json") }

// Sparrow is where the sparrow program goes.
func (l Layout) Sparrow() string { return filepath.Join(l.Lib, "sparrow") }

// signInIssuer is the URL of Magpie's own issuer.
func (a *Answers) signInIssuer() string {
	return "https://" + net.JoinHostPort(a.Host, strconv.Itoa(a.SignInPort))
}

// signIn reports whether Magpie runs its own sign-in.
func (a *Answers) signIn() bool { return (a.OwnHub || a.SignIn) && !a.NoSignIn }

func (i *Installer) checkOwnHub(add func(what, fix string)) {
	a := &i.a
	if a.Hub != "" {
		add("--own-hub and --hub both given", "pass one: --own-hub installs a hub here, --hub joins one")
	}
	if a.SignIn {
		add("--sign-in with --own-hub", "leave --sign-in out: the own hub's sign-in is on unless --no-sign-in")
	}
	if a.Host == "" || strings.ContainsAny(a.Host, "/: ") {
		add(fmt.Sprintf("%q is not a host name", a.Host), "pass --host with the DNS name or address people reach this server at")
	}
	if a.HubPort < 1 || a.HubPort > 65535 {
		add(fmt.Sprintf("%d is not a port", a.HubPort), "pass --hub-port with a free port")
	}
	if a.signIn() && a.HubPort == a.SignInPort {
		add("the hub and the sign-in share a port", "pass different --hub-port and --sign-in-port")
	}
	if (a.TLSCert == "") != (a.TLSKey == "") {
		add("only one of --tls-cert and --tls-key", "pass both, or neither for a self-signed certificate")
	}
	if a.NoSignIn && a.OIDCIssuer == "" {
		add("no way for people to sign in", "leave Magpie's own sign-in on, or pass --oidc-issuer and --issuer-id")
	}
	if a.OIDCIssuer != "" && !a.NoSignIn {
		add("--oidc-issuer with Magpie's own sign-in", "pass --no-sign-in with --oidc-issuer")
	}
	if a.IssuerID != "" && !names.IsNodeID(a.IssuerID) {
		add(fmt.Sprintf("%q is not an issuer id", a.IssuerID), "pass --issuer-id of lowercase letters, digits, dots and dashes")
	}
}

// checkSignIn checks the answers of Magpie's own sign-in; with OwnHub,
// checkOwnHub checks what they share with the hub.
func (i *Installer) checkSignIn(add func(what, fix string)) {
	a := &i.a
	if a.SignInPort < 1 || a.SignInPort > 65535 {
		add(fmt.Sprintf("%d is not a port", a.SignInPort), "pass --sign-in-port with a free port")
	}
	for _, r := range a.Redirects {
		if u, err := url.Parse(r); err != nil || u.Scheme != "https" || u.Host == "" {
			add(fmt.Sprintf("%q is not a redirect", r), "pass --redirect with an https:// URL")
		}
	}
	if a.OwnHub {
		return
	}
	if a.Host == "" || strings.ContainsAny(a.Host, "/: ") {
		add(fmt.Sprintf("%q is not a host name", a.Host), "pass --host with the DNS name or address people reach the sign-in at")
	}
	if (a.TLSCert == "") != (a.TLSKey == "") {
		add("only one of --tls-cert and --tls-key", "pass both, or neither for a self-signed certificate")
	}
}

// printIssuer says what the hub's administrator adds for the hub to trust
// the sign-in, when Magpie joins a hub.
func (i *Installer) printIssuer() {
	fmt.Fprintf(i.out, "The hub trusts Magpie's sign-in once its administrator adds the issuer:\n  issuer    %s\n  id        %s\n  client    %s\n",
		i.a.signInIssuer(), i.a.IssuerID, signin.ClientID)
	if i.a.TLSCert == "" {
		sc := i.serverConfigValue()
		fmt.Fprintf(i.out, "  CA file   %s (copy it to the hub; it signs the sign-in's certificate)\n", sc.CAFile())
	}
}

// pickSparrow is Sparrow's newest release whose manifest provides what
// this Magpie requires of a hub.
func (i *Installer) pickSparrow(ctx context.Context) (string, map[string][]byte, error) {
	src := i.sparrowSource()
	tags, err := src.Releases(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("the releases of Sparrow: %w", err)
	}
	requires := release.Manifest(i.o.Version, "").Requires
	var why []string
	for _, tag := range tags {
		_, m, err := src.Manifest(ctx, tag)
		if err != nil {
			why = append(why, tag+": "+err.Error())
			continue
		}
		bad := ""
		for _, p := range compat.Check(requires, m.Provides) {
			if p.Severity == compat.Error {
				bad = fmt.Sprintf("it provides %s %s, and Magpie needs %s", p.Contract, p.Have, p.Want)
				break
			}
		}
		if bad != "" {
			why = append(why, tag+": "+bad)
			continue
		}
		sums, err := src.Sums(ctx, tag)
		if err != nil {
			return "", nil, err
		}
		return tag, sums, nil
	}
	return "", nil, fmt.Errorf("no release of Sparrow suits this Magpie: %s", strings.Join(why, "; "))
}

func (i *Installer) sparrowSource() release.Source {
	if i.o.Sparrow != nil {
		return *i.o.Sparrow
	}
	if i.spSrc == nil {
		said := map[string]bool{} // the pick and the download read the same sums
		i.spSrc = &release.Source{Repo: SparrowRepo, URL: i.a.SparrowURL, Warn: func(msg string) {
			if !said[msg] {
				said[msg] = true
				fmt.Fprintf(i.out, "\n  warning: %s\n  ", msg)
			}
		}}
	}
	return *i.spSrc
}

// sparrow installs the sparrow program of the release pickSparrow chose,
// checked against its SHA256SUMS.
func (i *Installer) sparrow(ctx context.Context) (string, error) {
	tag, sums, err := i.pickSparrow(ctx)
	if err != nil {
		return "", err
	}
	name := "sparrow-linux-" + runtime.GOARCH
	sum, ok := sums[name]
	if !ok {
		return "", fmt.Errorf("Sparrow %s has no %s", tag, name)
	}
	path := i.l.Sparrow()
	if fileHash(path) == hex.EncodeToString(sum) {
		return tag + ", up to date", nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	tmp, err := i.sparrowSource().Download(ctx, tag, name, filepath.Dir(path), sum)
	if err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	i.hubChanged = true
	return "installed " + tag, nil
}

// hubConfigFile is the hub's static config: the sparrow hub's own format.
type hubConfigFile struct {
	WebTransport string `json:"webtransport"`
	WebSocket    string `json:"websocket"`
	TLS          *struct {
		Cert string `json:"cert"`
		Key  string `json:"key"`
	} `json:"tls,omitempty"`
	SelfSigned bool             `json:"selfSigned,omitempty"`
	Hosts      []string         `json:"hosts,omitempty"`
	DataDir    string           `json:"dataDir"`
	Bootstrap  []hubBootstrapAd `json:"bootstrap"`
	Issuers    []hubIssuer      `json:"issuers,omitempty"`
	Keys       bool             `json:"keys"`
	Web        bool             `json:"web"`
}

type hubBootstrapAd struct {
	Principal      string `json:"principal"`
	CredentialFile string `json:"credentialFile"`
}

type hubIssuer struct {
	ID       string `json:"id,omitempty"`
	Issuer   string `json:"issuer"`
	ClientID string `json:"clientId,omitempty"`
	CAFile   string `json:"caFile,omitempty"`
}

// hubConfig writes the hub's config and its bootstrap credential, and the
// sign-in's CA when Magpie signs people in with its own certificate.
func (i *Installer) hubConfig(context.Context) (string, error) {
	a := &i.a
	if _, err := i.ensureSecret(hubBootstrapFile, func() string { return randHex(32) }); err != nil {
		return "", err
	}
	port := ":" + strconv.Itoa(a.HubPort)
	c := hubConfigFile{WebTransport: port, WebSocket: port, DataDir: i.l.hubDir(), Keys: true, Web: true,
		Bootstrap: []hubBootstrapAd{{Principal: hubBootstrap, CredentialFile: i.secretPath(hubBootstrapFile)}}}
	if a.TLSCert != "" {
		c.TLS = &struct {
			Cert string `json:"cert"`
			Key  string `json:"key"`
		}{a.TLSCert, a.TLSKey}
	} else {
		c.SelfSigned, c.Hosts = true, []string{a.Host, "127.0.0.1"}
	}
	if a.signIn() {
		is := hubIssuer{ID: a.IssuerID, Issuer: a.signInIssuer(), ClientID: signin.ClientID}
		if a.TLSCert == "" {
			// The sign-in's certificate is Magpie's own CA's, which the
			// hub checks the issuer against.
			sc := i.serverConfigValue()
			if _, err := signin.OwnCerts(sc.CAFile(), sc.CAKeyFile(), []string{a.Host}, nil); err != nil {
				return "", err
			}
			for _, f := range []string{sc.CAFile(), sc.CAKeyFile()} {
				if err := i.own(f); err != nil {
					return "", err
				}
			}
			is.CAFile = sc.CAFile()
		}
		c.Issuers = []hubIssuer{is}
	} else if a.OIDCIssuer != "" {
		c.Issuers = []hubIssuer{{ID: a.IssuerID, Issuer: a.OIDCIssuer}}
	}
	uid, gid, err := i.ids()
	if err != nil {
		return "", err
	}
	if _, err := ensureDir(i.l.hubDir(), 0o750, uid, gid); err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return "", err
	}
	b = append(b, '\n')
	if cur, err := os.ReadFile(i.l.hubConfig()); err == nil && bytes.Equal(cur, b) {
		return "up to date", nil
	}
	if err := writeFile(i.l.hubConfig(), b, 0o644); err != nil {
		return "", err
	}
	i.hubChanged = true
	return "written", nil
}

// hubUnit is the hub's systemd unit.
func (i *Installer) hubUnit() string {
	return `[Unit]
Description=Sparrow hub of Magpie (--own-hub)
After=network-online.target
Wants=network-online.target

[Service]
User=` + config.Account + `
Group=` + config.Account + `
ExecStart=` + i.l.Sparrow() + ` hub -config ` + i.l.hubConfig() + ` -addr-file ` + i.l.addrFile() + `
Restart=always
RestartSec=2
AmbientCapabilities=CAP_NET_BIND_SERVICE
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
ReadWritePaths=` + i.l.hubDir() + `

[Install]
WantedBy=multi-user.target
`
}

// hubAddrs is what the hub writes to its addr file.
type hubAddrs struct {
	WebSocket string `json:"websocket"`
	Pin       string `json:"pin"`
}

// startHub starts the hub, waits for its endpoints, and sets the link
// magpie serve dials it with: WebSocket on loopback, pinned to the key of
// its certificate, which stays across restarts.
func (i *Installer) startHub(ctx context.Context) (string, error) {
	changed, err := i.writeUnit(ctx, HubUnit, i.hubUnit())
	if err != nil {
		return "", err
	}
	verb := "start"
	if changed || i.hubChanged {
		verb = "restart"
		_ = os.Remove(i.l.addrFile())
	}
	if _, err := i.run(ctx, "systemctl", "enable", HubUnit); err != nil {
		return "", err
	}
	if _, err := i.run(ctx, "systemctl", verb, HubUnit); err != nil {
		return "", err
	}
	var ad hubAddrs
	err = poll(ctx, "the hub writes "+i.l.addrFile(), ReadyTimeout, 500*time.Millisecond, func(context.Context) error {
		b, err := os.ReadFile(i.l.addrFile())
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &ad); err != nil || ad.WebSocket == "" || ad.Pin == "" {
			return errors.New("not ready")
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("%w; see `journalctl -u %s`", err, HubUnit)
	}
	// Its WebSocket endpoint, dialed on loopback: the host name may not
	// resolve on the server itself, and it names the hub to keys.
	u, err := url.Parse(ad.WebSocket)
	if err != nil {
		return "", fmt.Errorf("the hub's endpoints in %s: %w", i.l.addrFile(), err)
	}
	i.hubAddress = net.JoinHostPort("127.0.0.1", u.Port())
	i.link = &client.NodeLink{URL: ad.WebSocket, ID: config.DefaultSlice}
	i.hubPin = ad.Pin
	i.a.Hub, i.a.HubAdminTokenFile = i.link.String(), i.secretPath(hubBootstrapFile)
	if verb == "restart" {
		return "restarted, pin " + ad.Pin[:12] + "…", nil
	}
	return "running, pin " + ad.Pin[:12] + "…", nil
}

// firstInvite makes the first administrator's invite once, prints it and
// keeps it in secrets/first-invite.
func (i *Installer) firstInvite(ctx context.Context) (string, error) {
	path := i.secretPath(firstInviteFile)
	if b, err := os.ReadFile(path); err == nil {
		fmt.Fprintf(i.out, "\n  the first invite is in %s: %s\n  ", path, strings.TrimSpace(string(b)))
		return "made before", nil
	}
	invite := i.o.Invite
	if invite == nil {
		invite = func(ctx context.Context) (string, time.Time, error) {
			return Invite(ctx, config.SocketPath, true, "", "", 0)
		}
	}
	link, exp, err := invite(ctx)
	if err != nil {
		return "", err
	}
	if err := writeFile(path, []byte(link+"\n"), 0o600); err != nil {
		return "", err
	}
	if err := i.own(path); err != nil {
		return "", err
	}
	fmt.Fprintf(i.out, "\n  open this link to make the first administrator (until %s):\n  %s\n  ", exp.Local().Format(time.DateTime), link)
	return "made, kept in " + path, nil
}

// printLogin says how to sign in to the own hub from another machine.
func (i *Installer) printLogin() {
	cmd := fmt.Sprintf("magpie login --hub https://%s --pin %s", net.JoinHostPort(i.a.Host, strconv.Itoa(i.a.HubPort)), i.hubPin)
	if i.a.signIn() && i.a.TLSCert == "" {
		sc := i.serverConfigValue()
		if b, err := os.ReadFile(sc.CAFile()); err == nil {
			if blk, _ := pem.Decode(b); blk != nil {
				if ca, err := x509.ParseCertificate(blk.Bytes); err == nil {
					sum := sha256.Sum256(ca.RawSubjectPublicKeyInfo)
					cmd += " --sign-in-ca-pin " + hex.EncodeToString(sum[:])
				}
			}
		}
	}
	fmt.Fprintf(i.out, "Sign in from another machine with:\n  %s\n", cmd)
}
