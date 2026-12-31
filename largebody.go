package fasthttp

import (
	"io"
	"math"
	"math/bits"
	"sync"
	"sync/atomic"
	"time"

	"github.com/valyala/bytebufferpool"
	"github.com/valyala/fasthttp/internal/bodybuffer"
)

const (
	// maxKeptBodySize is the largest body buffer that a server context keeps
	// from one request to the next, and that goes to the pools of ordinary
	// body buffers otherwise.
	maxKeptBodySize = 64 * 1024

	// unknownBodySize stands for the size of a body that isn't known before
	// it has been read or written.
	unknownBodySize = -1
)

// largeBodies holds the body buffers over maxKeptBodySize that nothing uses.
//
// A server context keeps its body buffers, so that ordinary requests take none
// from a pool. On a server with few connections the context also stays with one
// connection, which would then hold on to a buffer of the size of the largest
// body it has ever seen for as long as it is open. So every body that needs a
// large buffer takes one from here, and the server puts it back when the
// request is over. There are only as many as there are large bodies at a time.
var largeBodies = largeBodyPool{idleTime: 10 * time.Second}

// largeBodyPool is a pool of large buffers.
//
// It is no sync.Pool, since a miss is expensive here: a large buffer has to be
// allocated and cleared. A sync.Pool keeps an item where no P but the one that
// has put it back finds it, doesn't know the size of a buffer, and drops its
// items the faster the more garbage the program produces.
type largeBodyPool struct {
	mu sync.Mutex

	// free has the buffers by the largest power of two that fits into them.
	// The last one that was put back is the last of its size.
	free [bits.UintSize][]freeBody

	// last is the index in free of the buffer that was put back last.
	last int

	// idleTime is how long a buffer stays without being used, at least. It
	// may stay for up to twice as long.
	idleTime time.Duration
	trimming bool // A call of trim is scheduled.
}

type freeBody struct {
	b    *bytebufferpool.ByteBuffer
	idle bool // It hasn't been used since the last trim.
}

// get returns an empty buffer with room for size bytes, the smallest there is
// by powers of two. For unknownBodySize that is the one used last, as it likely
// has the right size and is in the CPU caches. It returns nil if there is none,
// and also if that buffer is over limit, as whoever asks couldn't put it back.
func (p *largeBodyPool) get(size, limit int) *bytebufferpool.ByteBuffer {
	p.mu.Lock()
	defer p.mu.Unlock()

	i := p.last
	if size != unknownBodySize {
		i = bits.Len(uint(size)) - 1 // #nosec G115
		// Buffers here may be smaller than size.
		if free := p.free[i]; len(free) == 0 || cap(free[len(free)-1].b.B) < size {
			i++
		}
	} else if len(p.free[i]) == 0 {
		i = 0
	}
	for ; i < len(p.free); i++ {
		last := len(p.free[i]) - 1
		if last < 0 {
			continue
		}
		b := p.free[i][last].b
		if cap(b.B) > limit {
			return nil
		}
		p.free[i][last] = freeBody{}
		p.free[i] = p.free[i][:last]
		return b
	}
	return nil
}

// put puts b back for others to use. Nothing may refer to its contents any
// more.
func (p *largeBodyPool) put(b *bytebufferpool.ByteBuffer) {
	b.Reset()

	p.mu.Lock()
	defer p.mu.Unlock()

	p.last = bits.Len(uint(cap(b.B))) - 1
	p.free[p.last] = append(p.free[p.last], freeBody{b: b})
	if !p.trimming {
		p.trimming = true
		time.AfterFunc(p.idleTime, p.trim)
	}
}

// trim drops idle buffers, and calls itself again as long as there are others.
func (p *largeBodyPool) trim() {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.trimming = p.dropIdle()
	if p.trimming {
		time.AfterFunc(p.idleTime, p.trim)
	}
}

// dropIdle drops the buffers that haven't been used since the last call, and
// reports whether there are others. It requires mu.
func (p *largeBodyPool) dropIdle() bool {
	left := false
	for i := range p.free {
		free := p.free[i]
		kept := free[:0]
		for _, f := range free {
			if !f.idle {
				kept = append(kept, freeBody{b: f.b, idle: true})
			}
		}
		clear(free[len(kept):])
		p.free[i] = kept
		left = left || len(kept) > 0
	}
	return left
}

