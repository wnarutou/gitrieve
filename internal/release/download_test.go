package release

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wnarutou/gitrieve/internal/config"
	"github.com/wnarutou/gitrieve/internal/githubapi/githubapitest"
	"github.com/wnarutou/gitrieve/internal/typedef"
)

func TestDownloadAllAssetsResumesTruncatedRedirectedBody(t *testing.T) {
	tests := []struct {
		name        string
		resumeCode  int
		resumeRange string
		resumeETag  string
		resumeBody  string
		wantErr     string
	}{
		{"partial response", 206, "bytes 4-9/10", `"original"`, "456789", ""},
		{"range ignored", 200, "", `"replacement"`, "abcdefghij", ""},
		{"wrong start", 206, "bytes 3-9/10", `"original"`, "456789", "Content-Range"},
		{"wrong total", 206, "bytes 4-9/11", `"original"`, "456789", "Content-Range"},
		{"changed representation", 206, "bytes 4-9/10", `"replacement"`, "456789", "ETag"},
		{"second truncation exhausts retries", 206, "bytes 4-9/10", `"original"`, "45", "unexpected EOF"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{
				GitHubToken: "test-token", ReleaseNumLimit: -1, ReleaseSizeLimit: -1,
				RetryMaxCount: 1, RetryBaseDelay: time.Millisecond,
			}
			ctx := config.WithExecutionSnapshot(context.Background(), config.NewExecutionSnapshot(cfg))
			ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			type request struct{ path, auth, rangeHeader, ifRange, encoding string }
			requests := make(chan request, 10)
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
					w.Header().Set("Content-Type", "application/octet-stream")
					w.Header().Set("ETag", `"original"`)
					if r.Header.Get("Range") == "" {
						w.Header().Set("Content-Length", "10")
						fmt.Fprint(w, "0123") // httptest closes the response with 6 bytes missing.
					} else {
						w.Header().Set("ETag", tt.resumeETag)
						if tt.resumeCode == http.StatusPartialContent {
							w.Header().Set("Content-Range", tt.resumeRange)
							w.Header().Set("Content-Length", "6")
						}
						w.WriteHeader(tt.resumeCode)
						fmt.Fprint(w, tt.resumeBody)
					}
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
			want := tt.resumeBody
			if tt.resumeCode == http.StatusPartialContent {
				want = "0123" + want
			}
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				if tt.wantErr == "unexpected EOF" {
					require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				}
				want = "old"
			} else {
				require.NoError(t, err)
			}
			var got []request
			for len(requests) > 0 {
				got = append(got, <-requests)
			}
			api := "/repos/test/resume-release/releases/assets/2"
			require.Equal(t, []request{
				{api, "Bearer test-token", "", "", "identity"},
				{"/body", "", "", "", "identity"},
				{api, "Bearer test-token", "bytes=4-", `"original"`, "identity"},
				{"/body", "", "bytes=4-", `"original"`, "identity"},
			}, got)
			for _, dir := range []string{root, mirror} {
				data, err := os.ReadFile(output(dir))
				require.NoError(t, err)
				require.Equal(t, want, string(data))
			}
		})
	}
}
