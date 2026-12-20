package release

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wnarutou/gitrieve/internal/config"
	"github.com/wnarutou/gitrieve/internal/githubapi/githubapitest"
	"github.com/wnarutou/gitrieve/internal/typedef"
)

func TestDownloadAllAssetsResumesTruncatedRedirectedBody(t *testing.T) {
	const original = `"original"`
	type transfer struct {
		start                    int
		status                   int
		contentRange, etag, body string
	}
	full := func(start int, etag, body string) transfer {
		return transfer{start: start, status: http.StatusOK, etag: etag, body: body}
	}
	partial := func(start int, body string) transfer {
		return transfer{start, http.StatusPartialContent, fmt.Sprintf("bytes %d-9/10", start), original, body}
	}
	initial := full(0, original, "0123")
	tests := []struct {
		name          string
		transfers     []transfer
		want, wantErr string
	}{
		{"partial response", []transfer{initial, partial(4, "456789")}, "0123456789", ""},
		{"range ignored", []transfer{initial, full(4, `"replacement"`, "abcdefghij")}, "abcdefghij", ""},
		{"wrong start", []transfer{initial, {4, 206, "bytes 3-9/10", original, "456789"}}, "old", "Content-Range"},
		{"wrong total", []transfer{initial, {4, 206, "bytes 4-9/11", original, "456789"}}, "old", "Content-Range"},
		{"changed representation", []transfer{initial, {4, 206, "bytes 4-9/10", `"replacement"`, "456789"}}, "old", "ETag"},
		{"progress outlasts API retry limit", []transfer{
			initial, partial(4, "4"), partial(5, "5"), partial(6, "6"), partial(7, "789"),
		}, "0123456789", ""},
		{"progress resets stalled retries", []transfer{
			initial, partial(4, ""), partial(4, "45"), partial(6, ""), partial(6, "6789"),
		}, "0123456789", ""},
		{"two stalled retries stop", []transfer{
			initial, partial(4, ""), partial(4, ""),
		}, "old", "unexpected EOF"},
		{"initial stall does not count as a retry", []transfer{
			full(0, original, ""), full(0, original, ""), full(0, original, "0123456789"),
		}, "0123456789", ""},
		{"repeated bytes after range is ignored do not count as progress", []transfer{
			initial, full(4, original, "01"), partial(2, "23"),
		}, "old", "unexpected EOF"},
		{"repeated bytes without an ETag do not count as progress", []transfer{
			full(0, "", "0123"), full(0, "", "01"), full(0, "", "0123"),
		}, "old", "unexpected EOF"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{
				GitHubToken: "test-token", ReleaseNumLimit: -1, ReleaseSizeLimit: -1,
				RetryMaxCount: 3, RetryBaseDelay: time.Millisecond,
			}
			ctx := config.WithExecutionSnapshot(context.Background(), config.NewExecutionSnapshot(cfg))
			ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			type request struct{ path, auth, rangeHeader, ifRange, encoding string }
			requests := make(chan request, 2*(len(tt.transfers)+1))
			var bodyRequests atomic.Int32
			githubapitest.Local(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/repos/test/resume-release/releases":
					fmt.Fprint(w, `[{"id":1,"tag_name":"v1"}]`)
				case "/repos/test/resume-release/releases/1/assets":
					fmt.Fprint(w, `[{"id":2,"name":"file.bin","state":"uploaded","size":10}]`)
				case "/repos/test/resume-release/releases/assets/2":
					requests <- request{r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Range"), r.Header.Get("If-Range"), r.Header.Get("Accept-Encoding")}
					http.Redirect(w, r, "https://cdn.example/body", http.StatusFound)
				case "/body":
					requests <- request{r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Range"), r.Header.Get("If-Range"), r.Header.Get("Accept-Encoding")}
					i := int(bodyRequests.Add(1)) - 1
					if i >= len(tt.transfers) {
						http.NotFound(w, r)
						return
					}
					transfer := tt.transfers[i]
					w.Header().Set("Content-Type", "application/octet-stream")
					if transfer.etag != "" {
						w.Header().Set("ETag", transfer.etag)
					}
					length := 10
					if transfer.status == http.StatusPartialContent {
						w.Header().Set("Content-Range", transfer.contentRange)
						length -= transfer.start
					}
					w.Header().Set("Content-Length", fmt.Sprint(length))
					w.WriteHeader(transfer.status)
					fmt.Fprint(w, transfer.body) // Short bodies simulate a truncated HTTP response.
				default:
					http.NotFound(w, r)
				}
			})
			root, mirror := t.TempDir(), t.TempDir()
			output := func(dir string) string {
				return filepath.Join(dir, "github.com", "test", "resume-release", "release", "v1", "file.bin")
			}
			for _, dir := range []string{root, mirror} {
				require.NoError(t, os.MkdirAll(filepath.Dir(output(dir)), 0755))
				require.NoError(t, os.WriteFile(output(dir), []byte("old"), 0600))
			}
			err := DownloadAllAssets(ctx, typedef.Repository{URL: "github.com/test/resume-release"}, []typedef.MultiStorage{
				{Storage: typedef.Storage{Type: "file", Path: root}},
				{Storage: typedef.Storage{Type: "file", Path: mirror}},
			})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				if tt.wantErr == "unexpected EOF" {
					require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				}
			} else {
				require.NoError(t, err)
			}
			var got, want []request
			for len(requests) > 0 {
				got = append(got, <-requests)
			}
			api := "/repos/test/resume-release/releases/assets/2"
			for _, transfer := range tt.transfers {
				var rangeHeader, ifRange string
				if transfer.start > 0 {
					rangeHeader, ifRange = fmt.Sprintf("bytes=%d-", transfer.start), original
				}
				want = append(want,
					request{api, "Bearer test-token", rangeHeader, ifRange, "identity"},
					request{"/body", "", rangeHeader, ifRange, "identity"},
				)
			}
			require.Equal(t, want, got)
			for _, dir := range []string{root, mirror} {
				data, err := os.ReadFile(output(dir))
				require.NoError(t, err)
				require.Equal(t, tt.want, string(data))
			}
		})
	}
}
