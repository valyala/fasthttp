// Package bodybuffer lets fasthttpadaptor say how large the body of a response
// is going to be.
package bodybuffer

// Reserve makes room for size bytes in the body buffer of resp, which must be a
// *fasthttp.Response. The body it has stays.
//
// It is set by the fasthttp package.
var Reserve func(resp any, size int)
