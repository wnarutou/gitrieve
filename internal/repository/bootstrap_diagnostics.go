package repository

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/wnarutou/gitrieve/internal/ui"
)

type nativeGitAttemptKey struct{}

// Only locally computed, safe fields belong here. Never log argv or raw stderr.
type nativeGitAttempt struct {
	phase                             string
	depth, shallowBoundaries, targets int
	batch, number                     int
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

	nativeGitURL         = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s'"<>]+`)
	nativeGitUserInfo    = regexp.MustCompile(`\S+@\S+`)
	nativeGitQuotedValue = regexp.MustCompile(`(^|[[:space:](=])(?:'[^']*'|"(?:[^"\\]|\\.)*")`)
	nativeGitPath        = regexp.MustCompile(`(?i)(^|[[:space:](=])(?:[a-z]:[\\/]|\.{1,2}[\\/]|[\\/]|(?:refs|objects|\.git)[\\/])\S+`)
	nativeGitHost        = regexp.MustCompile(`(?i)(could not resolve (?:proxy|host):\s*|failed to connect to\s+|connected to\s+)\S+`)
	nativeGitOID         = regexp.MustCompile(`(?i)\b(?:[a-f0-9]{64}|[a-f0-9]{40})\b`)
	nativeGitToken       = regexp.MustCompile(`(?i)\b(?:gh[pousr]_|github_pat_)[a-z0-9_]+`)
	nativeGitSecretField = regexp.MustCompile(`(?i)\b(?:authorization|proxy-authorization|set-cookie|cookie|extraheader|password|passwd|(?:access[_-]?)?token|secret|api[_-]?key)['"]?\s*[:=]`)
)

func classifyNativeGitStderr(stderr string) (d nativeGitDiagnostics) {
	var trustedFormat strings.Builder
	pinnedObjectUnavailable := false
	for _, line := range strings.Split(strings.ToLower(stderr), "\n") {
		// Sideband text prefixed with "remote:" is not a client diagnostic.
		if !strings.HasPrefix(line, "error: ") && !strings.HasPrefix(line, "fatal: ") && !strings.HasPrefix(line, "fetch-pack: ") {
			continue
		}
		if detail, ok := strings.CutPrefix(line, "fatal: remote error: "); ok {
			// A server error printed by Git is not evidence that e.g. the
			// local disk is full. Recognize only the expected fetch rejection.
			pinnedObjectUnavailable = pinnedObjectUnavailable || strings.HasPrefix(detail, "upload-pack: not our ref ")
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
	case strings.Contains(msg, "no space left on device") || strings.Contains(msg, "not enough space on the disk"):
		d.category = "disk-full"
	case strings.Contains(msg, "disk quota exceeded"):
		d.category = "disk-quota"
	case strings.Contains(msg, "cannot lock ref") || strings.Contains(msg, "unable to create") && strings.Contains(msg, ".lock"):
		d.category = "local-lock"
	case pinnedObjectUnavailable || strings.Contains(msg, "request for unadvertised object") || strings.Contains(msg, "upload-pack: not our ref"):
		d.category = "pinned-object-unavailable"
	case d.curl == 5 || strings.Contains(msg, "could not resolve proxy"):
		d.category = "proxy-dns"
	case d.http == 407 || strings.Contains(msg, "connect tunnel failed") || strings.Contains(msg, "proxy connect aborted"):
		d.category = "proxy-connect"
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

// Keep a small, single-record preview of local diagnostics, not remote
// sideband, protocol payloads, headers, or the full captured stderr.
func redactedNativeGitStderrTail(stderr string, secrets []string) string {
	const maxLines, maxLineBytes = 5, 240
	var replacements []string
	for _, secret := range secrets {
		if secret != "" {
			replacements = append(replacements, secret, "[redacted]")
		}
	}
	if len(replacements) != 0 {
		stderr = strings.NewReplacer(replacements...).Replace(stderr)
	}
	var tail []string
	for _, raw := range slices.Backward(strings.Split(stderr, "\n")) {
		line := strings.TrimSuffix(raw, "\r")
		prefix, detail, ok := strings.Cut(line, ": ")
		switch prefix {
		case "fatal", "error", "fetch-pack", "warning":
		default:
			continue
		}
		if !ok || detail == "" || !utf8.ValidString(line) || strings.ContainsFunc(line, unsafeGitDiagnosticRune) {
			continue
		}
		lowerDetail := strings.ToLower(detail)
		for _, label := range []string{"remote error:", "protocol error:"} {
			if strings.Contains(lowerDetail, label) {
				detail = label + " [redacted]"
				break
			}
		}
		detail = nativeGitURL.ReplaceAllString(detail, "[redacted URL]")
		if nativeGitSecretField.MatchString(detail) {
			// A header or credential field can have several unquoted values.
			continue
		}
		detail = nativeGitQuotedValue.ReplaceAllString(detail, "${1}[redacted value]")
		detail = nativeGitUserInfo.ReplaceAllString(detail, "[redacted address]")
		detail = nativeGitPath.ReplaceAllString(detail, "${1}[redacted path]")
		detail = nativeGitHost.ReplaceAllString(detail, "${1}[redacted host]")
		detail = nativeGitOID.ReplaceAllString(detail, "[redacted oid]")
		detail = nativeGitToken.ReplaceAllString(detail, "[redacted token]")
		line = prefix + ": " + detail
		if len(line) > maxLineBytes {
			cut := maxLineBytes
			for !utf8.RuneStart(line[cut]) {
				cut--
			}
			line = line[:cut] + "..."
		}
		tail = append(tail, line)
		if len(tail) == maxLines {
			break
		}
	}
	slices.Reverse(tail)
	return strings.Join(tail, "\n")
}

func unsafeGitDiagnosticRune(r rune) bool {
	return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
}

func logNativeGitFailure(ctx context.Context, command string, elapsed time.Duration, exit int, stderr string, secrets ...string) {
	a := nativeGitAttemptFor(ctx)
	if a.phase == "" {
		a.phase = "native-network"
	}
	d := classifyNativeGitStderr(stderr)
	if ctx.Err() == context.Canceled {
		d.category = "canceled"
	} else if ctx.Err() == context.DeadlineExceeded {
		d.category = "deadline-exceeded"
	} else if exit < 0 && stderr == "" {
		d.category = "process-no-exit-status"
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
	if a.number > 0 {
		fmt.Fprintf(&fields, " attempt=%d", a.number)
	}
	fmt.Fprintf(&fields, " captured_stderr_bytes=%d", len(stderr))
	if a.phase == "initial-deepen" && stderr != "" {
		tail := redactedNativeGitStderrTail(stderr, secrets)
		if tail == "" {
			tail = "[no safe local diagnostics]"
		}
		fmt.Fprintf(&fields, " stderr_tail=%q", tail)
	}
	ui.Printf("Git native request failed: phase=%s operation=%s elapsed=%s exit=%d category=%s%s",
		a.phase, command, elapsed.Round(time.Millisecond), exit, d.category, fields.String())
}
