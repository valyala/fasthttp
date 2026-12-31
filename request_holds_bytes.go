package fasthttp

import (
	"slices"
	"unsafe"
)

// HoldsBytes reports whether b is in storage that belongs to the request and
// is used again for the next one: a part of its header, URI, arguments or
// body, as their getters return it, whether or not the request still has what
// was there. Such a b must be copied to outlive the request. The bytes of b
// aren't read, so another goroutine may be writing them.
//
// Of a body set with SetBodyRaw only the body itself counts, and not what the
// slice has room for behind it.
func (req *Request) HoldsBytes(b []byte) bool {
	if cap(b) == 0 {
		return false
	}
	if req.body != nil && holds(req.body.B, b) {
		return true
	}
	if s := req.serverStream; s != nil && s.body != nil && holds(s.body.B, b) {
		return true
	}
	u, h := &req.uri, &req.Header
	for _, buf := range [...][]byte{
		slices.Clip(req.bodyRaw), req.postArgs.buf, u.queryArgs.buf,
		u.pathOriginal, u.scheme, u.path, u.queryString, u.hash, u.host, u.fullURI, u.requestURI,
		u.username, u.password, u.hostRaw, u.hostParsed,
		h.method, h.requestURI, h.host, h.userAgent, h.rawHeaders,
		h.bufK, h.bufV, h.contentLengthBytes, h.contentType, h.protocol, h.ConnectProtocol(),
	} {
		if holds(buf, b) {
			return true
		}
	}
	// What was removed from these is kept behind their length for reuse.
	for _, args := range [...][]argsKV{h.h, h.trailerH, h.cookies, req.postArgs.args, u.queryArgs.args} {
		args = args[:cap(args)]
		for i := range args {
			if holds(args[i].value, b) || holds(args[i].key, b) {
				return true
			}
		}
	}
	for _, name := range h.trailer[:cap(h.trailer)] {
		if holds(name, b) {
			return true
		}
	}
	return false
}

// holds reports whether b is in the array of buf, up to buf's capacity.
func holds(buf, b []byte) bool {
	start := uintptr(unsafe.Pointer(unsafe.SliceData(buf)))
	at := uintptr(unsafe.Pointer(unsafe.SliceData(b)))
	return at >= start && at-start < uintptr(cap(buf)) && uintptr(len(b)) <= uintptr(cap(buf))-(at-start)
}