func isLargeBody(b *bytebufferpool.ByteBuffer) bool {
	return b != nil && cap(b.B) > maxKeptBodySize
}

// requestBodyPoolLimit returns the size of the largest body buffer of a request
// that goes back into a pool, as set by SetBodySizePoolLimit.
func requestBodyPoolLimit() int {
	return bodyPoolLimit(&requestBodyPoolSizeLimit)
}

// responseBodyPoolLimit is requestBodyPoolLimit for a response.
func responseBodyPoolLimit() int {
	return bodyPoolLimit(&responseBodyPoolSizeLimit)
}

func bodyPoolLimit(limit *int64) int {
	if n := atomic.LoadInt64(limit); n >= 0 {
		return int(n)
	}
	return math.MaxInt
}

// putBodyBuffer puts b back into pool, or into largeBodies if it is a large
// one. It leaves a buffer over limit to the garbage collector.
func putBodyBuffer(pool *bytebufferpool.Pool, limit int, b *bytebufferpool.ByteBuffer) {
	switch {
	case cap(b.B) > limit:
	case isLargeBody(b):
		largeBodies.put(b)
	default:
		pool.Put(b)
	}
}

// bodyOwner is a Request or a Response.
type bodyOwner interface {
	bodyBuffer() *bytebufferpool.ByteBuffer
	reserveBody(size int) *bytebufferpool.ByteBuffer
}

// reserveBody returns the body buffer, whose contents stay, with room for a
// body of size bytes. It leaves it to append to make the room for a body that
// doesn't come near maxKeptBodySize, and for one over the limit of
// SetBodySizePoolLimit: nothing uses that buffer again, so it only has to be
// large enough.
//
// A request with KeepBodyBuffer set keeps its own buffer, however large.
func (req *Request) reserveBody(size int) *bytebufferpool.ByteBuffer {
	if size > maxKeptBodySize/2 && !req.KeepBodyBuffer && (req.body == nil || size > cap(req.body.B)) {
		switch limit := requestBodyPoolLimit(); {
		case size > limit:
		case size <= maxKeptBodySize:
			growKeptBody(req.bodyBuffer(), size, limit)
		default:
			req.moveBody(largeBodyBuffer(req.body, size, limit))
			req.largeBody = true
		}
	}
	return req.bodyBuffer()
}

// reserveBody is Request.reserveBody for a response.
func (resp *Response) reserveBody(size int) *bytebufferpool.ByteBuffer {
	if size > maxKeptBodySize/2 && !resp.KeepBodyBuffer && (resp.body == nil || size > cap(resp.body.B)) {
		switch limit := responseBodyPoolLimit(); {
		case size > limit:
		case size <= maxKeptBodySize:
			growKeptBody(resp.bodyBuffer(), size, limit)
		default:
			resp.moveBody(largeBodyBuffer(resp.body, size, limit))
			resp.largeBody = true
		}
	}
	return resp.bodyBuffer()
}

// growBody is reserveBody for a caller that needs the room at once, where
// append wouldn't make it later.
func growBody(o bodyOwner, size int) *bytebufferpool.ByteBuffer {
	b := o.reserveBody(size)
	if cap(b.B) < size {
		b.B = append(make([]byte, 0, size), b.B...)
	}
	return b
}

func init() { //nolint:gochecknoinits // fasthttpadaptor needs the hook
	bodybuffer.Reserve = func(resp any, size int) {
		growBody(resp.(*Response), size) //nolint:forcetypeassert
	}
}

// emptyBodyBuffer returns the body buffer for a new body of size bytes.
func (req *Request) emptyBodyBuffer(size int) *bytebufferpool.ByteBuffer {
	if req.body != nil {
		req.body.Reset()
	}
	return req.reserveBody(size)
}

// emptyBodyBuffer is Request.emptyBodyBuffer for a response.
func (resp *Response) emptyBodyBuffer(size int) *bytebufferpool.ByteBuffer {
	if resp.body != nil {
		resp.body.Reset()
	}
	return resp.reserveBody(size)
}

