package release_test

import (
	"context"
	"github.com/aiviarium/sparrow/go/hybridsig"
	"github.com/aiviarium/sparrow/go/releasesig"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aiviarium/magpie/release"
)

func TestNewer(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"v0.9.1", "0.9.0", true},
		{"0.9.0", "v0.9.0", false},
		{"v0.10.0", "0.9.9", true},
		{"v1.0.0", "1.0.0-rc.1", true},
		{"v1.0.0-rc.2", "1.0.0-rc.1", true},
		{"v1.0.0-rc.1", "1.0.0", false},
		{"v0.9.0", "dev", false},
		{"dev", "0.9.0", false},
		{"v0.9", "0.8.0", false},
	} {
		if got := release.Newer(tc.a, tc.b); got != tc.want {
			t.Errorf("Newer(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

// A mirror: a folder with latest, and a folder for each version.
func TestMirrorSource(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	mux := http.NewServeMux()
	mux.HandleFunc("/mirror/latest", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("v0.9.1\n")) })
	mux.HandleFunc("/mirror/v0.9.1/SHA256SUMS", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(sum + "  magpie-linux-amd64\nnot a line\n" + sum + " *magpie-linux-arm64\n"))
	})
	mux.HandleFunc("/mirror/v0.9.1/magpie-linux-amd64", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("program")) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	s := release.Source{URL: srv.URL + "/mirror/", Warn: func(string) {}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tag, _, err := s.Latest(ctx)
	if err != nil || tag != "v0.9.1" {
		t.Fatalf("latest: %q %v", tag, err)
	}
	sums, err := s.Sums(ctx, tag)
	if err != nil || len(sums) != 2 || len(sums["magpie-linux-arm64"]) != 32 {
		t.Fatalf("sums: %v %v", sums, err)
	}
	rc, err := s.Open(ctx, tag, "magpie-linux-amd64")
	if err != nil {
		t.Fatal(err)
	}
	rc.Close()
	if _, err := s.Open(ctx, tag, "magpie-linux-riscv64"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("a file the release lacks: %v", err)
	}
	if s.Name() != srv.URL+"/mirror/" {
		t.Fatal(s.Name())
	}
}

func TestGitHubSource(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/example/tools/releases/latest", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"v2.0.0","html_url":"https://github.example/example/tools/releases/tag/v2.0.0"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	s := release.Source{Repo: "example/tools", API: srv.URL, Downloads: srv.URL}
	tag, notes, err := s.Latest(context.Background())
	if err != nil || tag != "v2.0.0" || !strings.HasSuffix(notes, "v2.0.0") {
		t.Fatalf("%q %q %v", tag, notes, err)
	}
	if s.Name() != "github.com/example/tools" || (release.Source{}).Name() != "github.com/"+release.DefaultRepo {
		t.Fatal(s.Name())
	}
	bad := release.Source{Repo: "example/other", API: srv.URL}
	if _, _, err := bad.Latest(context.Background()); err == nil {
		t.Fatal("a repository without releases")
	}
}

// SHA256SUMS.sig: a signature a trusted key made passes, a bad one refuses
// the release, and a release without one warns and goes on.
func TestSumsSignature(t *testing.T) {
	sums := strings.Repeat("ab", 32) + "  magpie-linux-amd64\n"
	key, err := hybridsig.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	other, err := hybridsig.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	sign := func(k *hybridsig.PrivateKey, body string) string {
		b, err := releasesig.Sign(k, []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for _, tc := range []struct {
		name    string
		sig     *string // nil: the release has none
		want    string  // in the error; empty: passes
		warning bool
	}{
		{name: "signed", sig: ptr(sign(key, sums))},
		{name: "unsigned", warning: true},
		{name: "another key", sig: ptr(sign(other, sums)), want: "bad release signature"},
		{name: "other sums", sig: ptr(sign(key, sums+"x")), want: "bad release signature"},
		{name: "malformed", sig: ptr("nonsense\n"), want: "bad release signature"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/m/v1.0.0/SHA256SUMS", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(sums)) })
			if tc.sig != nil {
				mux.HandleFunc("/m/v1.0.0/SHA256SUMS.sig", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(*tc.sig)) })
			}
			srv := httptest.NewServer(mux)
			defer srv.Close()
			var warned []string
			s := release.Source{URL: srv.URL + "/m", Keys: []*hybridsig.PublicKey{key.PublicKey()}, Warn: func(m string) { warned = append(warned, m) }}
			_, err := s.Sums(context.Background(), "v1.0.0")
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
			if (len(warned) > 0) != tc.warning {
				t.Fatalf("warnings %v, want %v", warned, tc.warning)
			}
		})
	}
}

func ptr(s string) *string { return &s }
