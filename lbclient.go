package fasthttp

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// ErrNoAvailableClients is returned by LBClient methods when no clients are
// available, for example after every client has been removed.
var ErrNoAvailableClients = errors.New("fasthttp: no available clients")

// BalancingClient is the interface for clients, which may be passed
// to LBClient.Clients.
type BalancingClient interface {
	DoDeadline(req *Request, resp *Response, deadline time.Time) error
	PendingRequests() int
}

// LBClient balances requests among available LBClient.Clients.
//
// It has the following features:
//
//   - Balances load among available clients using 'least loaded' + 'least recently used'
//     hybrid technique.
//   - Dynamically decreases load on unhealthy clients.
//
// Clients and HealthCheck must be set before calling any LBClient methods.
// Calling any method with an empty Clients panics, and setting HealthCheck
// afterwards does not apply to Clients.
//
// It is forbidden copying LBClient instances. Create new instances instead.
//
// It is safe calling LBClient methods from concurrently running goroutines.
type LBClient struct {
	noCopy noCopy

	// HealthCheck is a callback called after each request.
	//
	// The request, response and the error returned by the client
	// is passed to HealthCheck, so the callback may determine whether
	// the client is healthy.
	//
	// Load on the current client is decreased if HealthCheck returns false.
	//
	// By default HealthCheck returns false if err != nil.
	HealthCheck func(req *Request, resp *Response, err error) bool

	// Clients must contain non-zero clients list.
	// Incoming requests are balanced among these clients.
	Clients []BalancingClient

	cs []*lbClient

	// Timeout is the request timeout used when calling LBClient.Do.
	//
	// A timeout set with Request.SetTimeout is used instead.
	//
	// DefaultLBClientTimeout is used by default.
	Timeout time.Duration

	mu sync.RWMutex

	once sync.Once
}

// DefaultLBClientTimeout is the default request timeout used by LBClient
// when calling LBClient.Do.
//
// The timeout may be overridden via LBClient.Timeout.
const DefaultLBClientTimeout = time.Second

// DoDeadline calls DoDeadline on the least loaded client.
func (cc *LBClient) DoDeadline(req *Request, resp *Response, deadline time.Time) error {
	c := cc.get()
	if c == nil {
		return ErrNoAvailableClients
	}
	return c.DoDeadline(req, resp, deadline)
}

// DoTimeout calculates deadline and calls DoDeadline on the least loaded client.
func (cc *LBClient) DoTimeout(req *Request, resp *Response, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	c := cc.get()
	if c == nil {
		return ErrNoAvailableClients
	}
	return c.DoDeadline(req, resp, deadline)
}

// Do calls DoTimeout on the least loaded client with the request timeout,
// or with LBClient.Timeout if the request has none.
func (cc *LBClient) Do(req *Request, resp *Response) error {
	timeout := req.timeout
	if timeout <= 0 {
		timeout = cc.Timeout
	}
	if timeout <= 0 {
		timeout = DefaultLBClientTimeout
	}
	return cc.DoTimeout(req, resp, timeout)
}

func (cc *LBClient) init() {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	if len(cc.Clients) == 0 {
		// developer sanity-check
		panic("BUG: LBClient.Clients cannot be empty")
	}
	for _, c := range cc.Clients {
		cc.cs = append(cc.cs, &lbClient{
			c:           c,
			healthCheck: cc.HealthCheck,
		})
	}
}

// AddClient adds a new client to the balanced clients and
// returns the new total number of clients.
func (cc *LBClient) AddClient(c BalancingClient) int {
	// Load LBClient.Clients first, so they are counted and kept in order.
	cc.once.Do(cc.init)

	cc.mu.Lock()
	defer cc.mu.Unlock()
	cc.cs = append(cc.cs, &lbClient{
		c:           c,
		healthCheck: cc.HealthCheck,
	})
	return len(cc.cs)
}

// RemoveClients removes clients using the provided callback.
// If rc returns true, the passed client will be removed.
// Returns the new total number of clients.
func (cc *LBClient) RemoveClients(rc func(BalancingClient) bool) int {
	// Load LBClient.Clients first, otherwise rc doesn't see them and the
	// first request brings them all back.
	cc.once.Do(cc.init)

	cc.mu.Lock()
	// defer so a panic in the user-supplied rc can't leak the lock.
	defer cc.mu.Unlock()
	n := 0
	for _, cs := range cc.cs {
		if rc(cs.c) {
			continue
		}
		cc.cs[n] = cs
		n++
	}
	// Nil out the now-unused tail so removed clients can be garbage collected.
	// This is done only after the loop so a panic in rc can't leave cc.cs with
	// nil holes that would later crash get().
	for i := n; i < len(cc.cs); i++ {
		cc.cs[i] = nil
	}
	cc.cs = cc.cs[:n]

	return len(cc.cs)
}

func (cc *LBClient) get() *lbClient {
	cc.once.Do(cc.init)

	cc.mu.RLock()
	defer cc.mu.RUnlock()

	cs := cc.cs
	if len(cs) == 0 {
		// No clients (e.g. all removed): avoid panicking on cs[0].
		return nil
	}

	for {
		minC := cs[0]
		minN := minC.PendingRequests()
		minU := atomic.LoadUint64(&minC.lastUse)
		maxU := minU
		for _, c := range cs[1:] {
			n := c.PendingRequests()
			u := atomic.LoadUint64(&c.lastUse)
			if n < minN || (n == minN && u < minU) {
				minC = c
				minN = n
				minU = u
			}
			maxU = max(maxU, u)
		}
		// Look again if another goroutine has picked the same client meanwhile.
		if atomic.CompareAndSwapUint64(&minC.lastUse, minU, maxU+1) {
			return minC
		}
	}
}

type lbClient struct {
	c           BalancingClient
	healthCheck func(req *Request, resp *Response, err error) bool
	penalty     uint32

	// lastUse is higher for a client that was picked more recently.
	//
	// Don't compare the number of handled requests instead. A client that was
	// added later or was unhealthy for a while has handled fewer, and would get
	// all the requests until it has caught up.
	lastUse uint64
}

func (c *lbClient) DoDeadline(req *Request, resp *Response, deadline time.Time) error {
	timeout := req.timeout
	err := c.c.DoDeadline(req, resp, deadline)
	if !c.isHealthy(req, resp, err) && c.incPenalty() {
		// Penalize the client returning error, so the next requests
		// are routed to another clients.
		time.AfterFunc(penaltyDuration, c.decPenalty)
	}
	// A custom client may overwrite the timeout, but LBClient.Do reads it on the next call.
	req.timeout = timeout
	return err
}

func (c *lbClient) PendingRequests() int {
	n := c.c.PendingRequests()
	m := atomic.LoadUint32(&c.penalty)
	return n + int(m)
}

func (c *lbClient) isHealthy(req *Request, resp *Response, err error) bool {
	if c.healthCheck == nil {
		return err == nil
	}
	return c.healthCheck(req, resp, err)
}

func (c *lbClient) incPenalty() bool {
	m := atomic.AddUint32(&c.penalty, 1)
	if m > maxPenalty {
		c.decPenalty()
		return false
	}
	return true
}

func (c *lbClient) decPenalty() {
	atomic.AddUint32(&c.penalty, ^uint32(0))
}

const (
	maxPenalty = 300

	penaltyDuration = 3 * time.Second
)
