package install

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aiviarium/magpie/config"
)

// container makes and starts a container unless it runs. create are the
// arguments of docker create; files are copied in before the first start.
// Its state is in volumes, never in the container.
func (i *Installer) container(ctx context.Context, name string, create []string, files func() (string, []file, error)) (string, error) {
	if state, err := i.run(ctx, "docker", "inspect", "-f", "{{.State.Running}}", name); err == nil {
		if state == "true" {
			return "running", nil
		}
		if _, err := i.run(ctx, "docker", "start", name); err != nil {
			return "", err
		}
		return "started", nil
	}
	args := append([]string{"create", "--name", name, "--restart", "unless-stopped"}, create...)
	if _, err := i.run(ctx, "docker", args...); err != nil {
		return "", err
	}
	if files != nil {
		dir, fs, err := files()
		if err != nil {
			return "", err
		}
		if err := i.copyIn(ctx, name, dir, fs...); err != nil {
			return "", err
		}
	}
	if _, err := i.run(ctx, "docker", "start", name); err != nil {
		return "", err
	}
	return "created", nil
}

// postgres runs Postgres on loopback with the database and role magpie,
// which the image makes from POSTGRES_DB and POSTGRES_USER on its first
// start.
func (i *Installer) postgres(ctx context.Context) (string, error) {
	// The image's entrypoint reads the password file as the postgres
	// user (uid 70 in the Alpine image), so it is never on a command line.
	detail, err := i.container(ctx, PostgresName, []string{
		"-p", fmt.Sprintf("127.0.0.1:%d:5432", i.a.PostgresPort),
		"-v", PostgresVolume + ":/var/lib/postgresql/data",
		"-e", "POSTGRES_USER=" + DatabaseName, "-e", "POSTGRES_DB=" + DatabaseName,
		"-e", "POSTGRES_PASSWORD_FILE=/run/" + config.Account + "/" + postgresPass,
		PostgresImage,
	}, func() (string, []file, error) {
		pw, err := config.ReadSecret(i.secretPath(postgresPass))
		if err != nil {
			return "", nil, err
		}
		return "/run", []file{{name: config.Account + "/", mode: 0o700, uid: 70, gid: 70}, {name: config.Account + "/" + postgresPass, data: []byte(pw), mode: 0o400, uid: 70, gid: 70}}, nil
	})
	if err != nil {
		return "", err
	}
	err = poll(ctx, "Postgres", ReadyTimeout, time.Second, func(ctx context.Context) error {
		_, err := i.run(ctx, "docker", "exec", PostgresName, "pg_isready", "-q", "-U", DatabaseName, "-d", DatabaseName, "-h", "127.0.0.1")
		return err
	})
	return strings.TrimSpace(detail), err
}
