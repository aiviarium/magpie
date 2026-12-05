package upgrade

import (
	"path/filepath"

	"github.com/aiviarium/magpie/config"
)

// The upgrader's units: UpgradePath starts UpgradeUnit when magpie serve
// writes RequestFile into the request directory.
const (
	UpgradeUnit = "magpie-upgrade.service"
	UpgradePath = "magpie-upgrade.path"
	RequestFile = "request.json"
)

// Layout is where an upgrade finds and keeps things.
type Layout struct {
	// Binary is the program, and Previous where the one before is kept.
	Binary, Previous string
	// Dir holds the upgrade's state, log and what it keeps (root's);
	// RequestDir the request magpie serve writes (the magpie account's).
	Dir, RequestDir string
	// ServerFile is server.json, and UnitDir systemd's units.
	ServerFile, UnitDir string
	// Socket is magpie serve's local socket.
	Socket string
}

// DefaultLayout is a server's, as install.DefaultLayout lays it out.
func DefaultLayout() Layout {
	return Layout{Binary: "/usr/local/bin/magpie", Previous: "/usr/local/bin/magpie.previous", Dir: "/var/lib/magpie-upgrade",
		RequestDir: "/var/lib/magpie/upgrade-request", ServerFile: config.ServerFile, UnitDir: "/etc/systemd/system", Socket: config.SocketPath}
}

func (l Layout) requestFile() string { return filepath.Join(l.RequestDir, RequestFile) }

// StateFile is the last upgrade's state, and LogFile its log.
func (l Layout) StateFile() string { return filepath.Join(l.Dir, "status.json") }
func (l Layout) LogFile() string   { return filepath.Join(l.Dir, "upgrade.log") }

// BeforeDir keeps what an upgrade replaces: server.json, the units and
// the database's dump.
func (l Layout) BeforeDir() string { return filepath.Join(l.Dir, "before") }
