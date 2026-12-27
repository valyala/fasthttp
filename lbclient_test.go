package fasthttp

import (
	"errors"
	"net"
	"sync"
	"testing"
	"time"
)

type mockBalancingClient struct {
	err     error
	pending int
}

func (m *mockBalancingClient) DoDeadline(_ *Request, _ *Response, _ time.Time) error {
	return m.err
}

func (m *mockBalancingClient) PendingRequests() int {
	return m.pending
}

// TestLBClientRemoveAllClients reproduces the deadlock reported in #2270:
// once every client is removed, cc.cs is empty and get() used to panic on
// cs[0] while holding (and never releasing) the RLock, deadlocking every
// subsequent AddClient/RemoveClients call.
func TestLBClientRemoveAllClients(t *testing.T) {
	t.Parallel()

	lbc := &LBClient{Clients: []BalancingClient{&mockBalancingClient{}}}

	var req Request
	var resp Response
	deadline := func() time.Time { return time.Now().Add(time.Second) }

	// Trigger the lazy init and confirm the configured client serves the request.
	if err := lbc.DoDeadline(&req, &resp, deadline()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Remove every client so cc.cs becomes empty.
	if n := lbc.RemoveClients(func(BalancingClient) bool { return true }); n != 0 {
		t.Fatalf("unexpected client count after removal: %d", n)
	}

	// get() must not panic and must release the RLock, so the request fails
	// cleanly with ErrNoAvailableClients instead.
	if err := lbc.DoDeadline(&req, &resp, deadline()); !errors.Is(err, ErrNoAvailableClients) {
		t.Fatalf("unexpected error: %v. Expecting %v", err, ErrNoAvailableClients)
	}

	// With the bug the leaked RLock makes AddClient block forever.
	done := make(chan struct{})
	go func() {
		lbc.AddClient(&mockBalancingClient{})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("AddClient deadlocked after all clients were removed")
	}

	// The freshly added client must be usable again.
	if err := lbc.DoDeadline(&req, &resp, deadline()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestLBClientRemoveClientsCallbackPanic ensures a panic in the user-supplied
// RemoveClients callback does not leak the write lock and deadlock later calls.
func TestLBClientRemoveClientsCallbackPanic(t *testing.T) {
	t.Parallel()

	lbc := &LBClient{Clients: []BalancingClient{
		&mockBalancingClient{},
		&mockBalancingClient{},
		&mockBalancingClient{},
	}}

	// Trigger the lazy init so cc.cs is populated and the callback runs.
	var req Request
	var resp Response
	if err := lbc.DoDeadline(&req, &resp, time.Now().Add(time.Second)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Panic part way through so the old code would have already niled an
	// earlier cc.cs slot, leaving a hole that crashes later get() calls.
	calls := 0
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic from RemoveClients callback")
			}
		}()
		lbc.RemoveClients(func(BalancingClient) bool {
			calls++
			if calls == 2 {
				panic("boom")
			}
			return false
		})
	}()

	// If the lock leaked, AddClient would block forever.
	done := make(chan struct{})
	go func() {
		lbc.AddClient(&mockBalancingClient{})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(testTimeout(time.Second)):
		t.Fatal("AddClient deadlocked after RemoveClients callback panicked")
	}

	// cc.cs must not be left with nil holes: a request still has to work
	// instead of panicking on a nil client.
	if err := lbc.DoDeadline(&req, &resp, time.Now().Add(time.Second)); err != nil {
		t.Fatalf("unexpected error after panicking RemoveClients: %v", err)
	}
}

// AddClient and RemoveClients must see LBClient.Clients even when they are
// called before the first request, which is when these clients are loaded.
func TestLBClientAddRemoveBeforeFirstRequest(t *testing.T) {
	t.Parallel()

	t.Run("RemoveClients", func(t *testing.T) {
		t.Parallel()

		var req Request
		var resp Response
		removed := &mockBalancingClient{err: errors.New("request sent to the removed client")}
		healthCheckCalls := 0
		lbc := &LBClient{
			Clients: []BalancingClient{removed, &mockBalancingClient{}},
			HealthCheck: func(hcReq *Request, hcResp *Response, err error) bool {
				healthCheckCalls++
				if hcReq != &req || hcResp != &resp || err != nil {
					t.Errorf("unexpected HealthCheck args: req=%p resp=%p err=%v", hcReq, hcResp, err)
				}
				return err == nil
			},
		}

		if n := lbc.RemoveClients(func(c BalancingClient) bool { return c == removed }); n != 1 {
			t.Errorf("unexpected client count after removal: %d. Expecting 1", n)
		}

		if err := lbc.DoDeadline(&req, &resp, time.Now().Add(time.Second)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if healthCheckCalls != 1 {
			t.Fatalf("unexpected HealthCheck call count: %d. Expecting 1", healthCheckCalls)
		}
	})

	t.Run("AddClient", func(t *testing.T) {
		t.Parallel()

		lbc := &LBClient{Clients: []BalancingClient{&mockBalancingClient{}}}

		if n := lbc.AddClient(&mockBalancingClient{}); n != 2 {
			t.Errorf("unexpected client count after adding: %d. Expecting 2", n)
		}
		if n := lbc.RemoveClients(func(BalancingClient) bool { return true }); n != 0 {
			t.Errorf("unexpected client count after removal: %d. Expecting 0", n)
		}

		var req Request
		var resp Response
		if err := lbc.DoDeadline(&req, &resp, time.Now().Add(time.Second)); !errors.Is(err, ErrNoAvailableClients) {
			t.Fatalf("unexpected error: %v. Expecting %v", err, ErrNoAvailableClients)
		}
	})
}

// deadlineRecorder is a HostClient that records the deadline it is given.
type deadlineRecorder struct {
	HostClient

	deadline time.Time
}

func (c *deadlineRecorder) DoDeadline(req *Request, resp *Response, deadline time.Time) error {
	c.deadline = deadline
	return c.HostClient.DoDeadline(req, resp, deadline)
}

func TestLBClientDoRequestTimeout(t *testing.T) {
	t.Parallel()

	errDial := errors.New("dial error")
	for _, tc := range []struct {
		name                          string
		requestTimeout, timeout, want time.Duration
	}{
		{"longer request timeout", time.Hour, time.Minute, time.Hour},
		{"shorter request timeout", time.Minute, time.Hour, time.Minute},
		{"no request timeout", 0, time.Minute, time.Minute},
		{"negative request timeout", -1, time.Minute, time.Minute},
		{"no timeout", 0, 0, DefaultLBClientTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c := &deadlineRecorder{HostClient: HostClient{
				Addr: "foobar",
				Dial: func(string) (net.Conn, error) { return nil, errDial },
			}}
			lbc := &LBClient{Clients: []BalancingClient{c}, Timeout: tc.timeout}

			var req Request
			var resp Response
			req.SetRequestURI("http://foobar/")
			req.SetTimeout(tc.requestTimeout)

			// A timeout given to an earlier call must not stay on the request.
			if err := lbc.DoTimeout(&req, &resp, 2*time.Hour); !errors.Is(err, errDial) {
				t.Fatalf("unexpected error: %v. Expecting %v", err, errDial)
			}
			for range 2 {
				start := time.Now()
				if err := lbc.Do(&req, &resp); !errors.Is(err, errDial) {
					t.Fatalf("unexpected error: %v. Expecting %v", err, errDial)
				}
				if c.deadline.Before(start.Add(tc.want)) || c.deadline.After(time.Now().Add(tc.want)) {
					t.Fatalf("unexpected timeout %v. Expecting %v", c.deadline.Sub(start), tc.want)
				}
				if got := req.GetTimeOut(); got != tc.requestTimeout {
					t.Fatalf("unexpected request timeout after the call: %v. Expecting %v", got, tc.requestTimeout)
				}
			}
		})
	}
}

func TestLBClientDoAfterClientTimeout(t *testing.T) {
	t.Parallel()

	errDial := errors.New("dial error")
	dial := func(string) (net.Conn, error) { return nil, errDial }
	hc := &HostClient{Addr: "foobar", Dial: dial}
	client := &Client{Dial: dial}
	for _, tc := range []struct {
		do   func(req *Request, resp *Response) error
		name string
	}{
		{name: "HostClient.DoTimeout", do: func(req *Request, resp *Response) error {
			return hc.DoTimeout(req, resp, time.Hour)
		}},
		{name: "HostClient.DoDeadline", do: func(req *Request, resp *Response) error {
			return hc.DoDeadline(req, resp, time.Now().Add(time.Hour))
		}},
		{name: "Client.DoTimeout", do: func(req *Request, resp *Response) error {
			return client.DoTimeout(req, resp, time.Hour)
		}},
		{name: "Client.DoDeadline", do: func(req *Request, resp *Response) error {
			return client.DoDeadline(req, resp, time.Now().Add(time.Hour))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c := &deadlineRecorder{HostClient: HostClient{Addr: "foobar", Dial: dial}}
			lbc := &LBClient{Clients: []BalancingClient{c}, Timeout: time.Minute}

			var req Request
			var resp Response
			req.SetRequestURI("http://foobar/")
			if err := tc.do(&req, &resp); !errors.Is(err, errDial) {
				t.Fatalf("unexpected error: %v. Expecting %v", err, errDial)
			}

			start := time.Now()
			if err := lbc.Do(&req, &resp); !errors.Is(err, errDial) {
				t.Fatalf("unexpected error: %v. Expecting %v", err, errDial)
			}
			if c.deadline.Before(start.Add(time.Minute)) || c.deadline.After(time.Now().Add(time.Minute)) {
				t.Fatalf("unexpected timeout %v. Expecting %v", c.deadline.Sub(start), time.Minute)
			}
		})
	}
}

// countingClient counts the requests it is given.
type countingClient struct {
	mockBalancingClient

	requests int
}

func (c *countingClient) DoDeadline(_ *Request, _ *Response, _ time.Time) error {
	c.requests++
	return c.err
}

// A client that was just added, or whose penalty has ended, has handled fewer
// requests than the others. It must get its share of the next requests, not
// all of them until it has caught up.
func TestLBClientAddedOrRecoveredClient(t *testing.T) {
	t.Parallel()

	do := func(t *testing.T, lbc *LBClient, n int) {
		t.Helper()
		var req Request
		var resp Response
		for range n {
			if err := lbc.DoDeadline(&req, &resp, time.Now().Add(time.Second)); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		}
	}

	t.Run("added", func(t *testing.T) {
		t.Parallel()

		a, b, added := &countingClient{}, &countingClient{}, &countingClient{}
		lbc := &LBClient{Clients: []BalancingClient{a, b}}
		do(t, lbc, 1000)

		lbc.AddClient(added)
		do(t, lbc, 300)
		if added.requests < 99 || added.requests > 101 {
			t.Fatalf("the added client got %d of 300 requests. Expecting about 100", added.requests)
		}
	})

	t.Run("penalized", func(t *testing.T) {
		t.Parallel()

		a, b := &countingClient{}, &countingClient{}
		lbc := &LBClient{Clients: []BalancingClient{a, b}}
		do(t, lbc, 2)

		penalized := lbc.cs[1]
		penalized.incPenalty()
		do(t, lbc, 1000)
		if b.requests != 1 {
			t.Fatalf("the penalized client got %d requests. Expecting none", b.requests-1)
		}

		penalized.decPenalty()
		b.requests = 0
		do(t, lbc, 100)
		if b.requests < 49 || b.requests > 51 {
			t.Fatalf("the client got %d of 100 requests after its penalty. Expecting about 50", b.requests)
		}
	})
}

func TestLBClientConcurrentGet(t *testing.T) {
	t.Parallel()

	lbc := &LBClient{Clients: []BalancingClient{&mockBalancingClient{}, &mockBalancingClient{}, &mockBalancingClient{}}}

	const goroutines, gets = 8, 30000
	var mu sync.Mutex
	picked := make(map[*lbClient]int)
	var wg sync.WaitGroup
	for range goroutines {
		wg.Go(func() {
			n := make(map[*lbClient]int)
			for range gets {
				n[lbc.get()]++
			}
			mu.Lock()
			defer mu.Unlock()
			for c := range n {
				picked[c] += n[c]
			}
		})
	}
	wg.Wait()

	const fair = goroutines * gets / 3
	for i, c := range lbc.cs {
		if n := picked[c]; n < fair*9/10 || n > fair*11/10 {
			t.Errorf("client %d was picked %d times. Expecting about %d", i, n, fair)
		}
	}
}
