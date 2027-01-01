// Package hijack lets fasthttpadaptor and websocket reach a part of
// RequestCtx.Hijack that isn't public.
package hijack

import (
	"errors"
	"net"
)

// ErrTimedOut is returned by TakeDeadlines if the request timed out. The
// server goes on using the connection then.
var ErrTimedOut = errors.New("hijack: request timed out")

// TakeDeadlines clears the deadlines of the connection of ctx, which must be
// a *fasthttp.RequestCtx that Hijack was called on, and has the server leave
// them alone from then on. If they can't be cleared, the server still clears
// them when it hands the connection over.
//
// The responses to earlier pipelined requests that the server holds back are
// sent first, under its write deadline. TakeDeadlines returns an error if that
// fails; the server closes the connection then.
//
// Once TakeDeadlines succeeds, a timeout handler that ctx is served by no longer
// times out: it waits for the handler to return instead.
//
// It is set by the fasthttp package.
var TakeDeadlines func(ctx any) error

// Buffered returns a copy of the bytes the server has read from the connection
// of ctx, which must be a *fasthttp.RequestCtx, past the current request. It
// returns nil if there are none, or if the request timed out.
//
// It is set by the fasthttp package.
var Buffered func(ctx any) []byte

// Unbuffered reports whether each Read of c, the connection given to a
// fasthttp.HijackHandler, is one from the network, because the server had
// released its read buffer, as it does with ReduceMemoryUsage.
//
// It is set by the fasthttp package.
var Unbuffered func(c net.Conn) bool

// TakeClose leaves it to the caller to close c, the connection given to a
// fasthttp.HijackHandler: c.Close closes it at once from then on, and the
// server doesn't when the handler returns. TakeClose must not be called
// concurrently with c.Close.
//
// It is set by the fasthttp package.
var TakeClose func(c net.Conn)
