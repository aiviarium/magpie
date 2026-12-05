package install

import (
	"bytes"
	"context"
	"os"
	"path/filepath"

	"github.com/aiviarium/magpie/config"
)

// serveUnit is magpie serve's systemd unit. It starts after Docker when
// the install runs Postgres there.
func (i *Installer) serveUnit() string {
	after, wants := "network-online.target", "network-online.target"
	if i.a.Postgres() {
		after += " docker.service"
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

func (i *Installer) units(ctx context.Context) (string, error) {
	p := filepath.Join(i.l.UnitDir, ServeUnit)
	text := i.serveUnit()
	changed := false
	if cur, err := os.ReadFile(p); err != nil || !bytes.Equal(cur, []byte(text)) {
		if err := writeFile(p, []byte(text), 0o644); err != nil {
			return "", err
		}
		changed = true
		if _, err := i.run(ctx, "systemctl", "daemon-reload"); err != nil {
			return "", err
		}
	}
	if _, err := i.run(ctx, "systemctl", "enable", ServeUnit); err != nil {
		return "", err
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
