package http2

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"net"

	"github.com/valyala/fasthttp"
	xhttp2 "golang.org/x/net/http2"
)

var upgradeResponse = []byte("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n")

// maxUpgradeSettingsBytes bounds the decoded HTTP2-Settings payload.
const maxUpgradeSettingsBytes = 64 * 6

// headerHTTP2Settings is the h2c Upgrade's SETTINGS payload field.
const headerHTTP2Settings = "HTTP2-Settings"

type serverUpgrade struct {
	request  *fasthttp.Request
	settings []xhttp2.Setting
	config   fasthttp.RequestConfig
}

// UpgradeConn serves an h2c Upgrade (RFC 7540, Section 3.2). A malformed
// HTTP2-Settings header declines the upgrade and the request is served as
// HTTP/1. So does a body larger than the connection may buffer for its
// requests, which the request would bring along as stream 1.
func (h *serverHandler) UpgradeConn(
	ctx *fasthttp.ProtocolServerContext,
	c net.Conn,
	upgraded *fasthttp.Request,
	config fasthttp.RequestConfig,
) (bool, error) {
	settings, ok := upgradeSettings(upgraded)
	if !ok || len(upgraded.Body()) > int(h.config.maxBufferedRequestBody) {
		return false, nil
	}
	conn := newServerConn(ctx, c, &h.config)
	return true, conn.serve(&serverUpgrade{request: upgraded, settings: settings, config: config})
}

func upgradeSettings(request *fasthttp.Request) ([]xhttp2.Setting, bool) {
	if !headerValueHasToken(request.Header.Peek(fasthttp.HeaderConnection), headerHTTP2Settings) {
		return nil, false
	}
	values := request.Header.PeekAll(headerHTTP2Settings)
	if len(values) != 1 {
		return nil, false
	}
	payload := make([]byte, base64.RawURLEncoding.DecodedLen(len(values[0])))
	n, err := base64.RawURLEncoding.Decode(payload, values[0])
	if err != nil || n%6 != 0 || n > maxUpgradeSettingsBytes {
		return nil, false
	}
	settings := make([]xhttp2.Setting, 0, n/6)
	for i := 0; i < n; i += 6 {
		setting := xhttp2.Setting{
			ID:  xhttp2.SettingID(binary.BigEndian.Uint16(payload[i:])),
			Val: binary.BigEndian.Uint32(payload[i+2:]),
		}
		// An invalid value would fail the connection right after the 101.
		if validateSettingValue(setting) != nil {
			return nil, false
		}
		settings = append(settings, setting)
	}
	return settings, true
}

func headerValueHasToken(value []byte, token string) bool {
	for len(value) != 0 {
		part := value
		if comma := bytes.IndexByte(value, ','); comma >= 0 {
			part = value[:comma]
			value = value[comma+1:]
		} else {
			value = nil
		}
		if bytes.EqualFold(bytes.TrimSpace(part), []byte(token)) {
			return true
		}
	}
	return false
}

func (c *serverConn) bootstrapUpgradedStream(request *fasthttp.Request, config fasthttp.RequestConfig) {
	stream := newServerStream(c, 1)
	stream.priority = priority{urgency: defaultUrgency}
	stream.remoteClosed = true
	c.applyRequestConfig(stream, &config, false)
	requestCtx := c.protocolContext.AcquireRequestCtx(c.conn, stream)
	stream.request = requestCtx
	request.CopyTo(&requestCtx.Request)
	// The stream holds its body like one buffered from DATA frames. The
	// original outlives the connection's streams and has no use for its
	// own: its buffer goes, not just what was in it.
	stream.bufferedBytes = int64(len(requestCtx.Request.Body()))
	c.bufferedRequestBytes += stream.bufferedBytes
	request.ReleaseBody(0)
	requestCtx.Request.Header.SetProtocol(protocolName)
	requestCtx.Request.Header.Del(fasthttp.HeaderConnection)
	requestCtx.Request.Header.Del(fasthttp.HeaderUpgrade)
	requestCtx.Request.Header.Del(headerHTTP2Settings)
	c.streams[1] = stream
	c.openStreams++
	c.lastClientStreamID = 1
	c.lastProcessedID = 1
	c.startJob(stream, jobHandler)
}

var _ fasthttp.ProtocolUpgrader = (*serverHandler)(nil)
