package repository

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/wnarutou/gitrieve/internal/ui"
)

type nativeGitAttemptKey struct{}

// Only locally computed, safe fields belong here. Never log argv or stderr.
type nativeGitAttempt struct {
	phase                             string
	depth, shallowBoundaries, targets int
	batch                             int
	oidPrefix                         string
}

func (a nativeGitAttempt) bind(ctx context.Context) context.Context {
	return context.WithValue(ctx, nativeGitAttemptKey{}, a)
}

func nativeGitAttemptFor(ctx context.Context) nativeGitAttempt {
	a, _ := ctx.Value(nativeGitAttemptKey{}).(nativeGitAttempt)
	return a
}

type nativeGitDiagnostics struct {
	category   string
	curl, http int
	signals    []string
}

var (
	nativeGitRPCStatus  = regexp.MustCompile(`^error: rpc failed; (?:http ([1-5][0-9]{2})(?:\s|$))?(?:curl ([0-9]{1,3})(?:\s|$))?`)
	nativeGitHTTPStatus = regexp.MustCompile(`\b(?:the requested url returned error: |connect tunnel failed, response )([1-5][0-9]{2})\b`)
)

func classifyNativeGitStderr(stderr string) (d nativeGitDiagnostics) {
	var trustedFormat strings.Builder
	for _, line := range strings.Split(strings.ToLower(stderr), "\n") {
		// Sideband text prefixed with "remote:" is not a client diagnostic.
		if !strings.HasPrefix(line, "error: ") && !strings.HasPrefix(line, "fatal: ") && !strings.HasPrefix(line, "fetch-pack: ") {
			continue
		}
		if strings.HasPrefix(line, "fatal: unable to access '") {
			if _, detail, ok := strings.Cut(line, "': "); ok {
				line = detail
			} else {
				continue
			}
		}
		if fields := nativeGitRPCStatus.FindStringSubmatch(line); fields != nil {
			if fields[1] != "" {
				d.http, _ = strconv.Atoi(fields[1])
			}
			if fields[2] != "" {
				d.curl, _ = strconv.Atoi(fields[2])
			}
		}
		if fields := nativeGitHTTPStatus.FindStringSubmatch(line); fields != nil {
			d.http, _ = strconv.Atoi(fields[1])
		}
		trustedFormat.WriteString(line)
		trustedFormat.WriteByte('\n')
	}
	msg := trustedFormat.String()
	sideband := strings.Contains(msg, "unexpected disconnect while reading sideband packet")
	eof := strings.Contains(msg, "early eof") || strings.Contains(msg, "unexpected eof")
	indexPack := strings.Contains(msg, "invalid index-pack output") || strings.Contains(msg, "index-pack failed") ||
		strings.Contains(msg, "index-pack died")
	if sideband {
		d.signals = append(d.signals, "sideband-disconnect")
	}
	if eof {
		d.signals = append(d.signals, "git-eof")
	}
	if indexPack {
		d.signals = append(d.signals, "index-pack-failed")
	}
	switch {
	case d.curl == 5 || strings.Contains(msg, "could not resolve proxy"):
		d.category = "proxy-dns"
	case d.curl == 6 || strings.Contains(msg, "could not resolve host"):
		d.category = "host-dns"
	case d.curl == 7 || strings.Contains(msg, "failed to connect"):
		d.category = "connect"
	case d.curl == 16 || d.curl == 92 || strings.Contains(msg, "http/2 stream"):
		d.category = "http2"
	case d.curl == 18 || strings.Contains(msg, "transfer closed with outstanding read data"):
		d.category = "truncated-response"
	case strings.Contains(msg, "operation too slow"):
		d.category = "low-speed-timeout"
	case d.curl == 28 || strings.Contains(msg, "timed out") || strings.Contains(msg, "timeout"):
		d.category = "timeout"
	case d.curl == 35 || d.curl == 51 || d.curl == 60 || strings.Contains(msg, "ssl certificate problem") ||
		strings.Contains(msg, "ssl connect error") || strings.Contains(msg, "tls handshake"):
		d.category = "tls"
	case strings.Contains(msg, "connection reset") || strings.Contains(msg, "connection was reset"):
		d.category = "connection-reset"
	case d.http >= 400:
		d.category = "http-error"
	case d.curl == 52 || strings.Contains(msg, "empty reply from server"):
		d.category = "empty-response"
	case d.curl == 55 || d.curl == 56 || strings.Contains(msg, "recv failure") || strings.Contains(msg, "send failure"):
		d.category = "transfer-io"
	case sideband:
		d.category = "sideband-disconnect"
	case eof:
		d.category = "git-eof"
	case indexPack:
		d.category = "index-pack-failed"
	default:
		d.category = "unknown"
	}
	return d
}

func logNativeGitFailure(ctx context.Context, command string, elapsed time.Duration, exit int, stderr string) {
	a := nativeGitAttemptFor(ctx)
	if a.phase == "" {
		a.phase = "native-network"
	}
	d := classifyNativeGitStderr(stderr)
	if ctx.Err() == context.Canceled {
		d.category = "canceled"
	} else if ctx.Err() == context.DeadlineExceeded {
		d.category = "deadline-exceeded"
	}

	var fields strings.Builder
	if a.depth > 0 {
		fmt.Fprintf(&fields, " depth=%d", a.depth)
	}
	if a.phase == "initial-deepen" {
		fmt.Fprintf(&fields, " shallow_boundaries=%d pinned_targets=%d", a.shallowBoundaries, a.targets)
	}
	if a.batch > 0 {
		fmt.Fprintf(&fields, " batch=%d", a.batch)
	}
	if a.oidPrefix != "" {
		fmt.Fprintf(&fields, " oid_prefix=%s", a.oidPrefix)
	}
	if d.curl != 0 {
		fmt.Fprintf(&fields, " curl=%d", d.curl)
	}
	if d.http != 0 {
		fmt.Fprintf(&fields, " http=%d", d.http)
	}
	if len(d.signals) != 0 {
		fmt.Fprintf(&fields, " git_signals=%s", strings.Join(d.signals, ","))
	}
	ui.Printf("Git native request failed: phase=%s operation=%s elapsed=%s exit=%d category=%s%s",
		a.phase, command, elapsed.Round(time.Millisecond), exit, d.category, fields.String())
}
