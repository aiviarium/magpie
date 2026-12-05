package release

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aiviarium/sparrow/go/compat"
	"github.com/aiviarium/sparrow/go/hybridsig"
	"github.com/aiviarium/sparrow/go/releasesig"
)

// DefaultRepo is where Magpie's releases are published.
const DefaultRepo = "aiviarium/magpie"

// Source is where releases come from. By default that is the GitHub
// repository Magpie is released from: the newest release is the
// repository's latest, and its files are the release's assets. A mirror
// takes URL instead: a folder that holds a file latest with the newest
// version in it, and for each version a folder of that name (such as
// v0.9.0) with the release's files.
type Source struct {
	// Repo is OWNER/NAME on GitHub; DefaultRepo when URL is empty too.
	Repo string `json:"repo,omitempty"`
	// URL is the base URL of a mirror.
	URL string `json:"url,omitempty"`
	// API and Downloads replace GitHub's, for tests.
	API       string `json:"-"`
	Downloads string `json:"-"`
	// Client makes the requests (default: one with timeouts).
	Client *http.Client `json:"-"`
	// Keys are the release keys to trust (default: the org's, embedded in
	// sparrow's releasesig). Tests give their own.
	Keys []*hybridsig.PublicKey `json:"-"`
	// Warn is told why a release goes on with its checksums alone (default:
	// standard error).
	Warn func(msg string) `json:"-"`
}

// MaxFile bounds what is read of a release: a program, and the lists of
// checksums.
const (
	MaxProgram = 256 << 20
	maxSmall   = 1 << 20
)

// Timeouts: a small request, and a program.
const (
	RequestTimeout  = 30 * time.Second
	DownloadTimeout = 10 * time.Minute
)

// Name says where releases come from, for people.
func (s Source) Name() string {
	if s.URL != "" {
		return s.URL
	}
	return "github.com/" + s.repo()
}

func (s Source) repo() string {
	if s.Repo == "" {
		return DefaultRepo
	}
	return s.Repo
}

func (s Source) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	return &http.Client{}
}

func (s Source) get(ctx context.Context, u string, limit int64, timeout time.Duration) ([]byte, error) {
	rc, err := s.open(ctx, u, timeout)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", u, err)
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is more than %d bytes", u, limit)
	}
	return b, nil
}

type cancelReader struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelReader) Close() error { c.cancel(); return c.ReadCloser.Close() }

// statusError is a request that got a status other than 200.
type statusError struct {
	url    string
	code   int
	status string
}

func (e *statusError) Error() string { return e.url + " answered " + e.status }

