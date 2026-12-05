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
	for _, bad := range []struct{ json, want string }{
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
