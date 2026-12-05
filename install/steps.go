package install

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aiviarium/sparrow/go/keyauth"

	"github.com/aiviarium/magpie/config"
	"github.com/aiviarium/magpie/seal"
	"github.com/aiviarium/magpie/serve"
	"github.com/aiviarium/magpie/upgrade"
)

func (i *Installer) steps() []step {
	s := []step{
		{"account", "the system account " + config.Account, i.account},
		{"directories", i.l.Etc + " and " + i.l.Data + " (secrets 0700)", i.directories},
		{"binary", "this program as " + i.l.Binary, i.binary},
		{"secrets", "the sealing key, the controller key and the link credential, in " + i.l.Secrets(), i.secrets},
	}
	if i.a.Postgres() {
		s = append(s,
			step{"docker", "Docker from Ubuntu's packages (docker.io), when missing", i.docker},
			step{"postgres", PostgresImage + " as " + PostgresName + " on 127.0.0.1:" + strconv.Itoa(i.a.PostgresPort) + ", with the database and role " + DatabaseName, i.postgres})
	}
	if !i.a.NoLiveDocuments {
		s = append(s, step{"bun", "Bun " + BunVersion + " as " + i.l.Bun() + ", checked against its SHASUMS256.txt", i.bun})
	}
	if i.a.OwnHub {
		s = append(s,
			step{"sparrow", "Sparrow's newest release that suits this Magpie as " + i.l.Sparrow() + ", checked against its signed SHA256SUMS", i.sparrow},
			step{"hub config", i.l.hubConfig() + " and the hub's bootstrap credential", i.hubConfig},
			step{"hub start", HubUnit + " on port " + strconv.Itoa(i.a.HubPort) + "; wait for its pin", i.startHub})
	}
	hub := "the slice " + config.DefaultSlice + " of the hub, added with --hub-admin-token-file when the hub lacks it"
	if i.link != nil {
		hub = "the slice " + config.DefaultSlice + " of " + i.link.URL + ", added with --hub-admin-token-file when the hub lacks it"
	}
	s = append(s,
		step{"server config", i.l.ServerFile(), i.serverConfig},
		step{"hub", hub, i.hub},
		step{"units", ServeUnit + " and the upgrade's " + upgrade.UpgradePath, i.units},
		step{"linked", "wait until magpie serve has dialed in to the hub", i.linked})
	if i.a.signIn() {
		s = append(s, step{"first invite", "the first administrator's invite, kept in " + i.secretPath(firstInviteFile), i.firstInvite})
	}
	return s
}

func (i *Installer) account(ctx context.Context) (string, error) {
	if _, err := i.run(ctx, "id", "-u", config.Account); err == nil {
		return "exists", nil
	}
	if _, err := i.run(ctx, "useradd", "--system", "--home-dir", i.l.Data, "--no-create-home", "--shell", "/usr/sbin/nologin", "--user-group", config.Account); err != nil {
		return "", err
	}
	return "created", nil
}

func (i *Installer) ids() (uid, gid int, err error) {
	if i.o.IDs != nil {
		return i.o.IDs()
	}
	u, err := user.Lookup(config.Account)
	if err != nil {
		return 0, 0, fmt.Errorf("the account %s: %w", config.Account, err)
	}
	uid, _ = strconv.Atoi(u.Uid)
	gid, _ = strconv.Atoi(u.Gid)
	return uid, gid, nil
}

// ensureDir makes a directory with an owner and mode; it reports whether
// anything changed.
func ensureDir(path string, mode os.FileMode, uid, gid int) (bool, error) {
	changed := false
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(path, mode); err != nil {
			return false, err
		}
		changed = true
		fi, err = os.Stat(path)
	}
	if err != nil {
		return false, err
	}
	if fi.Mode().Perm() != mode {
		if err := os.Chmod(path, mode); err != nil {
			return false, err
		}
		changed = true
	}
	if owner(fi) != [2]int{uid, gid} {
		if err := os.Chown(path, uid, gid); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}