// expectBody empties the body buffer for a body that is said to have size bytes
// by its sender. That is no reason to allocate a large buffer, but if there is
// one in the pool the body doesn't have to move to it later.
func (req *Request) expectBody(size int) {
	if req.body != nil {
		req.body.Reset()
	}
	if size > maxKeptBodySize && !req.KeepBodyBuffer && (req.body == nil || size > cap(req.body.B)) {
		req.moveBody(largeBodies.get(size, requestBodyPoolLimit()))
	}
}

// expectBody is Request.expectBody for a response.
func (resp *Response) expectBody(size int) {
	if resp.body != nil {
		resp.body.Reset()
	}
	if size > maxKeptBodySize && !resp.KeepBodyBuffer && (resp.body == nil || size > cap(resp.body.B)) {
		resp.moveBody(largeBodies.get(size, responseBodyPoolLimit()))
	}
}

// growKeptBody makes room for size bytes in b if append could give it more than
// a context keeps or than limit, as b would be lost after the request then. It
// gets as much as both allow.
func growKeptBody(b *bytebufferpool.ByteBuffer, size, limit int) {
	if size <= cap(b.B) {
		return
	}
	// append takes the size as it is if that is over twice the capacity, and up
	// to a quarter and 192 bytes more otherwise. The allocator rounds it up to
	// 8 KiB.
	grown := size
	if size <= 2*cap(b.B) {
		grown += size/4 + 192
	}
	grown = (grown + 8<<10 - 1) &^ (8<<10 - 1)
	if grown > maxKeptBodySize || limit < maxKeptBodySize {
		b.B = append(make([]byte, 0, min(maxKeptBodySize, limit)), b.B...)
	}
}

// largeBodyBuffer returns a large buffer that has room for size bytes and no
// more than limit, to replace b.
func largeBodyBuffer(b *bytebufferpool.ByteBuffer, size, limit int) *bytebufferpool.ByteBuffer {
	if large := largeBodies.get(size, limit); large != nil {
		return large
	}
	if b != nil {
		// Bodies over 100 MB aren't rounded up to a power of two. Grow them by
		// a quarter at least, as append does.
		size = max(size, cap(b.B)+cap(b.B)/4)
	}
	return &bytebufferpool.ByteBuffer{B: make([]byte, 0, min(roundUpForSliceCap(size), limit))}
}

// moveBody moves the body to large, unless that is nil because the pool has no
// such buffer.
//
// The small buffer that the body leaves is set aside, for releaseLargeBody to
// bring back. If Body has returned a slice of it, it is left to the garbage
// collector instead, as append does with the array it replaces: whoever has that
// slice may have passed it on by the end of the request. So is a large buffer.
func (req *Request) moveBody(large *bytebufferpool.ByteBuffer) {
	if large != nil {
		moveBody(&req.body, &req.spareBody, large, req.bodyExposed)
		req.bodyExposed = false
	}
}

// moveBody is Request.moveBody for a response.
func (resp *Response) moveBody(large *bytebufferpool.ByteBuffer) {
	if large != nil {
		moveBody(&resp.body, &resp.spareBody, large, resp.bodyExposed.Load())
		resp.setBodyExposed(false)
	}
}

func moveBody(body, spare **bytebufferpool.ByteBuffer, large *bytebufferpool.ByteBuffer, exposed bool) {
	if b := *body; b != nil {
		large.B = append(large.B, b.B...)
		if !exposed && !isLargeBody(b) {
			*spare = b
		}
	}
	*body = large
}

// setBodyExposed sets bodyExposed only if that changes it, as few responses
// need the atomic store.
func (resp *Response) setBodyExposed(exposed bool) {
	if resp.bodyExposed.Load() != exposed {
		resp.bodyExposed.Store(exposed)
	}
}

// requestBodyAppender and responseBodyAppender append what is written to them
// to the body. Unlike the BodyWriter they don't change anything else.
type (
	requestBodyAppender  Request
	responseBodyAppender Response
)

func (a *requestBodyAppender) Write(p []byte) (int, error) {
	return appendBody((*Request)(a), p)
}

