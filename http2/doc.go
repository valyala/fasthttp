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
// Server push and extended CONNECT are disabled by default. A CONNECT
// request, plain or extended, is a tunnel exposed as a request-scoped
// fasthttp.StreamConn through RequestCtx.AcceptStream. Physical connection
// hijacking is unavailable to multiplexed requests; RequestCtx.TryHijack
// returns fasthttp.ErrHijackNotSupported.
package http2
