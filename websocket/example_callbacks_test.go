package websocket_test

import (
	"context"
	"log"
	"sync/atomic"
	"time"

	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/websocket"
)

// session is the state of one connection. Its onPing method is that
// connection's callback, so each request gets its own options.
type session struct {
	lastPing atomic.Int64 // Unix nanoseconds; the callback runs on CloseRead's goroutine.
}

func (s *session) onPing(context.Context, []byte) {
	s.lastPing.Store(time.Now().UnixNano())
}

// A server that only pushes drops a client that stopped pinging.
func ExampleAcceptOptions_onPingReceived() {
	handler := func(ctx *fasthttp.RequestCtx) {
		s := &session{}
		s.lastPing.Store(time.Now().UnixNano())
		opts := &websocket.AcceptOptions{OnPingReceived: s.onPing}
		err := websocket.Accept(ctx, opts, func(c *websocket.Conn) {
			c.CloseRead(c.Context())
			tick := time.NewTicker(10 * time.Second)
			defer tick.Stop()
			for {
				select {
				case <-c.Context().Done():
					return
				case now := <-tick.C:
					if now.Sub(time.Unix(0, s.lastPing.Load())) > time.Minute {
						_ = c.Close(context.Background(), websocket.StatusPolicyViolation, "no ping for a minute")
						return
					}
					if err := c.Write(c.Context(), websocket.MessageText, []byte(now.Format(time.RFC3339))); err != nil {
						return
					}
				}
			}
		})
		if err != nil {
			log.Printf("websocket: %v", err)
		}
	}
	log.Fatal(fasthttp.ListenAndServe(":8080", handler))
}
