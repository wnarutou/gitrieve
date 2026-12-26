package github

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gh "github.com/google/go-github/v56/github"
	"github.com/stretchr/testify/require"
	"github.com/wnarutou/gitrieve/internal/config"
	"github.com/wnarutou/gitrieve/internal/githubapi/githubapitest"
	"github.com/wnarutou/gitrieve/internal/ui"
)

func TestAssetDownloadFollowsMovedRepositoryBeforeCDN(t *testing.T) {
	ctx, tokens := githubapitest.Context(t)
	const (
		oldAsset   = "/repos/old/repo/releases/assets/1"
		byRepoID   = "/repositories/123/releases/assets/1"
		newAsset   = "/repos/new/repo/releases/assets/1"
		cdnAsset   = "/repositories/456/releases/assets/1"
		binary     = "application/octet-stream"
		validator  = `"original"`
		rangeValue = "bytes=4-"
	)
	type hop struct{ path, accept, auth, encoding, byteRange, ifRange string }
	requests := make(chan hop, 8)
	githubapitest.Local(t, func(w http.ResponseWriter, r *http.Request) {
		request := hop{r.URL.Path, r.Header.Get("Accept"), r.Header.Get("Authorization"),
			r.Header.Get("Accept-Encoding"), r.Header.Get("Range"), r.Header.Get("If-Range")}
		requests <- request
		switch r.URL.Path {
		case oldAsset:
			http.Redirect(w, r, byRepoID, http.StatusMovedPermanently)
		case byRepoID, newAsset:
			if request.accept != binary || request.auth != "Bearer "+tokens[0] {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"id":1}`)
				return
			}
			if r.URL.Path == byRepoID {
				http.Redirect(w, r, "https://api.github.com"+newAsset, http.StatusMovedPermanently)
			} else {
				// Same API-shaped path, but on a different origin.
				http.Redirect(w, r, "https://cdn.example"+cdnAsset, http.StatusFound)
			}
		case cdnAsset:
			w.Header().Set("Content-Range", "bytes 4-9/10")
			w.Header().Set("ETag", validator)
			w.WriteHeader(http.StatusPartialContent)
			fmt.Fprint(w, "456789")
		default:
			http.NotFound(w, r)
		}
	})
	client, err := NewWithContext(ctx)
	require.NoError(t, err)
	resp, err := client.openAsset(ctx, "old", "repo", 1, 4, validator)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusPartialContent, resp.StatusCode, "asset download must not return JSON metadata")
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "456789", string(body))

	var got []hop
	for len(requests) > 0 {
		got = append(got, <-requests)
	}
	auth := "Bearer " + tokens[0]
	require.Equal(t, []hop{
		{oldAsset, binary, auth, "identity", rangeValue, validator},
		{byRepoID, binary, auth, "identity", rangeValue, validator},
		{newAsset, binary, auth, "identity", rangeValue, validator},
		{cdnAsset, "*/*", "", "identity", rangeValue, validator},
	}, got)
}

func TestAssetDownloadStopsAPIRedirectLoop(t *testing.T) {
	ctx, _ := githubapitest.Context(t)
	var requests atomic.Int32
	githubapitest.Local(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Redirect(w, r, "/repositories/123/releases/assets/1", http.StatusMovedPermanently)
	})
	client, err := NewWithContext(ctx)
	require.NoError(t, err)
	_, err = client.DownloadAsset(ctx, "old", "repo", 1)
	require.ErrorContains(t, err, "too many release asset API redirects")
	require.EqualValues(t, 10, requests.Load())
}

func TestAssetDownloadLogsCDNRedirectFailureWithoutSignedURL(t *testing.T) {
	ctx, tokens := githubapitest.Context(t)
	const signedURL = "https://cdn.example/body?sig=private-signature"
	githubapitest.Local(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, signedURL, http.StatusFound)
	})
	sink := &accountLogSink{}
	ui.SetSink(sink)
	defer ui.SetSink(nil)
	defer ui.Bind("release-download", t.Name())()
	client, err := NewWithContext(ctx)
	require.NoError(t, err)

	_, err = client.openAsset(ctx, "old", "repo", 1, 4, `"private-validator"`)
	require.ErrorContains(t, err, "CDN connection or redirect failed")
	require.NotContains(t, err.Error(), "private-signature")
	log := strings.Join(sink.messages, "\n")
	require.Contains(t, log, "phase=api-request range_start=4 status=302")
	require.Contains(t, log, "phase=cdn-request range_start=4 status=0")
	require.Contains(t, log, "category=redirect-limit")
	require.Contains(t, log, "elapsed=")
	for _, secret := range []string{signedURL, "private-signature", "private-validator", tokens[0], tokens[1]} {
		require.NotContains(t, log, secret)
	}
}

func TestAssetDownloadLogsTruncatedAndResumedBodyProgress(t *testing.T) {
	ctx, _ := githubapitest.Context(t)
	ctx = config.WithExecutionSnapshot(ctx, config.NewExecutionSnapshot(&config.Config{
		RetryBaseDelay: time.Millisecond,
	}))
	githubapitest.Local(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/body" {
			http.Redirect(w, r, "https://cdn.example/body", http.StatusFound)
			return
		}
		w.Header().Set("ETag", `"original"`)
		if r.Header.Get("Range") == "bytes=4-" {
			w.Header().Set("Content-Range", "bytes 4-9/10")
			w.WriteHeader(http.StatusPartialContent)
			fmt.Fprint(w, "456789")
			return
		}
		w.Header().Set("Content-Length", "10")
		fmt.Fprint(w, "0123")
	})
	sink := &accountLogSink{}
	ui.SetSink(sink)
	defer ui.SetSink(nil)
	defer ui.Bind("release-download", t.Name())()
	client, err := NewWithContext(ctx)
	require.NoError(t, err)
	dst, err := os.CreateTemp(t.TempDir(), "asset-*")
	require.NoError(t, err)
	defer dst.Close()

	require.NoError(t, client.DownloadAssetTo(ctx, "old", "repo", 1, 10, dst))
	log := strings.Join(sink.messages, "\n")
	require.Contains(t, log, "phase=cdn-body range_start=0 status=200 bytes_written=4 new_bytes=4")
	require.Contains(t, log, "category=truncated-response")
	require.Contains(t, log, "phase=cdn-body range_start=4 status=206 bytes_written=6 new_bytes=6")
}

func TestAssetCDN503PreservesRetryAfterWithoutSignedURL(t *testing.T) {
	ctx, _ := githubapitest.Context(t)
	githubapitest.Local(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/body" {
			http.Redirect(w, r, "https://cdn.example/body?sig=private-signature", http.StatusFound)
			return
		}
		w.Header().Set("Retry-After", "15")
		http.Error(w, "private-response-body", http.StatusServiceUnavailable)
	})
	client, err := NewWithContext(ctx)
	require.NoError(t, err)

	_, err = client.openAsset(ctx, "old", "repo", 1, 0, "")
	var apiErr *gh.ErrorResponse
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, 503, apiErr.Response.StatusCode)
	require.Equal(t, "15", apiErr.Response.Header.Get("Retry-After"))
	require.NotContains(t, err.Error(), "private-signature")
	require.NotContains(t, err.Error(), "private-response-body")
}
