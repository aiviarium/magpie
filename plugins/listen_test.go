package plugins

import (
	"net"
	"strconv"
	"sync/atomic"
	"testing"
)

type listener struct {
	net.Listener
	port string
	hit  atomic.Bool
}

func (l *listener) accepted() bool { return l.hit.Load() }

func listen(t *testing.T) *listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &listener{Listener: ln, port: strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			l.hit.Store(true)
			c.Close()
		}
	}()
	return l
}
