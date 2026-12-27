package repository

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBatchedCloneLogsSafeNativeGitDiscoveryFailure(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("native Git is required for batched clone diagnostics")
	}
	const privatePath = "/private-diagnostic-repo"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "remote-only-secret", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	sink := captureSyncLogs(t)

	err := bootstrapClone(context.Background(), filepath.Join(t.TempDir(), "code"),
		server.URL+privatePath, 1, &gitAccounts{tokens: []string{""}})
	require.ErrorContains(t, err, "discover default branch for batched clone")
	require.NotContains(t, err.Error(), privatePath)
	require.NotContains(t, err.Error(), "remote-only-secret")
	log := strings.Join(sink.snapshot(), "\n")
	for _, field := range []string{
		"phase=initial-discovery", "operation=ls-remote", "elapsed=", "exit=", "http=503", "category=http-error",
	} {
		require.Contains(t, log, field)
	}
	require.NotContains(t, log, server.URL)
	require.NotContains(t, log, privatePath)
	require.NotContains(t, log, "remote-only-secret")
}

func TestInitialHydrationLogsOnlyShortOIDOnNativeFailure(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("native Git is required for object fetch diagnostics")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	sink := captureSyncLogs(t)
	ctx := context.Background()
	dir := t.TempDir()
	_, err := runBootstrapGit(ctx, dir, nil, "init", "--template=")
	require.NoError(t, err)

	const oid = "abc123def4560000000000000000000000000000"
	run := nativeGitRunner(&gitAccounts{tokens: []string{""}}, "initial clone batch")
	err = hydrateBootstrapObjects(ctx, dir, server.URL, func(ctx context.Context, dir string, args ...string) (string, error) {
		// Supply the incomplete traversal; run the actual native fetch.
		if args[0] == "rev-list" {
			return "?" + oid + "\n", nil
		}
		return run(ctx, dir, args...)
	})
	require.ErrorContains(t, err, "fetch initial clone objects")
	log := strings.Join(sink.snapshot(), "\n")
	require.Contains(t, log, "phase=initial-objects operation=fetch")
	require.Contains(t, log, "batch=1 oid_prefix=abc123def456 http=503")
	require.NotContains(t, log, oid)
}

func TestInitialDeepenLogsRedactedNativeStderr(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("native Git is required for deepen diagnostics")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "private-remote-body", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	sink := captureSyncLogs(t)
	dir := t.TempDir()
	_, err := runBootstrapGit(context.Background(), dir, nil, "init", "--template=")
	require.NoError(t, err)

	attempt := nativeGitAttempt{phase: "initial-deepen", depth: 50, shallowBoundaries: 186, targets: 3120}
	_, err = runBootstrapGit(attempt.bind(context.Background()), dir, nil,
		"fetch", "--deepen=50", "--", server.URL+"/private-repository?key=private-query")
	require.Error(t, err)
	log := strings.Join(sink.snapshot(), "\n")
	require.Contains(t, log, "depth=50 shallow_boundaries=186 pinned_targets=3120")
	require.Contains(t, log, "stderr_tail=")
	require.Contains(t, log, "The requested URL returned error: 503")
	for _, secret := range []string{server.URL, "private-repository", "private-query", "private-remote-body"} {
		require.NotContains(t, log, secret)
		require.NotContains(t, err.Error(), secret)
	}
}

func TestInitialDeepenStderrKeepsLocalDiagnosticAndDropsSensitiveDetails(t *testing.T) {
	sink := captureSyncLogs(t)
	attempt := nativeGitAttempt{phase: "initial-deepen"}
	stderr := "remote: secret sent in sideband\r\n" +
		"fatal: remote error: arbitrary server secret\r\n" +
		"error: fake diagnostic\x1b[31m with a terminal control\r\n" +
		"error: Authorization: Basic opaque-header-value\r\n" +
		"error: Proxy-Authorization: Digest username=\"private-user\", response=\"private-digest\"\r\n" +
		"error: pack write failed at '/srv/private/cache/.git/objects/tmp' for " +
		"https://private-user:private-password@private-proxy.test/repo?token=private-query\r\n" +
		"fatal: could not read loose object 0123456789abcdef0123456789abcdef01234567 at C:\\private-cache\\index.lock\r\n" +
		"error: rejected ghp_samplePrivateToken or customPrivateCredential or encodedPrivateCredential in config\r\n" +
		"fatal: disk quota exceeded\r\n"
	logNativeGitFailure(attempt.bind(context.Background()), "fetch", time.Second, 128, stderr, "customPrivateCredential", "encodedPrivateCredential")
	log := strings.Join(sink.snapshot(), "\n")
	require.Contains(t, log, "category=disk-quota")
	require.Contains(t, log, "stderr_tail=")
	require.Contains(t, log, "pack write failed")
	require.Contains(t, log, "could not read loose object")
	require.Contains(t, log, "disk quota exceeded")
	require.Len(t, sink.snapshot(), 1, "stderr must remain inside a single structured log record")
	for _, secret := range []string{
		"secret sent in sideband", "arbitrary server secret", "fake diagnostic", "\x1b",
		"opaque-header-value", "private-digest", "/srv/private", "private-user", "private-password", "private-proxy.test",
		"private-query", "0123456789abcdef0123456789abcdef01234567", "private-cache", "ghp_samplePrivateToken",
		"customPrivateCredential", "encodedPrivateCredential",
	} {
		require.NotContains(t, log, secret)
	}
}

