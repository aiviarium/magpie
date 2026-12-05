package install

import (
	"bytes"
	"context"
	"os"
	"path/filepath"

	"github.com/aiviarium/magpie/config"
	"github.com/aiviarium/magpie/upgrade"
)

// serveUnit is magpie serve's systemd unit. It starts after Docker when
// the install runs Postgres there, and after the hub of --own-hub.
func (i *Installer) serveUnit() string {
	after, wants := "network-online.target", "network-online.target"
	if i.a.Postgres() {
		after += " docker.service"
	}
	if i.a.OwnHub {
		after += " " + HubUnit
		wants += " " + HubUnit
	}
	return `[Unit]
Description=Magpie (magpie serve, node magpie)
After=` + after + `
Wants=` + wants + `

[Service]
User=` + config.Account + `
Group=` + config.Account + `
ExecStart=` + i.l.Binary + ` serve --config ` + i.l.ServerFile() + `
Restart=always
RestartSec=2
RuntimeDirectory=magpie
RuntimeDirectoryMode=0755
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
ReadWritePaths=` + i.l.Data + `

[Install]
WantedBy=multi-user.target
`
}

// upgradeUnits run `magpie server upgrade-apply` as root when magpie
// serve asks for an upgrade by writing the request file.
func (i *Installer) upgradeUnits() map[string]string {
	u := i.l.Upgrade()
	return map[string]string{
		upgrade.UpgradeUnit: `[Unit]
Description=Magpie's upgrade, asked for by magpie serve

[Service]
Type=oneshot
ExecStart=` + i.l.Binary + ` server upgrade-apply
TimeoutStartSec=30min
`,
		upgrade.UpgradePath: `[Unit]
Description=Watches for Magpie's upgrade requests

[Path]
PathExists=` + filepath.Join(u.RequestDir, upgrade.RequestFile) + `
Unit=` + upgrade.UpgradeUnit + `

[Install]
WantedBy=multi-user.target
`,
	}
}

// writeUnit writes a unit file and reloads systemd when it changed.
func (i *Installer) writeUnit(ctx context.Context, name, text string) (bool, error) {
	p := filepath.Join(i.l.UnitDir, name)
	if cur, err := os.ReadFile(p); err == nil && bytes.Equal(cur, []byte(text)) {
		return false, nil
	}
	if err := writeFile(p, []byte(text), 0o644); err != nil {
		return false, err
	}
	_, err := i.run(ctx, "systemctl", "daemon-reload")
	return true, err
}

// writeUnits writes the serve and upgrade units and enables them.
func (i *Installer) writeUnits(ctx context.Context) (bool, error) {
	changed, err := i.writeUnit(ctx, ServeUnit, i.serveUnit())
	if err != nil {
		return false, err
	}
	for name, text := range i.upgradeUnits() {
		if _, err := i.writeUnit(ctx, name, text); err != nil {
			return false, err
		}
	}
	if i.a.OwnHub {
		if _, err := i.writeUnit(ctx, HubUnit, i.hubUnit()); err != nil {
			return false, err
		}
	}
	if _, err := i.run(ctx, "systemctl", "enable", ServeUnit, upgrade.UpgradePath); err != nil {
		return false, err
	}
	if _, err := i.run(ctx, "systemctl", "start", upgrade.UpgradePath); err != nil {
		return false, err
	}
	return changed, nil
}

func (i *Installer) units(ctx context.Context) (string, error) {
	changed, err := i.writeUnits(ctx)
	if err != nil {
		return "", err
	}
	// install.sh puts the program in place before it runs this, so a
	// serve that runs another version is restarted too.
	if s, err := i.fetch()(ctx); err == nil && s.Version != i.o.Version {
		i.binaryChanged = true
	}
	if changed || i.binaryChanged || i.unitsChanged {
		if _, err := i.run(ctx, "systemctl", "restart", ServeUnit); err != nil {
			return "", err
		}
		return "restarted", nil
	}
	if _, err := i.run(ctx, "systemctl", "start", ServeUnit); err != nil {
		return "", err
	}
	return "running", nil
}
