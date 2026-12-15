# HTTP/2 design notes

The `http2` package implements HTTP/2 directly on fasthttp's `Request`,
`Response` and `RequestCtx`. It does not go through `net/http`.

## Concurrency model

This is the server's. One goroutine (the "owner") holds a connection's
state: stream table, settings, the HPACK encoder, flow control windows,
GOAWAY state and the response schedule. There are no locks around this
state. (The client, whose requests arrive on their callers' goroutines,
keeps its connection's state under a mutex and its writes under a slot of
their own.)

The other goroutines per connection are:

- a reader, blocked in `ReadFrame`, which sends frames to the owner over a
  bounded channel. The HPACK decoder is its own: a header block is decoded
  where it is read, and reaches the owner as fields
- a writer, which only calls `net.Conn.Write` on byte batches prepared by the
  owner
- one worker goroutine per active stream to run the handler; workers are
  reused between streams
- one goroutine per streamed response body, the pump, which reads the body
  stream and hands its chunks to the owner

The application's code runs on the workers and the pumps, and on goroutines
of its own where it isn't part of either: a `SetBodyStreamWriter` writer;
what lets go of a request once its stream is over, the closing of its user
values, the completion callback of its response, the `Close` of a body
stream the handler put on the request; and the `Close` of a response body
stream the server doesn't read to its end. A body stream that an Expect
callback put on the request is closed with the callback's job, before the
upload it accepted takes its place. Two things run
on the owner, which serves nothing else of the connection meanwhile, so
they must not block: `Server.HeaderReceived`, which decides how a stream's
body is read before any worker has the stream, and `Server.ConnState`, when
a connection's first request makes it active and its last one leaves it
idle.

Response scheduling uses RFC 9218 urgency. Within the same urgency,
non-incremental responses are sent one at a time in stream ID order and
incremental responses are interleaved. The RFC 7540 priority tree is not
implemented (deprecated by RFC 9113).

### Write batching

Design goal: one read syscall per incoming burst, one write syscall per
outgoing burst.

- The reader uses a buffered reader and marks each event if the next frame is
  already in the buffer, so the owner knows more input is coming.
- The owner counts started handlers and delays the flush until they have
  reported back, for 1ms at most. The wait is for a burst of fast handlers:
  what the connection receives meanwhile doesn't extend it, so a finished
  response is never held longer than that. The handlers still running at the
  deadline are written off, tagged by a generation counter.
- A written-off handler's response goes out when the handler returns, without
  waiting for the handlers started since; those are written off with it. The
  same goes for a chunk or the end of a streamed response, and for an
  informational response, once the batch their stream started in is over. On
  a connection whose handlers outlast the wait, every response is therefore
  flushed as soon as it is ready.
- A batch is capped at 64 events. Larger batches benchmarked slower.
- The write loop collects all batches queued during the previous syscall and
  writes them with a single syscall.
- The flusher iterates a queue of streams with pending output, not the whole
  stream table.

### Client stream IDs

The client assigns a stream ID right before writing HEADERS, while holding
the connection write slot. Results:

- HEADERS wire order always matches stream ID order.
- A request canceled before reaching the write slot never consumes an ID.
- RST_STREAM goes through the same slot, so it cannot arrive before its own
  HEADERS.

Request timeouts reset only their own stream. A producer parked on a full
write queue is bounded by `WriteByteTimeout` instead of its request deadline:
abandoning a partly queued frame would fail the connection.

A GOAWAY that arrives while a request's header block is being encoded finds
that block owed to the peer, for the HPACK state it changed. A stream the
GOAWAY still covers, as the first GOAWAY of a graceful shutdown covers every
stream, is committed like any other. One past it is sent and reset, and
reported as a request the connection didn't take.

`Do` sends the whole request before it hands the response to its caller, as
it does over HTTP/1. A response can arrive while the upload goes on, and its
header block alone isn't success: with a streamed response body, `Do` returns
once the upload and the `Close` of the request's body stream have settled,
and a failure of either fails it. A response that is complete before the
upload ends stops the rest of the upload and stands; a `Close` that fails
after a body that went out whole fails `Do`, as it does over HTTP/1. The
first error a stream ends with is the one `Do` returns.