func (a *requestBodyAppender) ReadFrom(r io.Reader) (int64, error) {
	return appendBodyFrom((*Request)(a), r)
}

func (a *responseBodyAppender) Write(p []byte) (int, error) {
	return appendBody((*Response)(a), p)
}

func (a *responseBodyAppender) ReadFrom(r io.Reader) (int64, error) {
	return appendBodyFrom((*Response)(a), r)
}

func appendBody(o bodyOwner, p []byte) (int, error) {
	return o.reserveBody(len(o.bodyBuffer().B) + len(p)).Write(p)
}

// appendBodyFrom appends what it reads from r until io.EOF.
func appendBodyFrom(o bodyOwner, r io.Reader) (int64, error) {
	var total int64
	for {
		b := o.bodyBuffer()
		if len(b.B) == cap(b.B) {
			b = growBody(o, max(2*len(b.B), 512))
		}
		n, err := r.Read(b.B[len(b.B):cap(b.B)])
		b.B = b.B[:len(b.B)+n]
		total += int64(n)
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			return total, err
		}
	}
}

// swapsForLargeBody reports whether the caller of SwapBody is to get a large
// buffer for body, if there is one in the pool. b is the buffer of the message,
// and wasLarge whether that of its last body was large.
func swapsForLargeBody(b *bytebufferpool.ByteBuffer, body []byte, wasLarge bool) bool {
	if cap(body) == 0 {
		// The caller may fill the empty buffer, which would be a large one, had
		// the message kept that.
		return wasLarge && (b == nil || len(b.B) == 0)
	}
	// The caller trades the buffer that it has filled for the one to fill next
	// time. But after SwapBody(nil), which leaves b with none, it brings back
	// what it has got from there.
	return cap(body) > maxKeptBodySize && (b == nil || b.B != nil && !isLargeBody(b))
}

// holdsLargeBody reports whether releaseLargeBodies has a buffer to put back.
// It is there to be inlined: the server asks this after every request, and few
// of them have a large body.
func (ctx *RequestCtx) holdsLargeBody() bool {
	return isLargeBody(ctx.Request.body) || isLargeBody(ctx.Response.body)
}

// releaseLargeBodies puts the buffers of large bodies back into largeBodies,
// for the server to call once it is done with a request. Nothing may refer to
// the bodies of ctx any more.
func (ctx *RequestCtx) releaseLargeBodies() {
	releaseLargeBody(&ctx.Request.body, &ctx.Request.spareBody)
	releaseLargeBody(&ctx.Response.body, &ctx.Response.spareBody)
}

// releaseLargeBody puts *body back into largeBodies if it is a large one, and
// brings back the small buffer that it has replaced.
func releaseLargeBody(body, spare **bytebufferpool.ByteBuffer) {
	b := *body
	if isLargeBody(b) {
		largeBodies.put(b)
		b = nil
	}
	// SwapBody may have left a buffer without room.
	if b == nil || cap(b.B) == 0 {
		if b = *spare; b != nil {
			b.Reset()
		}
	}
	*body, *spare = b, nil
}

// restoreSpareBody brings back the small buffer in *spare if something else
// than releaseLargeBody has taken the large one.
func restoreSpareBody(body, spare **bytebufferpool.ByteBuffer) {
	if *body == nil && *spare != nil {
		*body, *spare = *spare, nil
		(*body).Reset()
	}
}

// acquireBody returns a buffer for replaceBody that a body of size bytes is
// going to be compressed into.
func (resp *Response) acquireBody(size int) *bytebufferpool.ByteBuffer {
	if size > maxKeptBodySize {
		if b := largeBodies.get(unknownBodySize, responseBodyPoolLimit()); b != nil {
			return b
		}
	}
	if b := resp.spareBody; b != nil {
		resp.spareBody = nil
		b.Reset()
		return b
	}
	return responseBodyPool.Get()
}

// replaceBody makes b, which acquireBody has returned, the body.
func (resp *Response) replaceBody(b *bytebufferpool.ByteBuffer) {
	if resp.body != nil {
		putBodyBuffer(&responseBodyPool, responseBodyPoolLimit(), resp.body)
	}
	resp.body = b
	resp.bodyRaw = nil
}
