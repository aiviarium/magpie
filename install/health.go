package install

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Healthy reports whether magpie serve is up: its units are active, and the
// local socket at socket runs version and is linked to the hub.
func Healthy(ctx context.Context, sys System, units []string, socket, version string) error {
	for _, u := range units {
		out, err := sys.Run(ctx, nil, "systemctl", "is-active", u)
		if err != nil || strings.TrimSpace(string(out)) != "active" {
			return fmt.Errorf("%s is not active", u)
		}
	}
	st, err := Fetch(ctx, socket)
	if err != nil {
		return err
	}
	switch {
	case strings.TrimPrefix(st.Version, "v") != strings.TrimPrefix(version, "v"):
		return fmt.Errorf("magpie serve runs %s", st.Version)
	case !st.Linked:
		return errors.New("magpie serve is not linked to the hub yet")
	}
	return nil
}

// WaitHealthy calls healthy every interval until it answers nil, or limit
// passes: the error names the last failure.
func WaitHealthy(ctx context.Context, limit, every time.Duration, healthy func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var last error
	for {
		if last = healthy(ctx); last == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("not healthy within %v: %w", limit, last)
		case <-time.After(every):
		}
	}
}
