// Package http2 provides native HTTP/2 support for fasthttp.
//
// HTTP/2 is opt-in. Use ConfigureServer for ALPN and same-port cleartext
// prior-knowledge dispatch, with the h2c Upgrade handshake if
// ServerConfig.EnableUpgrade asks for it, or ServeConn for a dedicated
// prior-knowledge connection. ConfigureHostClient and
// ConfigureClient install the multiplexed client transport while retaining
// the built-in HTTP/1 fallback. TLS clients prefer HTTP/2 unless
// RequireHTTP2 is selected; cleartext HTTP/2 requires PriorKnowledge.
//
// A client sends a request whole before Do hands its response over, as it
// does over HTTP/1: Do isn't full duplex. With a streamed response, which the
// caller reads once Do has returned, a server that answers at length while
// it still reads a long upload can fill the response's flow-control window
// before the upload is done, and the request's deadline or the write
// timeout is what ends that. OpenStream gives both directions at once, for
// an extended CONNECT. A streamed response body keeps its stream, one of
// the connection's concurrent streams, until it is read to its end or
// closed with Response.CloseBodyStream.
//
// Server push and extended CONNECT are disabled by default. A CONNECT
// request, plain or extended, is a tunnel exposed as a request-scoped
// fasthttp.StreamConn through RequestCtx.AcceptStream. Physical connection
// hijacking is unavailable to multiplexed requests; RequestCtx.TryHijack
// returns fasthttp.ErrHijackNotSupported.
package http2
