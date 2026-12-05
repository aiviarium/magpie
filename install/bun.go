package install

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// bunDownloadTimeout bounds one download (Bun's archive is about 40 MB).
const bunDownloadTimeout = 2 * time.Minute

// bunArchive names the release archive for this machine: the baseline
// build on x86-64 without AVX2.
func bunArchive() (string, error) {
	switch runtime.GOARCH {
	case "amd64":
		if b, err := os.ReadFile("/proc/cpuinfo"); err == nil && !bytes.Contains(b, []byte(" avx2")) {
			return "bun-linux-x64-baseline.zip", nil
		}
		return "bun-linux-x64.zip", nil
	case "arm64":
		return "bun-linux-aarch64.zip", nil
	}
	return "", fmt.Errorf("there is no Bun build for %s", runtime.GOARCH)
}

// bun puts Bun BunVersion in place: downloaded from Bun's GitHub release
// and checked against the release's SHASUMS256.txt.
func (i *Installer) bun(ctx context.Context) (string, error) {
	path := i.l.Bun()
	if v, err := i.run(ctx, path, "--version"); err == nil && v == BunVersion {
		return "up to date", nil
	}
	name, err := bunArchive()
	if err != nil {
		return "", err
	}
	get := i.o.Download
	if get == nil {
		get = download
	}
	base := "https://github.com/oven-sh/bun/releases/download/bun-v" + BunVersion + "/"
	sums, err := get(ctx, base+"SHASUMS256.txt")
	if err != nil {
		return "", fmt.Errorf("downloading Bun's checksums: %w; or install with --no-live-documents", err)
	}
	zipped, err := get(ctx, base+name)
	if err != nil {
		return "", fmt.Errorf("downloading Bun: %w; or install with --no-live-documents", err)
	}
	bin, err := unzipBun(zipped, name, sums)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := writeFile(path, bin, 0o755); err != nil {
		return "", err
	}
	if v, err := i.run(ctx, path, "--version"); err != nil || v != BunVersion {
		_ = os.Remove(path)
		return "", fmt.Errorf("the Bun installed is %q, not %s (%v)", v, BunVersion, err)
	}
	i.unitsChanged = true // magpie serve looks for Bun when it starts
	return "installed " + BunVersion, nil
}

// unzipBun checks a release archive against SHASUMS256.txt and returns its
// bun.
func unzipBun(b []byte, name string, sums []byte) ([]byte, error) {
	want := ""
	for _, l := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(l); len(f) == 2 && strings.TrimPrefix(f[1], "*") == name {
			want = f[0]
		}
	}
	if want == "" {
		return nil, fmt.Errorf("the SHASUMS256.txt of Bun lists no %s", name)
	}
	sum := sha256.Sum256(b)
	if got := hex.EncodeToString(sum[:]); got != want {
		return nil, fmt.Errorf("the archive's SHA-256 is %s, not %s as in Bun %s's SHASUMS256.txt", got, want, BunVersion)
	}
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return nil, err
	}
	for _, f := range zr.File {
		if filepath.Base(f.Name) != "bun" || f.FileInfo().IsDir() {
			continue
		}
		r, err := f.Open()
		if err != nil {
			return nil, err
		}
		defer r.Close()
		return io.ReadAll(io.LimitReader(r, 512<<20))
	}
	return nil, fmt.Errorf("no bun in %s", name)
}

func download(ctx context.Context, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, bunDownloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%s: not within %v", url, bunDownloadTimeout)
		}
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 256<<20))
}