Since the caller reads a streamed response only after `Do` has returned, a
server that answers while it reads a large upload can fill the response's
flow-control window before the upload is done, and neither side moves until
the write deadline or the request's deadline ends it. `Do` isn't full duplex.
`OpenStream` gives both directions at once for an extended CONNECT; there is
no equivalent for an ordinary request.

`HostClient.WriteTimeout` is one deadline for a request's write phase: the
waits for the write slot and for flow-control credit, and the Reads of the
request's body stream. A Read that waits for its producer can only be ended
if the stream allows a `Close` under it, as a `net.Conn` and an
`io.PipeReader` do: the write deadline, the request's deadline, a reset or a
response that came first closes such a stream, once, and `Do` waits for the
`Close` to return. Any other reader returns by itself.

## Dependencies

Frame encoding/decoding and HPACK come from `golang.org/x/net/http2`
(already a fasthttp dependency). `MetaHeadersFrame` is not used: HEADERS and
CONTINUATION payloads are decoded into pooled buffers by this package,
because the x/net path allocates per message and its frame cache only covers
DATA frames.

## Negotiation

- TLS: ALPN. `PreferHTTP2` offers `h2` and `http/1.1`; if the peer picks
  HTTP/1.1 the connection is handed to the HTTP/1 client without redialing.
  `RequireHTTP2` returns `ErrHTTP2Required` instead.
- Cleartext server: prior knowledge (preface detection on the same listener
  as HTTP/1). The `Upgrade: h2c` handshake is off unless
  `ServerConfig.EnableUpgrade` is set: RFC 9113 dropped it, and behind a
  proxy that forwards the `Upgrade` header it lets requests pass the proxy
  unseen. When on, the upgraded request becomes stream 1; the upgrade is
  declined for TLS connections, streamed request bodies and pipelined
  requests. A declined or disabled upgrade is served as HTTP/1.
- Cleartext client: `PriorKnowledge` only.

## Request/response semantics

Pseudo-headers map to fasthttp header fields. Rejected: connection-specific
headers, `TE` other than `trailers`, field values with leading or trailing
whitespace, malformed or duplicate content lengths, invalid trailers,
malformed CONNECT, bodies that don't match their content length. A `Trailer`
declaration is recorded with the HTTP/1 parser's rules (names accumulate,
header-section fields stay put); one naming a forbidden field answers 400
through `ErrorHandler` with `ErrBadTrailer`, as HTTP/1 does. The trailer
fields a request arrives with are filed as HTTP/1's parser files them: the
header getters don't return them, so a trailer can't stand in for a header
the request lacks; `PeekTrailer` and `PeekAllTrailer` return them. Those of a
streamed upload appear when its reader reaches the end, in the request the
body was created with: a handler that timed out reads on with its own request
while the stream answers with another. An undeclared
buffered body that completes empty reports `ContentLength()` 0 without a
`Transfer-Encoding` entry, as HTTP/1's empty chunked body does.
Header names go on the wire lowercase. Sensitive fields are never-indexed.
A handler's `TE` response field is dropped with the other connection-specific
fields (RFC 9113, Section 8.2.2); HTTP/1 writes it. The fields an HTTP/1
`Connection` field nominates are that connection's too: a message that was
read from HTTP/1 and is sent on goes without them, in either direction.
A `Host` may be spelled differently from the `:authority` it comes with, in
case or by the port that is the scheme's default; one that names another
host or port makes the request malformed. The client checks a request's
method, scheme and path as the server checks the ones it receives, and
sends none it would refuse itself. An `OPTIONS *` goes out with its asterisk
under `DisablePathNormalizing`, as over HTTP/1: the URI's normalizer makes
`/%2A` of it otherwise. A final response's status has three
digits and isn't informational, or its stream fails with `INTERNAL_ERROR`
before a field is encoded. A code of three digits past 599, which RFC 9110
has no class for, goes out as the handler set it, as HTTP/1 writes it.
A CONNECT has no content: a `Content-Length` it comes with doesn't measure
the tunnel's DATA, and `OpenStream` sends none.
A message that arrived over HTTP/2 with a known length and is written as
HTTP/1 while its body is still being read keeps that length when it
announced no trailers: a trailer section the peer sends unannounced is
there to read at the body's end (`PeekTrailer`), and isn't written.
With `DisableHeaderNamesNormalizing`, ordinary request fields are stored under
their lowercase wire names, so `Peek` with a canonical name misses them; the
special-header accessors and `All()` keep their own behavior.
Trailer values stay out of the initial header block; the `trailer`
declaration goes in it, as HTTP/1 writes it.
Connection-close intent (`Server.DisableKeepalive`, `ctx.SetConnectionClose`,
a `Connection: close` response header) starts the graceful close once the
response is framed: GOAWAY, in-flight streams finish, the connection closes;
the header itself stays off the wire. `MaxRequestsPerConn` stays HTTP/1-only.

