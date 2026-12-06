package install

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiviarium/magpie/release"
)

// fakeServer answers the commands InstallRemote runs over SSH.
type fakeServer struct {
	files       map[string][]byte
	cmds        []string
	installs    []string
	failInstall bool
}

func (f *fakeServer) ssh(_ context.Context, stdin io.Reader, out io.Writer, args ...string) ([]byte, error) {
	cmd := args[len(args)-1]
	f.cmds = append(f.cmds, cmd)
	switch {
	case strings.HasPrefix(cmd, "id -u;"):
		return []byte("0\nLinux\nx86_64\n"), nil
	case strings.HasPrefix(cmd, "sha256sum"):
		return nil, nil
	case strings.Contains(cmd, "cat > "):
		b, _ := io.ReadAll(stdin)
		path := strings.ReplaceAll(strings.Fields(cmd[strings.Index(cmd, "cat > ")+6:])[0], "'", "")
		f.files[strings.TrimSuffix(path, ".new")] = b
		return nil, nil
	case strings.Contains(cmd, "'server' 'install'"):
		f.installs = append(f.installs, cmd)
		if f.failInstall {
			return nil, fmt.Errorf("the made-up install failed")
		}
		if out != nil {
			_, _ = io.WriteString(out, "Magpie is installed.\n")
		}
		return nil, nil
	}
	return nil, nil
}

// mirror serves one release whose program is program.
func mirror(t *testing.T, program []byte) *release.Source {
	t.Helper()
	sum := sha256.Sum256(program)
	mux := http.NewServeMux()
	mux.HandleFunc("/mirror/latest", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("v0.9.1\n")) })
	mux.HandleFunc("/mirror/v0.9.1/SHA256SUMS", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, "%s  magpie-linux-amd64\n", hex.EncodeToString(sum[:]))
	})
	mux.HandleFunc("/mirror/v0.9.1/magpie-linux-amd64", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(program) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &release.Source{URL: srv.URL + "/mirror", Warn: func(string) {}}
}

func TestInstallRemote(t *testing.T) {
	program := []byte("#!/bin/sh\necho a made-up magpie\n")
	src := mirror(t, program)
	f := &fakeServer{files: map[string][]byte{}}
	db := filepath.Join(t.TempDir(), "db-url")
	if err := os.WriteFile(db, []byte("postgres://magpie:made-up@db.example.test/magpie\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := InstallRemote(context.Background(), RemoteOptions{
		Target: "root@203.0.113.7", Answers: Answers{Hub: "sparrow://node?url=wss://hub.example.test/ws&id=magpie&pin=AAAA", DatabaseURLFile: db},
		Yes: true, Version: "0.9.1", Source: src, SSH: f.ssh, Out: &out,
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !bytes.Equal(f.files[RemoteDir+"/magpie"], program) {
		t.Fatal("the release's program did not go to the server")
	}
	if got := f.files[RemoteDir+"/database-url"]; !bytes.Contains(got, []byte("postgres://magpie")) {
		t.Fatalf("the database URL did not go to the server: %q", got)
	}
	if len(f.installs) != 1 {
		t.Fatalf("installs: %q", f.installs)
	}
	for _, want := range []string{"'--yes'", "'--hub' 'sparrow://node?", "'--database-url-file' '" + RemoteDir + "/database-url'"} {
		if !strings.Contains(f.installs[0], want) {
			t.Errorf("the install lacks %s: %s", want, f.installs[0])
		}
	}
	if !strings.Contains(out.String(), "Magpie is installed.") {
		t.Errorf("the server's output was not streamed:\n%s", out.String())
	}
}

func TestInstallRemoteRemovesTheHubAdminToken(t *testing.T) {
	program := []byte("#!/bin/sh\necho a made-up magpie\n")
	src := mirror(t, program)
	token := filepath.Join(t.TempDir(), "hub-admin-token")
	if err := os.WriteFile(token, []byte("made-up-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		failed bool
	}{
		{name: "after an install"},
		{name: "after a failed install", failed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeServer{files: map[string][]byte{}, failInstall: tc.failed}
			var out bytes.Buffer
			err := InstallRemote(context.Background(), RemoteOptions{
				Target: "root@203.0.113.7", Answers: Answers{HubAdminTokenFile: token},
				Yes: true, Version: "0.9.1", Source: src, SSH: f.ssh, Out: &out,
			})
			if tc.failed {
				if err == nil {
					t.Fatal("the failed install was not returned")
				}
			} else if err != nil {
				t.Fatalf("%v\n%s", err, out.String())
			}
			if len(f.cmds) == 0 {
				t.Fatal("no commands ran")
			}
			if last, want := f.cmds[len(f.cmds)-1], "rm -f '"+RemoteDir+"/hub-admin-token'"; last != want {
				t.Fatalf("the last command is %q, not %q; all: %q", last, want, f.cmds)
			}
		})
	}
}

func TestInstallRemotePlanChangesNothing(t *testing.T) {
	program := []byte("a made-up program")
	src := mirror(t, program)
	f := &fakeServer{files: map[string][]byte{}}
	var out bytes.Buffer
	err := InstallRemote(context.Background(), RemoteOptions{
		Target: "root@203.0.113.7", Answers: Answers{Hub: "sparrow://node?url=wss://hub.example.test/ws&id=magpie&pin=AAAA"},
		Plan: true, Version: "0.9.1", Source: src, SSH: f.ssh, Out: &out,
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if len(f.cmds) != 1 || !strings.HasPrefix(f.cmds[0], "id -u;") {
		t.Fatalf("the plan ran more than a read: %q", f.cmds)
	}
	if len(f.files) != 0 || len(f.installs) != 0 {
		t.Fatalf("the plan changed the server: files %v, installs %q", f.files, f.installs)
	}
	for _, want := range []string{"would", "magpie-linux-amd64", "nothing is copied with --plan", "nothing runs with --plan", "account", "postgres", "hub", "units"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the plan lacks %q:\n%s", want, out.String())
		}
	}
}

func TestInstallRemoteRefusesABadChecksum(t *testing.T) {
	program := []byte("the program")
	sum := sha256.Sum256([]byte("another program"))
	mux := http.NewServeMux()
	mux.HandleFunc("/mirror/v0.9.1/SHA256SUMS", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, "%s  magpie-linux-amd64\n", hex.EncodeToString(sum[:]))
	})
	mux.HandleFunc("/mirror/v0.9.1/magpie-linux-amd64", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(program) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	src := &release.Source{URL: srv.URL + "/mirror", Warn: func(string) {}}
	f := &fakeServer{files: map[string][]byte{}}
	err := InstallRemote(context.Background(), RemoteOptions{
		Target: "root@203.0.113.7", Answers: Answers{Hub: "sparrow://node?url=wss://hub.example.test/ws&id=magpie&pin=AAAA"},
		Version: "0.9.1", Source: src, SSH: f.ssh, Out: io.Discard,
	})
	if err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("a bad checksum: %v", err)
	}
	if len(f.files) != 0 {
		t.Fatal("a program that is not the release's went to the server")
	}
}

func TestInstallRemoteNeedsRoot(t *testing.T) {
	err := InstallRemote(context.Background(), RemoteOptions{Target: "ada@203.0.113.7", Version: "0.9.1", SSH: func(ctx context.Context, stdin io.Reader, out io.Writer, args ...string) ([]byte, error) {
		return []byte("1000\nLinux\nx86_64\n"), nil
	}, Out: io.Discard})
	if err == nil || !strings.Contains(err.Error(), "not root") {
		t.Fatalf("a user that is not root: %v", err)
	}
}
