package http2

import (
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/internal/protocol"
)

type (
	protocolStream = protocol.Stream
	requestTable   = protocol.RequestHooks[fasthttp.Request, fasthttp.RequestHeader]
	responseTable  = protocol.ResponseHooks[fasthttp.Response, fasthttp.ResponseHeader]
)

// fasthttp binds these tables before this package is initialized.
var (
	requestHooks  = protocol.Request.(requestTable)   //nolint:forcetypeassert
	responseHooks = protocol.Response.(responseTable) //nolint:forcetypeassert
)
