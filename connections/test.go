package connections

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
	"time"

	"github.com/aiviarium/rookery/platform/api"
)

// ErrNoTester means a plugin's type cannot be tested, because nothing asks
// its host half.
var ErrNoTester = errors.New("connections: nothing tests connections of plugins' types yet")

// Test asks the service whether it accepts the connection's secrets: a
// GET of the url for Rookery's types, the declaring plugin for its own.
func (c *Connections) Test(ctx context.Context, conn Connection) (Tested, error) {
	t, err := c.Type(ctx, conn.Type)
	if err != nil {
		return Tested{}, err
	}
	if !t.Testable {
		return Tested{}, fmt.Errorf("%w: %s connections cannot be tested", api.ErrPrecondition, t.ID)
	}
	secrets, err := c.Secrets(ctx, conn.ID)
	if err != nil {
		return Tested{}, err
	}
	if t.Plugin != "" {
		if c.o.Tester == nil {
			return Tested{}, ErrNoTester
		}
		return c.o.Tester(ctx, t.Plugin, conn, secrets)
	}
	return c.probe(ctx, t, conn, secrets), nil
}

func (c *Connections) probe(ctx context.Context, t Type, conn Connection, secrets map[string][]byte) Tested {
	u, _ := conn.Config["url"].(string)
	u = strings.TrimRight(u, "/") + t.probe
	ctx, cancel := context.WithTimeout(ctx, c.o.TestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return Tested{Message: fmt.Sprintf("%s: %v", u, err)}
	}
	var secret []byte
	for _, s := range t.Secrets {
		if v := secrets[s.Name]; len(v) > 0 {
			secret = v
		}
	}
	if secret != nil {
		if user, _ := conn.Config["username"].(string); user != "" {
			req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user+":"+string(secret))))
		} else {
			req.Header.Set("Authorization", "Bearer "+string(secret))
		}
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return Tested{Message: fmt.Sprintf("%s: %v", u, err)}
	}
	_ = resp.Body.Close()
	// A registry that asks for a login it was not given still answers.
	ok := resp.StatusCode < 400 || (resp.StatusCode == http.StatusUnauthorized && secret == nil)
	return Tested{OK: ok, Status: uint64(resp.StatusCode), Message: fmt.Sprintf("%s answered %d", u, resp.StatusCode)}
}

// client makes requests that never reach the server's own network, unless
// AllowPrivate is set: every address, redirects too, is checked as it is
// dialled, and no proxy is used, since a proxy would reach it for us.
func (c *Connections) client() *http.Client {
	d := &net.Dialer{Timeout: c.o.TestTimeout, Control: func(_, address string, _ syscall.RawConn) error {
		if c.o.AllowPrivate {
			return nil
		}
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return err
		}
		if why := refused(ap.Addr()); why != "" {
			return fmt.Errorf("%s is %s, which a connection test does not reach", ap.Addr(), why)
		}
		return nil
	}}
	return &http.Client{
		Timeout: c.o.TestTimeout,
		Transport: &http.Transport{Proxy: nil, DialContext: d.DialContext, TLSHandshakeTimeout: c.o.TestTimeout,
			ResponseHeaderTimeout: c.o.TestTimeout, MaxIdleConns: 1, IdleConnTimeout: time.Second},
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("more than 5 redirects")
			}
			return nil
		},
	}
}

func refused(a netip.Addr) string {
	a = a.Unmap()
	switch {
	case a.IsLoopback():
		return "a loopback address"
	case a.IsPrivate():
		return "a private address"
	case a.IsLinkLocalUnicast(), a.IsLinkLocalMulticast():
		return "a link-local address"
	case a.IsUnspecified(), a.IsMulticast(), a.IsInterfaceLocalMulticast():
		return "not a host's address"
	case netip.MustParsePrefix("100.64.0.0/10").Contains(a):
		return "a shared (carrier-grade NAT) address"
	}
	return ""
}
