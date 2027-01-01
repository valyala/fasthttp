//go:build linux || darwin || dragonfly || freebsd || netbsd || openbsd || rumprun

package tcplisten

import (
	"fmt"
	"io"
	"net"
	"runtime"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestConfigDeferAccept(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip()
	}
	testConfig(t, Config{DeferAccept: true})
}

func TestConfigReusePort(t *testing.T) {
	testConfig(t, Config{ReusePort: true})
}

func TestConfigFastOpen(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip()
	}
	testConfig(t, Config{FastOpen: true})
}

func TestConfigAll(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip()
	}
	cfg := Config{
		ReusePort:   true,
		DeferAccept: true,
		FastOpen:    true,
	}
	testConfig(t, cfg)
}

func TestConfigBacklog(t *testing.T) {
	cfg := Config{
		Backlog: 32,
	}
	testConfig(t, cfg)
}

func TestGetSockaddrZone(t *testing.T) {
	ifs, err := net.Interfaces()
	if err != nil || len(ifs) == 0 {
		t.Skipf("no network interfaces: %v", err)
	}
	ifi := ifs[0]

	// Like net.Listen, accept a zone given by interface name or by index.
	for _, network := range []string{"tcp", "tcp6"} {
		for _, zone := range []string{ifi.Name, strconv.Itoa(ifi.Index)} {
			addr := "[fe80::1%" + zone + "]:10083"
			sa, _, err := getSockaddr(network, addr)
			if err != nil {
				t.Fatalf("getSockaddr(%q, %q): %v", network, addr, err)
			}
			sa6, ok := sa.(*unix.SockaddrInet6)
			if !ok {
				t.Fatalf("getSockaddr(%q, %q) returned %T", network, addr, sa)
			}
			if int(sa6.ZoneId) != ifi.Index {
				t.Fatalf("getSockaddr(%q, %q): zone id %d, want %d", network, addr, sa6.ZoneId, ifi.Index)
			}
		}
	}
}

func testConfig(t *testing.T, cfg Config) {
	testConfigV(t, cfg, "tcp", "localhost:10083")
	testConfigV(t, cfg, "tcp", "[::1]:10083")
	testConfigV(t, cfg, "tcp4", "localhost:10083")
	testConfigV(t, cfg, "tcp6", "[::1]:10083")
}

func testConfigV(t *testing.T, cfg Config, network, addr string) {
	const requestsCount = 1000
	serversCount := 1
	if cfg.ReusePort {
		serversCount = 10
	}
	doneCh := make(chan struct{}, serversCount)

	var lns []net.Listener
	for i := 0; i < serversCount; i++ {
		ln, err := cfg.NewListener(network, addr)
		if err != nil {
			t.Fatalf("cannot create listener %d using Config %#v: %s", i, &cfg, err)
		}
		go func() {
			serveEcho(t, ln)
			doneCh <- struct{}{}
		}()
		lns = append(lns, ln)
	}

	for i := range requestsCount {
		c, err := net.Dial(network, addr)
		if err != nil {
			t.Fatalf("%d. unexpected error when dialing: %s", i, err)
		}
		req := fmt.Sprintf("request number %d", i)
		if _, err = c.Write([]byte(req)); err != nil {
			t.Fatalf("%d. unexpected error when writing request: %s", i, err)
		}
		if err = c.(*net.TCPConn).CloseWrite(); err != nil { //nolint:forcetypeassert
			t.Fatalf("%d. unexpected error when closing write end of the connection: %s", i, err)
		}

		var resp []byte
		ch := make(chan error)
		go func() {
			resp, err = io.ReadAll(c)
			ch <- err
			close(ch)
		}()
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("%d. unexpected error when reading response: %s", i, err)
			}
		case <-time.After(200 * time.Millisecond):
			t.Fatalf("%d. timeout when waiting for response: %s", i, err)
		}

		if string(resp) != req {
			t.Fatalf("%d. unexpected response %q. Expecting %q", i, resp, req)
		}
		if err = c.Close(); err != nil {
			t.Fatalf("%d. unexpected error when closing connection: %s", i, err)
		}
	}

	for _, ln := range lns {
		if err := ln.Close(); err != nil {
			t.Fatalf("unexpected error when closing listener: %s", err)
		}
	}

	for i := 0; i < serversCount; i++ {
		select {
		case <-doneCh:
		case <-time.After(time.Second):
			t.Fatalf("timeout when waiting for servers to be closed")
		}
	}
}

func serveEcho(t *testing.T, ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			break
		}
		req, err := io.ReadAll(c)
		if err != nil {
			t.Fatalf("unexpected error when reading request: %s", err)
		}
		if _, err = c.Write(req); err != nil {
			t.Fatalf("unexpected error when writing response: %s", err)
		}
		if err = c.Close(); err != nil {
			t.Fatalf("unexpected error when closing connection: %s", err)
		}
	}
}
