// Package httpdiag records safe, per-attempt HTTP diagnostics. It does not
// change request routing, timeouts, retry decisions, or response decoding.
package httpdiag

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/wnarutou/gitrieve/internal/ui"
)

type traceKey struct{}

type exchange struct {
	dns, connect, handshake, connected, written, firstByte time.Time
	writeFailed                                            bool
	connection, protocol                                   string
	status                                                 int
}

// Trace holds the latest HTTP exchange in a single application attempt. Hooks
// can run on transport goroutines; logging stays on the calling job goroutine.
type Trace struct {
	mu          sync.Mutex
	start       time.Time
	connections int
	last        exchange
}

func Start(ctx context.Context) (context.Context, *Trace) {
	t := &Trace{start: time.Now()}
	ctx = context.WithValue(ctx, traceKey{}, t)
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn: func(string) {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.connections++
			t.last = exchange{}
		},
		DNSStart:          func(httptrace.DNSStartInfo) { t.update(func(e *exchange) { e.dns = time.Now() }) },
		ConnectStart:      func(string, string) { t.update(func(e *exchange) { e.connect = time.Now() }) },
		TLSHandshakeStart: func() { t.update(func(e *exchange) { e.handshake = time.Now() }) },
		GotConn: func(info httptrace.GotConnInfo) {
			t.update(func(e *exchange) {
				e.connected = time.Now()
				e.connection = "new"
				if info.Reused {
					e.connection = "reused"
				}
				if conn, ok := info.Conn.(interface{ ConnectionState() tls.ConnectionState }); ok {
					e.protocol = safeProtocol(conn.ConnectionState().NegotiatedProtocol)
				}
			})
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			t.update(func(e *exchange) {
				e.written = time.Now()
				e.writeFailed = info.Err != nil
			})
		},
		GotFirstResponseByte: func() { t.update(func(e *exchange) { e.firstByte = time.Now() }) },
	}), t
}

func (t *Trace) update(fn func(*exchange)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	fn(&t.last)
}

func (t *Trace) ObserveResponse(resp *http.Response) {
	if resp == nil {
		return
	}
	t.update(func(e *exchange) {
		e.status = resp.StatusCode
		if protocol := safeProtocol(resp.Proto); protocol != "" {
			e.protocol = protocol
		}
	})
}

func (t *Trace) Status() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.last.status
}

func safeProtocol(protocol string) string {
	switch protocol {
	case "h2", "HTTP/2.0":
		return "h2"
	case "http/1.1", "HTTP/1.1":
		return "http/1.1"
	case "HTTP/1.0":
		return "http/1.0"
	default:
		return ""
	}
}

// ObserveTransport exposes response status to API clients that only return a
// decoded payload or an error. It forwards the request and response unchanged.
func ObserveTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return observingTransport{base}
}

type observingTransport struct{ base http.RoundTripper }

func (o observingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := o.base.RoundTrip(req)
	if t, ok := req.Context().Value(traceKey{}).(*Trace); ok {
		t.ObserveResponse(resp)
	}
	return resp, err
}

func (t *Trace) LogFailure(operation string, err error) {
	t.mu.Lock()
	e, connections := t.last, t.connections
	t.mu.Unlock()
	category := failureCategory(err, e.status)
	stage := e.stage(category)
	var timing strings.Builder
	for _, step := range []struct {
		name string
		at   time.Time
	}{
		{"dns_start", e.dns}, {"connect_start", e.connect}, {"tls_start", e.handshake},
		{"connection_ready", e.connected}, {"request_write_done", e.written}, {"first_byte", e.firstByte},
	} {
		if !step.at.IsZero() {
			fmt.Fprintf(&timing, " %s=%s", step.name, step.at.Sub(t.start).Round(time.Millisecond))
		}
	}
	ui.Printf("%s: stage=%s category=%s status=%d elapsed=%s connection=%s protocol=%s connection_attempts=%d%s",
		operation, stage, category, e.status, time.Since(t.start).Round(time.Millisecond),
		knownOrUnknown(e.connection), knownOrUnknown(e.protocol), connections, timing.String())
}

func knownOrUnknown(value string) string {
	if value == "" {
		return "unknown"
	}
	return value
}

func (e exchange) stage(category string) string {
	switch {
	case e.status >= 300:
		return "http-response"
	case e.status >= 200 && (category == "eof" || category == "unexpected-eof" || category == "connection-reset" || category == "timeout"):
		return "read-response-body"
	case e.status >= 200:
		return "process-response"
	case !e.firstByte.IsZero():
		// At least one byte arrived; complete HTTP headers were not observed.
		return "response-started"
	case e.writeFailed:
		return "write-request"
	case !e.written.IsZero():
		return "await-response-headers"
	case !e.connected.IsZero():
		return "write-request"
	case category == "proxy-connect":
		return "proxy-connect"
	case !e.handshake.IsZero():
		return "tls-handshake"
	case !e.connect.IsZero():
		return "connect"
	case !e.dns.IsZero():
		return "dns"
	default:
		return "before-http"
	}
}

// Never format err.Error(), peer addresses, URL/query strings or headers.
func failureCategory(err error, status int) string {
	var (
		dns       *net.DNSError
		op        *net.OpError
		netErr    net.Error
		tlsVerify *tls.CertificateVerificationError
		tlsRecord tls.RecordHeaderError
	)
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline-exceeded"
	case status >= 300:
		return "http-error"
	case errors.As(err, &op) && op.Op == "proxyconnect":
		return "proxy-connect"
	case errors.As(err, &dns):
		return "dns"
	case errors.As(err, &tlsVerify), errors.As(err, &tlsRecord):
		return "tls"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected-eof"
	case errors.Is(err, io.EOF):
		return "eof"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection-reset"
	case errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case op != nil && op.Op == "dial":
		return "connect"
	case op != nil:
		return "network-io"
	default:
		return "request-failed"
	}
}
