// Package trailer lets fasthttpadaptor register response trailers without
// moving committed headers of the same name, and the trailers a client sent
// without mistaking them for the application's.
package trailer

// Index is shared by consecutive registrations on one response. Start with
// a nil index and discard it before changing the trailer list any other way.
type Index map[string]struct{}

// Register validates one trailer name and registers it on h, a
// *fasthttp.ResponseHeader. A nil *fasthttp.ResponseHeader only validates.
// It returns the updated index and whether the name was allowed.
//
// It is set by the fasthttp package.
var Register func(h any, name string, index Index) (Index, bool)

// Receive sets a trailer the peer sent on h, a *fasthttp.RequestHeader, with
// the values joined, or none yet. Unlike after AddTrailer, a value the
// application sets under that name is a header. With announce it announces the
// name, without it only updates the value of one that still is announced.
//
// It reports whether the trailer was accepted: not if the name is forbidden,
// or if the application has set a value under it, which drops the peer's.
//
// It is set by the fasthttp package.
var Receive func(h any, name string, values []string, announce bool) bool
