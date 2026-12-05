package install

import (
	"context"
	"fmt"
	"time"

	"github.com/aiviarium/sparrow/go/cbor"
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
	// Documents says why live documents are off, when they are.
	Documents string `json:"documents,omitempty"`
}

// Fetch asks magpie serve on socket how it is.
func Fetch(ctx context.Context, socket string) (*Status, error) {
	m, err := callLocal(ctx, socket, "Local.status", "", nil, "LocalStatus")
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
	s.Documents, _ = m["documents"].(string)
	if t, ok := timeOf(m["since"]); ok {
		s.Since = &t
	}
	return s, nil
}

// Invite makes an invite to Magpie's own sign-in through magpie serve on
// socket: its link and when it expires.
func Invite(ctx context.Context, socket string, admin bool, name, email string, hours uint64) (string, time.Time, error) {
	in := map[string]any{"admin": admin}
	if name != "" {
		in["name"] = name
	}
	if email != "" {
		in["email"] = email
	}
	if hours > 0 {
		in["hours"] = hours
	}
	m, err := callLocal(ctx, socket, "Local.invite", "LocalInvite", in, "LocalInvited")
	if err != nil {
		return "", time.Time{}, err
	}
	link, _ := m["link"].(string)
	exp, _ := timeOf(m["expiresAt"])
	return link, exp, nil
}

// timeOf reads a time as a call's answer carries it.
func timeOf(v any) (time.Time, bool) {
	switch t := v.(type) {
	case cbor.Time:
		return t.Time().UTC(), true
	case time.Time:
		return t, true
	}
	return time.Time{}, false
}

// callLocal calls a method of magpie.local on socket, with an argument of
// type inType built from in ("" for none), and reads an answer of type
// outType.
func callLocal(ctx context.Context, socket, method, inType string, in map[string]any, outType string) (map[string]any, error) {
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
	t := sval.New(n.Session().PeerFacet("magpie.local"))
	var arg any
	if inType != "" {
		if arg, err = t.Struct(inType, in); err != nil {
			return nil, err
		}
	}
	out, err := n.Call(ctx, "magpie.local", method, arg)
	if err != nil {
		return nil, err
	}
	return t.Fields(outType, out)
}

// linked waits until magpie serve has dialed in to the hub, or says what
// keeps it from the hub.
func (i *Installer) fetch() func(ctx context.Context) (*Status, error) {
	if i.o.Linked != nil {
		return i.o.Linked
	}
	return func(ctx context.Context) (*Status, error) { return Fetch(ctx, config.SocketPath) }
}

func (i *Installer) linked(ctx context.Context) (string, error) {
	fetch := i.fetch()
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
