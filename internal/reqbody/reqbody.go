// Package reqbody lets fasthttpadaptor tell a request body that was received in
// full from one whose stream failed, which Request.Body can't report.
package reqbody

// Buffer is Request.Body for req, a *fasthttp.Request, which also returns the
// error that ended its body stream, if any. The body then holds the bytes
// received before a premature end of a fixed-length body, and is nil after
// any other error.
//
// It is set by the fasthttp package.
var Buffer func(req any) ([]byte, error)