func TestInitialDeepenStderrLogsBoundedTail(t *testing.T) {
	sink := captureSyncLogs(t)
	attempt := nativeGitAttempt{phase: "initial-deepen"}
	stderr := "error: old diagnostic\n" + strings.Repeat("error: "+strings.Repeat("x", 400)+"\n", 12) +
		"fatal: disk quota exceeded\n"
	logNativeGitFailure(attempt.bind(context.Background()), "fetch", time.Second, 128, stderr)
	log := strings.Join(sink.snapshot(), "\n")
	require.Contains(t, log, "stderr_tail=")
	require.Contains(t, log, "disk quota exceeded")
	require.NotContains(t, log, "old diagnostic")
	require.Less(t, len(log), 1600)
}

func TestClassifyNativeGitStderr(t *testing.T) {
	for _, tt := range []struct {
		name     string
		stderr   string
		category string
		curl     int
		http     int
		signals  string
	}{
		{"truncated pack", "error: RPC failed; curl 18 transfer closed with outstanding read data remaining\r\n" +
			"fetch-pack: unexpected disconnect while reading sideband packet\nfatal: early EOF\nfatal: fetch-pack: invalid index-pack output\n",
			"truncated-response", 18, 0, "sideband-disconnect,git-eof,index-pack-failed"},
		{"http2 stream", "error: RPC failed; curl 92 HTTP/2 stream 7 was not closed cleanly: CANCEL (err 8)\n",
			"http2", 92, 0, ""},
		{"http status in rpc", "error: RPC failed; HTTP 429 curl 22 The requested URL returned error: 429\n",
			"http-error", 22, 429, ""},
		{"http status without curl code", "fatal: unable to access 'https://secret.test/': The requested URL returned error: 503\n",
			"http-error", 0, 503, ""},
		{"slow transfer", "error: RPC failed; curl 28 Operation too slow. Less than 1 bytes/sec transferred the last 300 seconds\n",
			"low-speed-timeout", 28, 0, ""},
		{"timeout", "error: RPC failed; curl 28 Operation timed out after 300000 milliseconds\n",
			"timeout", 28, 0, ""},
		{"proxy dns", "fatal: unable to access 'https://secret.test/': Could not resolve proxy: private-proxy\n",
			"proxy-dns", 0, 0, ""},
		{"tls certificate", "error: RPC failed; curl 60 SSL certificate problem: unable to get local issuer certificate\n",
			"tls", 60, 0, ""},
		{"connection reset", "error: RPC failed; curl 56 Recv failure: Connection was reset\n",
			"connection-reset", 56, 0, ""},
		{"git-only EOF", "fatal: early EOF\n", "git-eof", 0, 0, "git-eof"},
		{"git-only pack failure", "error: index-pack died\n", "index-pack-failed", 0, 0, "index-pack-failed"},
		{"ignore remote text", "remote: error: RPC failed; HTTP 429 curl 22 early EOF\nfatal: cannot read the remote\n",
			"unknown", 0, 0, ""},
		{"remote disk error is not local", "fatal: remote error: no space left on device\n",
			"unknown", 0, 0, ""},
		{"disk full with pack fallout", "fatal: unable to write pack file: No space left on device\nfatal: fetch-pack: invalid index-pack output\n",
			"disk-full", 0, 0, "index-pack-failed"},
		{"local shallow lock", "fatal: Unable to create 'C:/private/.git/shallow.lock': File exists.\n",
			"local-lock", 0, 0, ""},
		{"pinned object", "fatal: remote error: upload-pack: not our ref 0123456789abcdef0123456789abcdef01234567\n",
			"pinned-object-unavailable", 0, 0, ""},
		{"proxy tunnel", "fatal: unable to access 'https://secret.test/': CONNECT tunnel failed, response 407\n",
			"proxy-connect", 0, 407, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyNativeGitStderr(tt.stderr)
			require.Equal(t, tt.category, got.category)
			require.Equal(t, tt.curl, got.curl)
			require.Equal(t, tt.http, got.http)
			require.Equal(t, tt.signals, strings.Join(got.signals, ","))
		})
	}
}
