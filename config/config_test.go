package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiviarium/magpie/config"
)

const good = `{
  "dataDir": "/var/lib/magpie",
  "secretKeyFile": "/var/lib/magpie/secrets/seal.key",
  "database": {"urlFile": "/var/lib/magpie/secrets/database-url"},
  "hub": {"link": "sparrow://node?url=wss://hub.example.test/sparrow/ws&id=magpie", "keyFile": "/var/lib/magpie/secrets/controller.key"},
  "access": {"admins": ["group:admin@login.example.test"], "members": ["group:member@login.example.test"]}
}`

func TestReadServer(t *testing.T) {
	dir := t.TempDir()
	read := func(s string) (*config.Server, error) {
		p := filepath.Join(dir, "server.json")
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return config.ReadServer(p)
	}
	c, err := read(good)
	if err != nil {
		t.Fatal(err)
	}
	if c.Hub.Slice != "magpie" || c.Hub.LinkCredentialFile != "/var/lib/magpie/secrets/link-credential" {
		t.Fatalf("defaults: %+v", c.Hub)
	}
	// Sign-in fills in its defaults, and its groups are the default access.
	noAccess := strings.Replace(good, `"access": {"admins": ["group:admin@login.example.test"], "members": ["group:member@login.example.test"]}`,
		`"signIn": {"enabled": true, "issuer": "https://hub.example.test:8443", "trustedProxies": ["10.0.0.0/8", "192.0.2.1"]}`, 1)
	c, err = read(noAccess)
	if err != nil {
		t.Fatal(err)
	}
	if s := c.SignIn; s.IssuerID != "hub.example.test" || s.Listen != ":8443" || s.Passwords == nil || !*s.Passwords ||
		c.Access.Admins[0] != "group:admin@hub.example.test" || c.Access.Members[0] != "group:member@hub.example.test" ||
		c.CAFile() != "/var/lib/magpie/signin-ca.crt" {
		t.Fatalf("sign-in defaults: %+v %+v", s, c.Access)
	}
	for _, bad := range []struct{ json, want string }{
		{strings.Replace(noAccess, "https://hub", "http://hub", 1), "not an https URL"},
		{strings.Replace(noAccess, `"10.0.0.0/8"`, `"ten"`, 1), "signIn.trustedProxies"},
		{strings.Replace(noAccess, `"enabled": true`, `"enabled": true, "tlsCert": "/etc/ssl/a.crt"`, 1), "go together"},
		{strings.Replace(good, `"dataDir"`, `"dataDirectory"`, 1), "unknown field"},
		{strings.Replace(good, `"keyFile"`, `"key"`, 1), "unknown field"},
		{strings.Replace(good, `"group:admin@login.example.test"`, `"user:ada@login.example.test"`, 1), "not a group"},
		{strings.Replace(good, `"link": "sparrow`, `"slice": "a.b", "link": "sparrow`, 1), "not a slice ID"},
		{strings.Replace(good, `"urlFile": "/var/lib/magpie/secrets/database-url"`, ``, 1), "database.urlFile is required"},
	} {
		if _, err := read(bad.json); err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("%s: %v", bad.want, err)
		}
	}
}
