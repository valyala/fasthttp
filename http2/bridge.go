package http2

import (
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/internal/protocol"
)

type (
	serverContext      = protocol.ServerConn[fasthttp.Server, fasthttp.RequestCtx]
	serverRegistration = protocol.Registration[serverContext, fasthttp.Request, fasthttp.RequestConfig]
	serverTable        = protocol.ServerHooks[fasthttp.Server, fasthttp.RequestCtx, fasthttp.Request, fasthttp.RequestConfig]
	protocolStream     = protocol.Stream
	requestTable       = protocol.RequestHooks[fasthttp.Request, fasthttp.RequestHeader]
	responseTable      = protocol.ResponseHooks[fasthttp.Response, fasthttp.ResponseHeader]
)

// fasthttp binds these tables before this package is initialized.
var (
	serverHooks   = protocol.Server.(serverTable)     //nolint:forcetypeassert
	requestHooks  = protocol.Request.(requestTable)   //nolint:forcetypeassert
	responseHooks = protocol.Response.(responseTable) //nolint:forcetypeassert
)
