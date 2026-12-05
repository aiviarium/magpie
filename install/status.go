package install

import (
	"context"
	"fmt"
	"time"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/transport/pipe"

	"github.com/aiviarium/magpie/config"
	"github.com/aiviarium/magpie/interfaces/conform/sval"
)

// Status is magpie serve's own account of itself, from its local socket.
type Status struct {
	Version   string `json:"version"`
	Migration uint64 `json:"migration"`
	// Linked says node magpie is dialed in to the hub; Since is when that
	// came up, or was last lost.
	Linked bool       `json:"linked"`
	Since  *time.Time `json:"since,omitempty"`
	Slice  string     `json:"slice"`
	// Controller is the principal of the controller key.
	Controller string `json:"controller"`
	Revision   uint64 `json:"revision"`
	// Problem says what keeps it from the hub.
	Problem string `json:"problem,omitempty"`
}

// Fetch asks magpie serve on socket how it is.
func Fetch(ctx context.Context, socket string) (*Status, error) {
	ctx, cancel := context.WithTimeout(ctx, hubTimeout)
	defer cancel()
	conn, err := pipe.DialUnix(ctx, socket, nil)
	if err != nil {
		return nil, fmt.Errorf("magpie serve is not running (%s): %w", socket, err)
	}
	n := node.New(node.Options{})
	if err := n.Connect(ctx, conn, false); err != nil {
		return nil, err
	}
	defer n.Close()
	out, err := n.Call(ctx, "magpie.local", "Local.status", nil)
	if err != nil {
		return nil, err
	}
	m, err := sval.New(n.Session().PeerFacet("magpie.local")).Fields("LocalStatus", out)
	if err != nil {
		return nil, err
	}
	s := &Status{}
	s.Version, _ = m["version"].(string)
	s.Migration, _ = m["migration"].(uint64)
	s.Linked, _ = m["linked"].(bool)
	s.Slice, _ = m["slice"].(string)
	s.Controller, _ = m["controller"].(string)
	s.Revision, _ = m["revision"].(uint64)
	s.Problem, _ = m["problem"].(string)
	if t, ok := m["since"].(time.Time); ok {
		s.Since = &t
	}
	return s, nil
}

// linked waits until magpie serve has dialed in to the hub, or says what
// keeps it from the hub.
func (i *Installer) linked(ctx context.Context) (string, error) {
	fetch := i.o.Linked
	if fetch == nil {
		fetch = func(ctx context.Context) (*Status, error) { return Fetch(ctx, config.SocketPath) }
	}
	var last *Status
	err := poll(ctx, "magpie serve", ReadyTimeout, time.Second, func(ctx context.Context) error {
		s, err := fetch(ctx)
		if err != nil {
			return err
		}
		last = s
		if !s.Linked {
			if s.Problem != "" {
				return fmt.Errorf("not linked: %s", s.Problem)
			}
			return fmt.Errorf("not linked yet")
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("%w; see journalctl -u %s", err, ServeUnit)
	}
	return fmt.Sprintf("dialed in, slice %s revision %d", last.Slice, last.Revision), nil
}