Push and extended CONNECT exist but are off by default. Push is same-origin
GET/HEAD, promised only on client-initiated streams and limited to 16
pushes at a time within the concurrent stream count. A promise counts
toward the peer's `SETTINGS_MAX_CONCURRENT_STREAMS` from the moment it is
made; when the peer lowers the limit before a promised response has
started, the promises that no longer fit are reset, the last one first.
Extended CONNECT
requires the peer's
`SETTINGS_ENABLE_CONNECT_PROTOCOL=1`. `RequestCtx.AcceptStream` and
`HostClient.OpenStream` expose the stream as a `fasthttp.StreamConn`.
A plain CONNECT is a tunnel like an extended one: the handler runs at the
headers, as HTTP/1 runs it for a CONNECT without a body, with the request
body stream as the tunnel's read side, no body cap or timer, and
`AcceptStream` allowed without the extended-CONNECT setting, which stays
required for requests carrying `:protocol`.

A response body stream is read through the sized reader HTTP/1's
fixed-length writer uses (a bare `*os.File` stops at the declared length).
Only the bare `io.EOF` followed by a clean Close completes the response: a
Close error, a read error wrapping `io.EOF`, or a recovered panic in Read or
Close resets the stream with `INTERNAL_ERROR` before END_STREAM, the panic
logged through `Server.Logger` as HTTP/1's `*ErrBodyStreamWritePanic`. That
holds for a body the server compresses too, whose stream is read and closed
on the compressor's goroutine.
Handler panics outside the body stream stay process-fatal, as in HTTP/1.

The client reads a request body stream the same way, through
`ProtocolClientContext.RequestBodyReader` with `Request.Write`'s rules, and
completes the upload only on the bare `io.EOF`: bytes returned with a wrapped
EOF go out without END_STREAM and the reader's error fails the request
locally (not normalized as a connection error, not retried). The default
`Content-Type` of a bodied request goes on the wire without being stored in
the caller's header, as HTTP/1 writes it, and so does the `Authorization`
made of a URL's credentials, under HTTP/1's rule for when it applies. The
`:authority` is the request's `Host`, or else its URI's host. Where it came
from doesn't say that it was parsed: a `Host` set in the URI's place
(`UseHostHeader`) and `Request.SetHost` store what they are given. So the
client validates what it is about to send as this package's server validates
what it receives, the bytes of a host, which leave out userinfo and anything
not ASCII, and its structure by the URI parser, and sends none it would
refuse itself, where HTTP/1 writes the field as it is. The zone of an IPv6
address has a meaning at the sender only and isn't sent, nor counted toward
the peer's header list limit, but it has to be one: a URI's host keeps it
unescaped, to the last bracket, a `Host` its caller wrote spells it as a
URI does, and the URI parser sees either in that spelling. What validates
remembers the authority a connection keeps sending and nothing longer than
a real one. A CONNECT's
authority has a port besides. A response's `StatusMessage()` is
the standard text for its code (HTTP/1's "Unknown Status Code" fallback
included). A second `content-length` field in a response or promised request
block is malformed. Response `Trailer` declarations follow the HTTP/1 parser
(names accumulate, header-section fields stay put, a forbidden name fails the
response); a declaration on a 1xx block isn't validated. A peer's reset
reaches both `StreamConn` ends, and the reader of a request body, as an
error matching `ErrStreamClosed`; the client's keeps its `*StreamError`
identity.

gRPC works without dedicated API:

