// Package trailer lets fasthttpadaptor register response trailers without
// moving committed headers of the same name.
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
