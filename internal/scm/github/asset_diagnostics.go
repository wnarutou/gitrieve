package github

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/wnarutou/gitrieve/internal/ui"
)

func logAssetRequest(id int64, phase string, offset int64, status int, started time.Time, category string) {
	ui.Printf("Release asset %d: phase=%s range_start=%d status=%d elapsed=%s category=%s",
		id, phase, offset, status, time.Since(started).Round(time.Millisecond), category)
}

// Use only fixed labels. Transport errors may contain signed URLs (including
// nested redirects), proxy details, or raw data from the peer.
func assetFailureCategory(err error) string {
	var (
		dns       *net.DNSError
		conn      *net.OpError
		network   net.Error
		tlsVerify *tls.CertificateVerificationError
		tlsRecord tls.RecordHeaderError
		request   *url.Error
	)
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, errAssetAPIRedirectLimit), errors.Is(err, errAssetCDNRedirectLimit):
		return "redirect-limit"
	case errors.Is(err, errInvalidAssetRedirect):
		return "invalid-redirect"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline-exceeded"
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		return "truncated-response"
	case errors.As(err, &conn) && conn.Op == "proxyconnect":
		return "proxy-connect"
	case errors.As(err, &dns):
		return "dns"
	case errors.As(err, &tlsVerify), errors.As(err, &tlsRecord):
		return "tls"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection-reset"
	case errors.As(err, &network) && network.Timeout():
		return "timeout"
	case errors.As(err, &request) && strings.HasPrefix(request.Err.Error(), "failed to parse Location header "):
		// net/http reports malformed CDN Location headers as untyped errors.
		return "invalid-redirect"
	case conn != nil && conn.Op == "dial":
		return "connect"
	case conn != nil:
		return "network-io"
	default:
		return "request-failed"
	}
}