- unary: normal handler + `AddTrailer("Grpc-Status")`
- streaming: `Server.StreamRequestBody` + `ctx.RequestBodyStream()` +
  `SetBodyStreamWriter`. A `Flush` hands what was written to the
  connection at once. It isn't a DATA frame boundary: what several flushes
  wrote while the connection was busy goes out together, and gRPC's own
  message framing is what delimits messages.
  Trailers are encoded after the stream writer returns, so the writer may
  still set trailer values, and declare a trailer the header block didn't
  know of: what the trailer section holds when the body ends is what
  follows it, as over HTTP/1, and a header field of the name stays in the
  block it went out with. (A writer the handler started itself, by reading
  the body before it returned, runs while the header block is made: it sets
  the values of trailers that were declared before, and declares none.)
  A writer the server starts runs after the handler returned: once
  the pump reads the body, after the response headers went out, so values it
  sets never race with header encoding; or, when the body is never read (a
  bodyless or replaced response, a stream reset first), once the stream is
  over, with failing writes, so what it releases is released.
  Once the stream was reset, nothing is sent: the writer's Write fails,
  and trailers it sets afterwards go nowhere.
- errors without a body: set `grpc-status` as a normal header and don't
  declare trailers (gRPC "Trailers-Only"). nginx drops trailers on bodyless
  responses otherwise.

See `examples/grpcserver`.

## Limits

Bounded: concurrent streams, event/command queues, frame size, HPACK tables,
header list size, cached header strings, push depth (fixed at one level), pending priority
updates, closed-stream tombstones. More than 1000 peer or peer-induced
RST_STREAM/s, or a CONTINUATION run longer than 64 frames, closes the
connection with `ENHANCE_YOUR_CALM`. `SETTINGS_MAX_CONCURRENT_STREAMS` counts
streams open on the wire. A reset by the peer frees a stream's place there
and ends nothing that runs for it, so the same number is also a bound on
jobs: on the requests that have started and aren't released, with later
handlers queued in order. A request takes its slot with its first job and
gives it back once, when its context has been released by whatever used it
last: the handler, the pump of its response body, whose reader may stay
blocked, a `SetBodyStreamWriter` writer that hasn't returned, the closing of
its user values or of a body stream, a handler that timed out and goes on.
It doesn't give the slot up in between and take it again, which would let
another request in and the bound be exceeded when it came back. The bytes of
a buffered body are charged the same way, and a push has a bound of its own
for work that outlasts its stream. Refusals for capacity don't count as rapid
resets, and neither do the peer's resets of streams the server has reset
already.

One consequence is intended: a handler that has returned keeps its slot
while its response waits for the peer's flow-control credit. With one stream
reset but still running and another waiting for credit, a third request on a
connection limited to two waits for a slot, with a place free on the wire. A
client that wants its answer gives the response it holds up the credit, or
resets it.

`MaxRequestBodySize` applies to buffered bodies: a request over it is
answered through `ErrorHandler` with `ErrBodyTooLarge` before the handler, as
in HTTP/1. With `StreamRequestBody`, or on a CONNECT tunnel, the body isn't
capped at all, also as in HTTP/1: the handler reads everything and flow
control bounds what is in flight.

Two independent upload defaults are intentional:

**Connection receive flow-control window: 4 MiB** (1 MiB per stream), against
1 MiB for both in `golang.org/x/net/http2`.
`MaxUploadBufferPerConnection` controls this wire-level window only. It limits
unconsumed DATA in flight and is replenished as the server copies or consumes
request bytes; it is not a cap on the total size of ordinary buffered bodies.
Consumed credit is announced in batches: it is held back while it is under
half the window and the peer has more left than is held. Both sides look at
that again whenever the connection's window is debited, since the streams
nobody reads can spend the rest of it after the bytes of another were
consumed, and the held credit is then all that one can be sent with.
A streamed body's reader records what it consumed, and its Close, under the
body's mutex and queues the body on the connection without blocking; the
owner applies the coalesced records when it runs, so a Read never waits on a
writer the peer stalled. A `StreamConn.Close` that must reach the owner still
does.

**Buffered request-body budget: 128 MiB per connection.**
`MaxBufferedRequestBodyPerConnection` is a separate hard aggregate memory
budget held until each buffered request's handler and stream are released. A
stream that would exceed this budget is reset with `ENHANCE_YOUR_CALM`.
Streamed bodies don't count; flow control bounds them. The larger default is
deliberate: ordinary HTTP/2 multiplexing must allow, for example, eight
concurrent 1 MiB uploads and thirty-two concurrent 4 MiB uploads without
turning connection memory pressure into routine request failure. Services with
larger or more numerous buffered uploads can raise the budget explicitly or
enable `StreamRequestBody`.

