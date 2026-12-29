// Package websocket implements the WebSocket protocol (RFC 6455) on top of
// fasthttp.
//
// Servers call [Accept] from a fasthttp request handler; applications served
// through fasthttpadaptor call it from a fasthttp handler, not from the
// adapted net/http one. Clients call [Dial].
//
// [Conn] methods take a context for cancellation and deadlines. A read or
// write that is cancelled or times out closes the connection, since the frame
// stream cannot be resumed. One that gives up before its operation starts,
// while waiting for another call, leaves it open; a read with a Pong to send
// and a [Conn.Writer] with part of its message sent have started. ReadTimeout
// and WriteTimeout in the options bound each read and frame write without
// wrapping each context; see [AcceptOptions].
//
// Once a connection is closed, reads and writes return the error that closed
// it. A closing handshake, a protocol violation by the peer or a transport
// that failed without a Close frame yield a [CloseError] value, the last with
// [StatusAbnormalClosure]: inspect it with [CloseStatus], or with
//
//	var ce CloseError
//	if errors.As(err, &ce) { ... }
//
// After a violation, a message over MaxMessageSize included, the read that
// finds it tells the peer why with a Close frame. The connection is then over:
// [Conn.Context] is cancelled, and reads, writes and pings return the violation.
// The read itself first drops what the peer still sends, so that the frame is
// not lost with a reset, until the peer ends its side, has been silent for a
// second or five seconds have passed, or the read reaches its deadline. Then it
// closes the transport. An application that cleans up meanwhile does not cut
// that short: [Conn.CloseNow] returns at once and leaves the transport to the
// read, and cancelling the read's context has no effect anymore. A handler that
// returns waits for the read. So does [Conn.Close] while its context lasts,
// unless it is that read itself; a program that is about to exit should call it.
//
// Likewise, the reason in a Close frame from the peer explains whatever fails
// after it arrived, such as a write that was still in progress.
//
// Otherwise a cancelled or expired context yields its error; ReadTimeout and
// WriteTimeout yield a timeout error; closing with [Conn.CloseNow], or writing
// after the Close frame has been sent, yields [net.ErrClosed], and a ping or
// pong callback that panicked or exited its goroutine an error wrapping it.
//
// Compression with permessage-deflate (RFC 7692) is off unless CompressionMode
// in the options enables it; MaxMessageSize then bounds messages before and
// after decompression.
package websocket
