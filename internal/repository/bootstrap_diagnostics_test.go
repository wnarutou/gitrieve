package repository

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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