This is a retained-body limit, not a total connection heap limit. The
independent RequestCtx cache described below can coexist with active bodies;
deployments with a strict per-connection memory target must size both
`MaxBufferedRequestBodyPerConnection` and
`Server.MaxProtocolRequestCtxCacheBytes`.

`Server.MaxRequestBodySize` remains the independent per-request limit and
defaults to 4 MiB. Increasing the aggregate budget does not make an 8 MiB
individual request valid unless that server limit is raised too.

| | 16 MiB | 4 MiB | 1 MiB (x/net default) |
| --- | ---: | ---: | ---: |
| streamed 1 MiB upload | 309 us | 327 us | 394 us |
| buffered 1 MiB POST | 191 us | 170 us | 205 us |
| small GET, 100 streams | 5.84 us | 5.28 us | 5.16 us |
| small GET, 1000 streams | 5.77 us | 5.49 us | 5.45 us |

16 MiB doesn't help the measured flow-control path. 1 MiB makes streamed
uploads 27% slower. So the wire-level default remains 4 MiB; the independent
buffered-body budget is 128 MiB so normal multiplexed uploads are not rejected
at the flow-control window.

**Per-connection RequestCtx cache: 128 MiB** (max 256 entries). Released
contexts are cached on the connection before falling back to the shared
server pool, so a busy connection keeps its body buffers. Measured with 1 MiB
POSTs: 86 B/op at 128 MiB, 368 KB/op at 32 MiB, 2.8 MB/op at 8 MiB. Body and
header arena capacities both count against the limit. Downside: this memory is
only freed when the connection closes, not by GC.
`Server.MaxProtocolRequestCtxCacheBytes` changes the limit, negative disables
the cache. x/net buffers bodies in fixed 16 KiB pools instead, which is why
it allocates on every request.

The HPACK decoder is `golang.org/x/net`'s. It takes a second table size
update at the start of a block for one that follows a field, unless its table
is empty, and so refuses the smallest size followed by the final one that RFC
7541, Section 4.2 has a peer send after several changes. The codec follows a
block's leading updates itself and closes the decoder after each, so each is
taken as a block's first. The other side of that check is left as it is: an
update after a field is accepted while the table is empty, where it should
fail the connection. Both are reported as golang/go#84073.

A request header block over `MaxHeaderListSize` is answered on its stream,
through `ErrorHandler` with `*fasthttp.ErrSmallBuffer` (431 by default), and
decoded to its end to keep the HPACK table in sync. That holds for one value
that alone exceeds the size as for many fields that add up to more. A block of
more than twice the size, compressed, isn't decoded: it closes the connection.

`SETTINGS_MAX_HEADER_LIST_SIZE` uses RFC 9113's name + value + 32 accounting;
the Go objects materialized for those fields have additional slice and struct
overhead. Capacity planning therefore must not treat the advertised header
list size multiplied by concurrent streams as an exact heap ceiling.

`Server.ReadTimeout` bounds a request's header block (HEADERS payload and
CONTINUATIONs, as one connection read deadline) and, from the end of the block,
its body (a per-stream timer, `HeaderReceived.ReadTimeout` overriding); waiting
for the next frame header on an active connection is bounded by neither, and a
CONNECT request, extended or not, carries no body timer. `Server.WriteTimeout`
(`HeaderReceived.WriteTimeout` overriding) is one deadline per response,
counted from the return of the handler, or of the `ErrorHandler` or the Expect
callback that answered in its place: the response's body must be queued to the
connection writer by then, also when the peer withholds flow-control credit or
reads so slowly that the writer has no room for it, or the stream is reset with
`INTERNAL_ERROR`. A flush that waits for the writer takes no commands, so it
checks the deadline itself before it frames more of a response, and it frames
no more at a time than the writer takes. The header block isn't under the
deadline: once encoded it is owed to the peer, and a response that is nothing
else, a HEAD request's, has none. The socket write itself is bounded by
`WriteByteTimeout`. A stream a registered `StreamHandler` took over has no
response timer. On a connection known to be HTTP/2, by ALPN or after an h2c
Upgrade, the client preface has its own 10-second fallback when all server
read/idle timeouts are zero. A cleartext listener tells HTTP/2 from HTTP/1 by
a connection's first bytes, which the server reads under `Server.ReadTimeout`
like the start of an HTTP/1 request: with that zero, a peer that sends part
of the preface and stops is kept as one that sends part of a request line is.

