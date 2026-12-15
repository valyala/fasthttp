// Server push, from promising a stream to enforcing the peer's limit.
// Only the connection's owner goroutine touches the connection's state.

package http2

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/valyala/fasthttp"
	xhttp2 "golang.org/x/net/http2"
)

// cancelExcessPromises resets the promised streams that a lowered
// SETTINGS_MAX_CONCURRENT_STREAMS leaves no place for, the last promised
// first. A promise without HEADERS of its own yet is only reserved, and its
// first, a 103's as much as the response's, would open a stream past the
// limit (RFC 9113, Section 5.1.2). The pushes that are open already
// complete, as that section allows.
func (c *serverConn) cancelExcessPromises() error {
	if c.activePushes <= c.peerMaxConcurrentStreams {
		return nil
	}
	var promised []uint32
	for id, stream := range c.streams {
		reserved := stream.isPush && !stream.responseHeaderSent() && !stream.informationalSent && !stream.wireClosed
		if reserved {
			promised = append(promised, id)
		}
	}
	slices.Sort(promised)
	for i := len(promised) - 1; i >= 0 && c.activePushes > c.peerMaxConcurrentStreams; i-- {
		if err := c.abortStream(promised[i], xhttp2.ErrCodeCancel, errPromiseOverPeerLimit); err != nil {
			return err
		}
	}
	return nil
}

func (c *serverConn) handlePush(parent *serverStream, target string, opts *fasthttp.PushOptions) error {
	if c.peerGoingAway {
		return fasthttp.ErrPushNotAllowed
	}
	if !c.config.enablePush || !c.peerAllowsPush {
		return fasthttp.ErrPushDisabled
	}
	if !parent.precedesFinalResponse() {
		return fasthttp.ErrPushNotAllowed
	}
	// Two counts: the pushes open on the wire, which the peer limits too,
	// and the pushes whose work isn't over, a handler, a body or what
	// outlives the stream. One that the peer reset leaves the first at once.
	pushExhausted := parent.isPush || c.activePushes >= maxPromisedStreams ||
		c.activePushes >= c.peerMaxConcurrentStreams || c.pushWork >= maxPromisedStreams
	if pushExhausted {
		return fasthttp.ErrPushLimit
	}
	if c.nextPushStreamID == 0 || c.nextPushStreamID > math.MaxInt32 {
		return fasthttp.ErrPushLimit
	}

	method := fasthttp.MethodGet
	if opts != nil && opts.Method != "" {
		method = opts.Method
	}
	if method != fasthttp.MethodGet && method != fasthttp.MethodHead {
		return errors.New("http2: pushed request method must be GET or HEAD")
	}
	if target == "" {
		return errors.New("http2: pushed request target is empty")
	}

	if opts != nil && opts.Header != nil {
		// The rules of RFC 9113, Section 8.4, shared with the client's
		// promise validation; All yields canonical names.
		for key, value := range opts.Header.All() {
			if err := validatePromisedField(c.strings.name(key), string(value)); err != nil {
				return err
			}
		}
	}

	parentURI := parent.request.URI()
	uri := fasthttp.AcquireURI()
	defer fasthttp.ReleaseURI(uri)
	if err := uri.Parse(parentURI.Host(), []byte(target)); err != nil {
		return fmt.Errorf("http2: invalid pushed request target: %w", err)
	}
	// An origin-form target is relative to the parent's origin.
	if target[0] == '/' {
		uri.SetSchemeBytes(parentURI.Scheme())
	}
	if !bytes.Equal(uri.Host(), parentURI.Host()) || !bytes.Equal(uri.Scheme(), parentURI.Scheme()) {
		return errors.New("http2: pushed request must have the same origin as its parent")
	}

	streamID := c.nextPushStreamID
	stream := newServerStream(c, streamID)
	stream.isPush = true
	stream.priority = parent.priority
	stream.remoteClosed = true
	stream.maxBody = parent.maxBody
	stream.writeTimeout = c.server.WriteTimeout
	requestCtx := c.protocolContext.AcquireRequestCtx(c.conn, stream)
	stream.request = requestCtx
	if opts != nil && opts.Header != nil {
		opts.Header.CopyTo(&requestCtx.Request.Header)
	}
	requestCtx.Request.SetURI(uri)
	requestCtx.Request.Header.SetMethod(method)
	requestCtx.Request.Header.SetHostBytes(uri.Host())
	requestCtx.Request.Header.SetRequestURIBytes(uri.RequestURI())
	requestCtx.Request.Header.SetProtocol(protocolName)
	requestCtx.Request.Header.SetConnectProtocol("")

	block, err := c.encodeRequestHeaders(&requestCtx.Request, wireOnlyFields{}, c.peerMaxHeaderListSize, false)
	encoded := err == nil
	if encoded {
		err = c.writePushPromise(parent.id, streamID, block)
	}
	if err != nil {
		c.protocolContext.ReleaseRequestCtx(requestCtx, nil)
		stream.request = nil
		stream.cancel(err)
		releaseServerStream(stream)
		// Past the HPACK encoder the block is owed to the peer.
		if encoded || errors.Is(err, errHeaderBlockEncode) {
			return &serverError{code: xhttp2.ErrCodeInternal, err: err}
		}
		return err
	}
	c.nextPushStreamID += 2
	c.activePushes++
	c.pushWork++
	stream.holdsPushWork = true
	c.streams[streamID] = stream
	c.startJob(stream, jobHandler)
	return nil
}

func (c *serverConn) writePushPromise(parentID, promisedID uint32, block []byte) error {
	// The payload also carries the 4-byte promised stream ID.
	firstLength := min(len(block), c.peerMaxFrameSize-4)
	if err := c.framer.WritePushPromise(xhttp2.PushPromiseParam{
		StreamID:      parentID,
		PromiseID:     promisedID,
		BlockFragment: block[:firstLength],
		EndHeaders:    firstLength == len(block),
	}); err != nil {
		return err
	}
	return writeContinuationFrames(c.framer, parentID, block[firstLength:], c.peerMaxFrameSize)
}
