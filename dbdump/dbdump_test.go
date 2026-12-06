package dbdump

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiviarium/magpie/config"
)

// recorded runs no command: it records it.
type recorded struct{ cmds []string }

func (r *recorded) Run(_ context.Context, _ io.Reader, name string, args ...string) ([]byte, error) {
	r.cmds = append(r.cmds, strings.Join(append([]string{name}, args...), " "))
	return nil, nil
}

func TestCommands(t *testing.T) {
	ctx := context.Background()
	sys := &recorded{}
	db := Database{Container: "magpie-postgres", Name: "magpie"}
	if err := Dump(ctx, sys, db, "/tmp/out.dump"); err != nil {
		t.Fatal(err)
	}
	if err := Restore(ctx, sys, db, "/tmp/in.dump"); err != nil {
		t.Fatal(err)
	}
	want := "docker exec magpie-postgres pg_dump -U magpie -Fc -f /tmp/magpie-before.dump magpie|" +
		"docker cp magpie-postgres:/tmp/magpie-before.dump /tmp/out.dump|" +
		"docker exec magpie-postgres rm -f /tmp/magpie-before.dump|" +
		"docker cp /tmp/in.dump magpie-postgres:/tmp/magpie-before.dump|" +
		"docker exec magpie-postgres pg_restore -U magpie -d magpie --clean --if-exists --single-transaction /tmp/magpie-before.dump|" +
		"docker exec magpie-postgres rm -f /tmp/magpie-before.dump"
	if got := strings.Join(sys.cmds, "|"); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestInsideNamesTheContainerFile(t *testing.T) {
	ctx := context.Background()
	sys := &recorded{}
	db := Database{Container: "magpie-postgres", Name: "magpie", Inside: "/tmp/magpie-backup-123.dump"}
	if err := Dump(ctx, sys, db, "/tmp/out.dump"); err != nil {
		t.Fatal(err)
	}
	if err := Restore(ctx, sys, db, "/tmp/in.dump"); err != nil {
		t.Fatal(err)
	}
	want := "docker exec magpie-postgres pg_dump -U magpie -Fc -f /tmp/magpie-backup-123.dump magpie|" +
		"docker cp magpie-postgres:/tmp/magpie-backup-123.dump /tmp/out.dump|" +
		"docker exec magpie-postgres rm -f /tmp/magpie-backup-123.dump|" +
		"docker cp /tmp/in.dump magpie-postgres:/tmp/magpie-backup-123.dump|" +
		"docker exec magpie-postgres pg_restore -U magpie -d magpie --clean --if-exists --single-transaction /tmp/magpie-backup-123.dump|" +
		"docker exec magpie-postgres rm -f /tmp/magpie-backup-123.dump"
	if got := strings.Join(sys.cmds, "|"); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestURLCommandsKeepThePasswordOutOfArgv(t *testing.T) {
	ctx := context.Background()
	sys := &recorded{}
	db := Database{URL: "postgres://magpie:a-secret@127.0.0.1:5432/magpie?sslmode=disable"}
	t.Setenv("PGPASSWORD", "")
	if err := Dump(ctx, sys, db, "/tmp/out.dump"); err != nil {
		t.Fatal(err)
	}
	if err := Restore(ctx, sys, db, "/tmp/in.dump"); err != nil {
		t.Fatal(err)
	}
	want := "pg_dump -Fc -f /tmp/out.dump -d postgres://magpie@127.0.0.1:5432/magpie?sslmode=disable|" +
		"pg_restore -d postgres://magpie@127.0.0.1:5432/magpie?sslmode=disable --clean --if-exists --single-transaction /tmp/in.dump"
	got := strings.Join(sys.cmds, "|")
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if strings.Contains(got, "a-secret") {
		t.Fatal("the password is on a command line")
	}
	if v := os.Getenv("PGPASSWORD"); v != "" {
		t.Fatalf("the password stayed in the environment: %q", v)
	}
}

func TestOf(t *testing.T) {
	dir := t.TempDir()
	secrets := filepath.Join(dir, "secrets")
	if err := os.MkdirAll(secrets, 0o700); err != nil {
		t.Fatal(err)
	}
	managed := filepath.Join(secrets, "database-url")
	if err := os.WriteFile(managed, []byte("postgres://magpie:pw@127.0.0.1/magpie"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &config.Server{DataDir: dir, Database: config.Database{URLFile: managed}}
	if got := Of(c, "postgres://x"); !got.Docker() || got.Container != "magpie-postgres" {
		t.Fatalf("the managed database: %+v", got)
	}
	other := filepath.Join(t.TempDir(), "db-url")
	if err := os.WriteFile(other, []byte("postgres://x"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.Database.URLFile = other
	if got := Of(c, "postgres://x"); got.Docker() || got.URL != "postgres://x" {
		t.Fatalf("another database: %+v", got)
	}
	if s := (Database{URL: "postgres://magpie:a-secret@127.0.0.1/magpie"}).String(); strings.Contains(s, "a-secret") {
		t.Fatalf("the password in the name: %s", s)
	}
}