A fully handshaken idle HTTP/2 connection still retains frame, HPACK, read, and
write state and is materially larger than an idle HTTP/1 connection. Deployments
must size `Server.Concurrency` and `MaxConnsPerIP` for that footprint and set
`IdleTimeout` when silent established peers should be reaped. The protocol
package cannot silently lower the shared server-wide connection limit without
also changing HTTP/1 capacity on the same listener.

## Teardown

All stream ends (EOF, reset, response pump done, CONNECT tunnel done,
forced shutdown) go through one finalizer owned by the connection. A stream
returns to the pool only after the handler and the response pump have
finished and the wire state is terminal; a stream whose job set a timeout
response and may still be using its RequestCtx stays out of the pool.

The finalizer gives the stream's RequestCtx back through
`ProtocolServerContext.ReleaseRequestCtx`, which says what became of it, by
who may still use it:

- pooled: nobody does, and it was reset. That includes a response body
  stream the server dropped unread or stopped reading, once its pump and its
  `Close` have returned.
- releasing: something the server knows of still uses it and will be done. A
  handler that timed out and still runs: what the context holds, its user
  values, multipart files and body streams, is released by whichever of the
  server and that handler is done with it last, as the server releases an
  HTTP/1 request's, after body writers that never started have run. The
  finalizer doesn't look at its response, which the handler may be setting.
  Or a `SetBodyStreamWriter` writer that hasn't returned, which releases the
  context when it does and like any other, by resetting it. Or something of
  the application's to call for that reset, see above: it runs on a
  goroutine of its own. In each case the Server reports the release once,
  and the request's charges, which went along with the context, are returned
  then.
- retained: the application keeps it, with `TimeoutErrorWithResponse`. It
  has no end the server could hear of, so the charges are returned at once.
  A handler that works on with such a context is outside the connection's
  bounds, as it is over HTTP/1.

A response body stream has one owner of its `Close`. The pump closes it at
the body's end. The owner takes it from the response when it cuts the pump
short and the stream allows a `Close` under a `Read`, as a `net.Conn`, an
`io.PipeReader`, the reader of `NewBoundedStreamReader` and the stream the
server compresses a body with do; when a response without a body drops it,
whose header block waits for the `Close` and fails with it; and when the
stream ends before its response started. Those run on goroutines of their
own, and the stream isn't finalized before they have returned.

Which streams those are is the root package's to say, for the server
(`InterruptResponseBodyStream`) and for the client's upload
(`RequestBodyClosesDuringRead`); `io.Closer` alone doesn't say it. A
compressed body has a second reader, the compressor, in the application's
stream. Ending the body before its end stops the compressed output at once
and closes the application's stream under the compressor only if that
stream allows it; otherwise the compressor closes it when its `Read`
returns. Whoever ends the body waits for the compressor, the pump that
stopped by itself, at a failed write or a length the body overran, as much
as the owner that cut it short, and the request stays charged until then.

That the connection started no pump doesn't say that nothing reads the
body: a `Read` by the application starts the compressor too. So every
`Close` of a compressed body is that one, `TakeResponseBodyStream`'s for a
body the connection drops included. A compression that failed is over for
its reader before the application's stream is closed, as a `Read` that
failed is reported to the peer before the pump closes its stream: that
`Close` may take its time.

Starting a disposal, waiting for it and releasing what it may still use are
three things. The response of a handler that timed out is never sent, and
the Server releases what its context holds in that order: body writers find
their writes failing, those that already run as much as those that never
started, which run all the same, and they are waited for. A compressor that
was started has its output ended, and is waited for where the application's
stream ends a `Read` with its `Close`; then the user values, the multipart
files and the request's body stream go. Any other stream returns from its
`Read` when it does, and what ends that `Read` may be one of the user
values, a pipe's writer for one, so they don't wait for it: the compressor
is waited for after them, and the release is reported when it has returned.
(Over HTTP/1, where nobody waits for the context, nobody waits for that
compressor either, as nobody did.) A panic of the stream's `Close` is
recovered and logged there too. A context that a body writer still runs with is
released by that writer when it returns, and like any other: it is reset
then, callback included.