func (s Source) open(ctx context.Context, u string, timeout time.Duration) (io.ReadCloser, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json, */*")
	req.Header.Set("User-Agent", "magpie-release-check")
	resp, err := s.client().Do(req)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("%s: %w", u, err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		cancel()
		return nil, &statusError{u, resp.StatusCode, resp.Status}
	}
	return cancelReader{resp.Body, cancel}, nil
}

// Latest is the version of the newest release, as the source names it:
// v0.9.0.
func (s Source) Latest(ctx context.Context) (tag, notes string, err error) {
	if s.URL != "" {
		b, err := s.get(ctx, strings.TrimRight(s.URL, "/")+"/latest", 256, RequestTimeout)
		if err != nil {
			return "", "", err
		}
		tag = strings.TrimSpace(string(b))
		if !ValidTag(tag) {
			return "", "", fmt.Errorf("%s/latest holds %q, which is not a version", s.URL, tag)
		}
		return tag, "", nil
	}
	api := s.API
	if api == "" {
		api = "https://api.github.com"
	}
	b, err := s.get(ctx, api+"/repos/"+s.repo()+"/releases/latest", maxSmall, RequestTimeout)
	if err != nil {
		return "", "", err
	}
	var r struct {
		Tag  string `json:"tag_name"`
		HTML string `json:"html_url"`
	}
	if err := json.Unmarshal(b, &r); err != nil || !ValidTag(r.Tag) {
		return "", "", fmt.Errorf("the latest release of %s has no usable version (%q)", s.repo(), r.Tag)
	}
	return r.Tag, r.HTML, nil
}

func (s Source) file(tag, name string) string {
	if s.URL != "" {
		return strings.TrimRight(s.URL, "/") + "/" + url.PathEscape(tag) + "/" + url.PathEscape(name)
	}
	d := s.Downloads
	if d == "" {
		d = "https://github.com"
	}
	return d + "/" + s.repo() + "/releases/download/" + url.PathEscape(tag) + "/" + url.PathEscape(name)
}

// Sums are the release's SHA256SUMS: SHA-256 by file name. They are
// checked against SHA256SUMS.sig: a signature that no trusted key made
// refuses the release, and a release without one is said (Warn) and goes on.
func (s Source) Sums(ctx context.Context, tag string) (map[string][]byte, error) {
	b, err := s.get(ctx, s.file(tag, releasesig.SumsFile), maxSmall, RequestTimeout)
	if err != nil {
		return nil, err
	}
	if err := s.checkSignature(ctx, tag, b); err != nil {
		return nil, err
	}
	sums := map[string][]byte{}
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 2 {
			continue
		}
		sum, err := hex.DecodeString(f[0])
		if err != nil || len(sum) != 32 {
			continue
		}
		sums[strings.TrimPrefix(f[1], "*")] = sum
	}
	if len(sums) == 0 {
		return nil, fmt.Errorf("the SHA256SUMS of %s lists no file", tag)
	}
	return sums, nil
}

// checkSignature checks sums against the release's SHA256SUMS.sig.
func (s Source) checkSignature(ctx context.Context, tag string, sums []byte) error {
	sig, err := s.get(ctx, s.file(tag, releasesig.SigFile), maxSmall, RequestTimeout)
	var se *statusError
	if errors.As(err, &se) && se.code == http.StatusNotFound {
		sig, err = nil, nil
	}
	if err != nil {
		return err
	}
	keys := s.Keys
	if keys == nil {
		keys = releasesig.Keys()
	}
	st, err := releasesig.Check(sums, sig, keys)
	if err != nil {
		return fmt.Errorf("the %s of %s: %w", releasesig.SigFile, tag, err)
	}
	if st.Warning != "" {
		if s.Warn != nil {
			s.Warn(tag + ": " + st.Warning)
		} else {
			fmt.Fprintln(os.Stderr, "warning: "+tag+": "+st.Warning)
		}
	}
	return nil
}

// Open starts reading a release's file, such as a program magpie-OS-ARCH.
func (s Source) Open(ctx context.Context, tag, name string) (io.ReadCloser, error) {
	return s.open(ctx, s.file(tag, name), DownloadTimeout)
}

// Releases are the versions of the source's published releases, newest
// first, without drafts and pre-releases: GitHub's newest page, or a
// mirror's latest alone.
func (s Source) Releases(ctx context.Context) ([]string, error) {
	if s.URL != "" {
		tag, _, err := s.Latest(ctx)
		if err != nil {
			return nil, err
		}
		return []string{tag}, nil
	}
	api := s.API
	if api == "" {
		api = "https://api.github.com"
	}
	b, err := s.get(ctx, api+"/repos/"+s.repo()+"/releases?per_page=30", 4*maxSmall, RequestTimeout)
	if err != nil {
		return nil, err
	}
	var rs []struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := json.Unmarshal(b, &rs); err != nil {
		return nil, fmt.Errorf("the releases of %s: %w", s.repo(), err)
	}
	var out []string
	for _, r := range rs {
		if !r.Draft && !r.Prerelease && ValidTag(r.Tag) {
			out = append(out, r.Tag)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return Newer(out[i], out[j]) })
	return out, nil
}

// ManifestFile is a release's manifest.
const ManifestFile = "release.json"

// Manifest reads a release's release.json, checked against its SHA256SUMS.
func (s Source) Manifest(ctx context.Context, tag string) ([]byte, *compat.Manifest, error) {
	sums, err := s.Sums(ctx, tag)
	if err != nil {
		return nil, nil, err
	}
	sum, ok := sums[ManifestFile]
	if !ok {
		return nil, nil, fmt.Errorf("the SHA256SUMS of %s lists no %s", tag, ManifestFile)
	}
	b, err := s.get(ctx, s.file(tag, ManifestFile), maxSmall, RequestTimeout)
	if err != nil {
		return nil, nil, err
	}
	if h := sha256.Sum256(b); !bytes.Equal(h[:], sum) {
		return nil, nil, fmt.Errorf("the %s of %s is not the file its SHA256SUMS names", ManifestFile, tag)
	}
	m, err := compat.ParseManifest(b)
	if err != nil {
		return nil, nil, fmt.Errorf("the %s of %s: %w", ManifestFile, tag, err)
	}
	return b, m, nil
}

// ValidTag reports whether s is a release's version as a tag: vMAJOR.MINOR.PATCH,
// with a pre-release suffix of letters, digits, dots and dashes.
func ValidTag(s string) bool {
	_, _, ok := parseVersion(s)
	return ok
}

// parseVersion reads v0.9.0, 0.9.0 and 0.9.0-rc.1.
func parseVersion(s string) (nums [3]int, pre string, ok bool) {
	s = strings.TrimPrefix(s, "v")
	core, pre, _ := strings.Cut(s, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return nums, "", false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || p != strconv.Itoa(n) {
			return nums, "", false
		}
		nums[i] = n
	}
	for _, c := range pre {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '.' && c != '-' {
			return nums, "", false
		}
	}
	return nums, pre, true
}

// Newer reports whether version a is newer than b. A pre-release comes
// before its release. Either one that is not a release (dev) is not
// comparable, so nothing is newer than it, and it is newer than nothing.
func Newer(a, b string) bool {
	an, ap, aok := parseVersion(a)
	bn, bp, bok := parseVersion(b)
	if !aok || !bok {
		return false
	}
	for i := range an {
		if an[i] != bn[i] {
			return an[i] > bn[i]
		}
	}
	switch {
	case ap == bp:
		return false
	case ap == "":
		return true
	case bp == "":
		return false
	}
	return ap > bp
}

// Download reads a release's file into a new file in dir, checked against
// sum, and answers its name: hidden, executable, and ending in .exe when
// the file's name does, so Windows runs it. The caller renames it into
// place or removes it.
func (s Source) Download(ctx context.Context, tag, name, dir string, sum []byte) (string, error) {
	rc, err := s.Open(ctx, tag, name)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	tmp := filepath.Join(dir, "."+strings.TrimSuffix(name, ".exe")+".new."+hex.EncodeToString(rnd[:]))
	if strings.HasSuffix(name, ".exe") {
		tmp += ".exe"
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return "", err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(rc, MaxProgram+1))
	if err != nil {
		return "", fmt.Errorf("downloading %s: %w", name, err)
	}
	if n > MaxProgram {
		return "", fmt.Errorf("%s is more than %d bytes", name, MaxProgram)
	}
	if !bytes.Equal(h.Sum(nil), sum) {
		return "", fmt.Errorf("%s of %s is not the file the release's SHA256SUMS names (SHA-256 %x, not %x)", name, tag, h.Sum(nil)[:6], sum[:min(6, len(sum))])
	}
	if err := f.Chmod(0o755); err != nil {
		return "", err
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	ok = true
	return tmp, nil
}
