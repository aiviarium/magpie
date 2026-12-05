package upgrade

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// States of an upgrade.
const (
	Running    = "running"
	Restarting = "restarting"
	Done       = "done"
	RolledBack = "rolledBack"
	Failed     = "failed"
)

// State is how the last upgrade is. It is written by Apply as root, in a
// directory the magpie account cannot write, so magpie serve only
// reports it.
type State struct {
	ID      string    `json:"id"`
	State   string    `json:"state"`
	From    string    `json:"from"`
	To      string    `json:"to"`
	At      time.Time `json:"at"`
	Message string    `json:"message,omitempty"`
	Job     string    `json:"job,omitempty"`
}

// Ended reports whether the upgrade is over: the server runs the release,
// or the program before, or an admin has to look.
func (s State) Ended() bool { return s.State == Done || s.State == RolledBack || s.State == Failed }

// Request is what magpie serve asks of the upgrade unit.
type Request struct {
	ID string `json:"id"`
	// Version is a release's version; "" is the newest.
	Version string `json:"version,omitempty"`
	Job     string `json:"job,omitempty"`
	By      string `json:"by,omitempty"`
}

// Line is a line of the upgrade's log.
type Line struct {
	At    time.Time `json:"at"`
	Level string    `json:"level"`
	Text  string    `json:"text"`
}

// NewID makes a request's id.
func NewID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

var versionRE = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)

// ValidVersion reports whether s can name a release: v0.9.1, 0.9.1,
// 0.9.1-rc.1. The unit takes no other text from the request, so a
// request can only ask for a release of the release source.
func ValidVersion(s string) bool { return versionRE.MatchString(s) }

// Channel is magpie serve's side: asking, and reading how it went.
type Channel struct{ L Layout }

// DefaultChannel is the installed server's.
func DefaultChannel() Channel { return Channel{L: DefaultLayout()} }

// Installed reports whether the server has the upgrade unit, which the
// install of a release that has this puts in place.
func (c Channel) Installed() bool {
	_, err := os.Stat(filepath.Join(c.L.UnitDir, UpgradePath))
	return err == nil
}

// ErrAsked is Ask's error when a request is waiting already.
var ErrAsked = errors.New("an upgrade is asked for already")

// Ask puts a request where the upgrade unit finds it.
func (c Channel) Ask(r Request) error {
	if r.Version != "" && !ValidVersion(r.Version) {
		return fmt.Errorf("%q is not a release's version, such as 0.9.1", r.Version)
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	f := c.L.requestFile()
	if _, err := os.Stat(f); err == nil {
		return ErrAsked
	}
	tmp := f + ".tmp"
	if err := os.WriteFile(tmp, b, 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, f)
}

// Withdraw removes a request that the unit did not take.
func (c Channel) Withdraw() { _ = os.Remove(c.L.requestFile()) }

// State is the last upgrade's; nil when there was none.
func (c Channel) State() (*State, error) {
	b, err := os.ReadFile(c.L.StateFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var s State
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("%s: %w", c.L.StateFile(), err)
	}
	return &s, nil
}

// Lines reads the log from byte offset from, and answers the lines and
// where to go on. A partly written line is left for the next time.
func (c Channel) Lines(from int64) ([]Line, int64, error) {
	f, err := os.Open(c.L.LogFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil, from, nil
	}
	if err != nil {
		return nil, from, err
	}
	defer f.Close()
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return nil, from, err
	}
	var out []Line
	r := bufio.NewReader(f)
	for {
		b, err := r.ReadBytes('\n')
		if err != nil {
			return out, from, nil
		}
		from += int64(len(b))
		var l Line
		if json.Unmarshal(b, &l) == nil {
			out = append(out, l)
		}
	}
}

// Take is the unit's side: it reads the request and removes it, so that
// the path unit does not start the unit again.
func (c Channel) Take() (Request, error) { return readRequest(c.L) }

func readRequest(l Layout) (Request, error) {
	f := l.requestFile()
	// Whatever it is, it goes, or the path unit would start the upgrade
	// again and again. The directory is the magpie account's: a link in
	// it is removed, not followed.
	defer os.Remove(f)
	fd, err := os.OpenFile(f, os.O_RDONLY|noFollow, 0)
	if err != nil {
		return Request{}, err
	}
	defer fd.Close()
	st, err := fd.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > 4096 {
		return Request{}, errors.New("the request is not a small regular file")
	}
	var r Request
	if err := json.NewDecoder(io.LimitReader(fd, 4096)).Decode(&r); err != nil {
		return Request{}, fmt.Errorf("the request: %w", err)
	}
	if r.Version != "" && !ValidVersion(r.Version) {
		return Request{}, fmt.Errorf("the request names %q, which is not a release's version", r.Version)
	}
	return r, nil
}

// ReadRequest takes the request the unit was started for, in the
// installed server's layout.
func ReadRequest() (Request, error) { return DefaultChannel().Take() }