A body writer that already runs when its handler returns may be setting a
trailer while the response is prepared. The trailer section is the writer's
until it returns, and the header block is made of the header section alone:
the connection iterates that and asks the header for nothing that reads a
trailer's value or uses the header's scratch. So the default `Server` goes
out unless the header section has one; a value filed as a trailer, where
`Server` is announced as one, doesn't stand in for it as it does over HTTP/1.
The same goes for the hints of a 103: they are the header section's `Link`
fields, and one filed as a trailer goes out with the trailers.

Closing the reader of a body writer tells the writer to stop, and doesn't
say that it has: one that already runs, because the handler read from its
own response, finds its writes failing and may still set a trailer for
that. Whoever closes the body of a response that goes on, a 204 the
handler's status made of it, waits for such a writer as for a compressor,
and has the response to itself afterwards. The writer may be in a `Read` of
the upload, which closing its output doesn't end: the upload is ended for
its reader first. One that never started isn't started there; it runs when
its context is released.

The 501 of a rejected hijack has a context of its own, as a timeout's
response has. The handler's response isn't sent, and its context is released
as a whole, by the Server and off the owner: its body writers end or run,
its body stream is closed with what reads it waited for, its completion
callback runs after that. None of it is the 501's to wait for.

A connection that ends waits for what still runs for its streams, as it
always did, but stream by stream: each is finalized when its own job, pump
and `Close` are back, in the order that happens in, and the connection's
goroutine collects the rest only then. What runs for one stream may wait for
something that the end of another releases, a user value closed with its
request, and a wait for all of them before any is released would never end.
A handler that doesn't return still holds its connection's end up.

The connection answers for the bodies it is handed and for what it replaces
itself. A response the application replaces, with `ctx.Error`, `SetBody` or
`Response.Reset` inside its handler, is the `Response`'s to close, as it is
over HTTP/1: its completion callback runs in that call, and a compressor
the handler had started by reading its own response has its stream closed
under it. Where that stream ends a `Read` with its `Close`, the call waits
for the compressor; any other stream's compressor is not waited for, and is
the application's goroutine to account for, like one it starts itself.

An accepted `StreamConn` closes in order on the server: END_STREAM, then
RST_STREAM(NO_ERROR) once the StreamHandler has returned, for a peer that
hasn't ended its side; a write still in progress, or an END_STREAM the write
deadline cuts short, resets the stream at once (CANCEL). The client's
one-second grace for the peer to complete its side is a separate rule.

Shutdown: send GOAWAY, PING barrier to fix the last accepted stream ID, final
GOAWAY, drain. If the shutdown context expires first, connections are closed
and remaining streams canceled. A peer's GOAWAY is recorded (new pushes are
refused); the connection then lives until `IdleTimeout` closes it.

A client `Transport` keeps one pool per `HostClient`. The pool is
unregistered once nothing uses it: after its last connection retires, after a
failed dial, or when the last queued request leaves. A pool that recorded the
ALPN fallback to HTTP/1 stays while the `HostClient` lives, so later requests
skip the HTTP/2 attempt; `HostClient.CloseIdleConnections` removes it, which
`fasthttp.Client` calls for a `HostClient` its cleaner drops. A
`CloseIdleConnections` that finds a connection still retiring completes once
the retirement does.

## HTTP/3

The protocol hooks in the root package (request lifecycle, push,
informational responses, bidirectional streams) don't expose any
HTTP/2 types. An HTTP/3 package can implement them with QUIC streams and
QPACK directly.

## Testing

Interop tests run both directions against `golang.org/x/net/http2`, plus:
TLS ALPN, HTTP/1 fallback, prior knowledge, h2c upgrade, same-port dispatch,
streaming, trailers, 103, push, extended CONNECT, GOAWAY, flow control,
rapid reset. The grpc-go interop client passes directly and through nginx
`grpc_pass`.

h2spec 2.6.0 strict passes. h2spec mostly covers RFC 7540/7541; RFC 9113
details, RFC 9218, RFC 8441 and rapid reset are covered by tests in this
package. One h2spec case (`http2/6.9.2/2`) depends on catching the server
mid-send and is skipped; `TestSettingsDecreaseDrivesSendWindowNegative`
tests the same behavior deterministically.

Fuzz targets exist but the repo's CIFuzz workflow doesn't build them; they
are run manually.