func (i *Installer) directories(context.Context) (string, error) {
	uid, gid, err := i.ids()
	if err != nil {
		return "", err
	}
	root := [2]int{0, 0}
	if i.o.root != nil {
		root = *i.o.root
	}
	changed := false
	for _, d := range []struct {
		path     string
		mode     os.FileMode
		uid, gid int
	}{{i.l.Etc, 0o755, root[0], root[1]}, {i.l.Data, 0o750, uid, gid}, {i.l.Secrets(), 0o700, uid, gid}, {i.l.Lib, 0o755, root[0], root[1]},
		{i.l.Upgrade().Dir, 0o755, root[0], root[1]}, {i.l.Upgrade().RequestDir, 0o750, uid, gid}} {
		c, err := ensureDir(d.path, d.mode, d.uid, d.gid)
		if err != nil {
			return "", err
		}
		changed = changed || c
	}
	if changed {
		return "made", nil
	}
	return "exist", nil
}

func fileHash(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func (i *Installer) binary(context.Context) (string, error) {
	src := i.o.Executable
	if src == "" {
		var err error
		if src, err = os.Executable(); err != nil {
			return "", err
		}
	}
	if fileHash(src) == fileHash(i.l.Binary) {
		return "up to date", nil
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(i.l.Binary), 0o755); err != nil {
		return "", err
	}
	if err := writeFile(i.l.Binary, b, 0o755); err != nil {
		return "", err
	}
	i.binaryChanged = true
	return "installed", nil
}

func (i *Installer) docker(ctx context.Context) (string, error) {
	detail := "present"
	if _, err := i.run(ctx, "sh", "-c", "command -v docker"); err != nil {
		if _, err := i.run(ctx, "apt-get", "update", "-q"); err != nil {
			return "", fmt.Errorf("apt-get update: %w", err)
		}
		if _, err := i.run(ctx, "apt-get", "install", "-y", "-q", "--no-install-recommends", "docker.io"); err != nil {
			return "", fmt.Errorf("installing docker.io: %w", err)
		}
		detail = "installed docker.io"
	}
	if _, err := i.run(ctx, "systemctl", "enable", "--now", "docker"); err != nil {
		return "", err
	}
	err := poll(ctx, "Docker", ReadyTimeout, time.Second, func(ctx context.Context) error {
		_, err := i.run(ctx, "docker", "info", "--format", "{{.ServerVersion}}")
		return err
	})
	if err != nil {
		return "", err
	}
	if _, err := i.run(ctx, "docker", "image", "inspect", PostgresImage); err != nil {
		if _, err := i.run(ctx, "docker", "pull", "-q", PostgresImage); err != nil {
			return "", fmt.Errorf("pulling %s: %w", PostgresImage, err)
		}
		detail += ", pulled " + PostgresImage
	}
	return detail, nil
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ensureSecret writes a new secret file, the magpie account's, unless
// there is one. The value never goes to the output.
func (i *Installer) ensureSecret(name string, gen func() string) (bool, error) {
	path := filepath.Join(i.l.Secrets(), name)
	created := false
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := writeFile(path, []byte(gen()+"\n"), 0o600); err != nil {
			return false, err
		}
		created = true
	} else if err != nil {
		return false, err
	}
	return created, i.own(path)
}

// own makes a secret the magpie account's, readable by it alone.
func (i *Installer) own(path string) error {
	uid, gid, err := i.ids()
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	return os.Chown(path, uid, gid)
}

func (i *Installer) secretPath(name string) string { return filepath.Join(i.l.Secrets(), name) }

// databaseURL is the file the store's URL is read from.
func (i *Installer) databaseURL() string {
	if i.a.DatabaseURLFile != "" {
		return i.a.DatabaseURLFile
	}
	return i.secretPath(DatabaseURLFile)
}

func (i *Installer) secrets(context.Context) (string, error) {
	var made []string
	for _, s := range []struct {
		name string
		gen  func() string
	}{{sealKeyFile, seal.Generate}, {postgresPass, func() string { return randHex(24) }}} {
		if s.name == postgresPass && !i.a.Postgres() {
			continue
		}
		c, err := i.ensureSecret(s.name, s.gen)
		if err != nil {
			return "", err
		}
		if c {
			made = append(made, s.name)
		}
	}
	if i.a.Postgres() {
		pw, err := config.ReadSecret(i.secretPath(postgresPass))
		if err != nil {
			return "", err
		}
		url := fmt.Sprintf("postgres://%s:%s@127.0.0.1:%d/%s?sslmode=disable", DatabaseName, pw, i.a.PostgresPort, DatabaseName)
		if _, err := i.ensureSecret(DatabaseURLFile, func() string { return url }); err != nil {
			return "", err
		}
	}
	key := i.secretPath(controllerFile)
	if _, err := os.Stat(key); errors.Is(err, os.ErrNotExist) {
		made = append(made, controllerFile)
	}
	if _, err := keyauth.LoadOrCreate(key); err != nil {
		return "", err
	}
	if err := i.own(key); err != nil {
		return "", err
	}
	cred := i.secretPath(linkCredFile)
	if _, err := os.Stat(cred); errors.Is(err, os.ErrNotExist) {
		made = append(made, linkCredFile)
	}
	if _, err := serve.LinkCredential(cred); err != nil {
		return "", err
	}
	if err := i.own(cred); err != nil {
		return "", err
	}
	if len(made) == 0 {
		return "exist", nil
	}
	return "made " + strings.Join(made, ", "), nil
}

// serverConfigValue is the server.json the answers make.
func (i *Installer) serverConfigValue() config.Server {
	c := config.Server{
		DataDir:       i.l.Data,
		SecretKeyFile: i.secretPath(sealKeyFile),
		Database:      config.Database{URLFile: i.databaseURL()},
		Hub:           config.Hub{Link: i.a.Hub, KeyFile: i.secretPath(controllerFile), Slice: config.DefaultSlice, TLSPin: i.hubPin, Address: i.hubAddress},
		Access:        config.Access{Admins: nonNil(i.a.AdminGroups), Members: nonNil(i.a.MemberGroups)},
		Release:       config.Release{Repo: "aiviarium/magpie"},
	}
	if !i.a.NoLiveDocuments {
		c.Documents.Bun = i.l.Bun()
	}
	if i.a.signIn() {
		c.SignIn = config.SignIn{Enabled: true, Issuer: i.a.signInIssuer(), IssuerID: i.a.IssuerID,
			Listen: ":" + strconv.Itoa(i.a.SignInPort), TLSCert: i.a.TLSCert, TLSKey: i.a.TLSKey, Redirects: i.a.Redirects}
	}
	return c
}

// serverConfig writes server.json, keeping what an administrator set in it
// by hand that the install has no flag for.
func (i *Installer) serverConfig(context.Context) (string, error) {
	c := i.serverConfigValue()
	if cur, err := config.ReadServer(i.l.ServerFile()); err == nil {
		c.Settings, c.Release = cur.Settings, cur.Release
		c.SignIn.TrustedProxies, c.SignIn.Passwords = cur.SignIn.TrustedProxies, cur.SignIn.Passwords
		if len(c.SignIn.Redirects) == 0 {
			c.SignIn.Redirects = cur.SignIn.Redirects
		}
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return "", err
	}
	b = append(b, '\n')
	if cur, err := os.ReadFile(i.l.ServerFile()); err == nil && bytes.Equal(cur, b) {
		return "up to date", nil
	}
	if err := writeFile(i.l.ServerFile(), b, 0o644); err != nil {
		return "", err
	}
	i.unitsChanged = true // magpie serve reads it when it starts
	return "written", nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// writeFile writes a file, replacing it whole.
func writeFile(path string, b []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
