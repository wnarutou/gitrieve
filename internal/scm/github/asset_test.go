package github

import (
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wnarutou/gitrieve/internal/githubapi/githubapitest"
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
