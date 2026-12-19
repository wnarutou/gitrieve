package discussion

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shurcooL/githubv4"
	"github.com/stretchr/testify/require"
	"github.com/wnarutou/gitrieve/internal/config"
	"github.com/wnarutou/gitrieve/internal/maintenance"
	"github.com/wnarutou/gitrieve/internal/typedef"
)

func TestGraphQLObservationIncludesQuota(t *testing.T) {
	reset := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	obs := graphQLObservation(rateLimitData{
		Cost: 7, Remaining: 42, ResetAt: githubv4.DateTime{Time: reset},
	}, nil)
	require.Equal(t, "graphql", obs.Resource)
	require.Equal(t, 7, obs.Used)
	require.Equal(t, 42, obs.Remaining)
	require.Equal(t, reset, obs.Reset)
}

func TestSyncRetriesTruncatedGraphQLPagesAtTheirCursors(t *testing.T) {
	signal, mode := maintenance.NewSignal(), "resume"
	ctx := discussionFixture(t, &signal, &mode)
	ctx = config.WithExecutionSnapshot(ctx, config.NewExecutionSnapshot(&config.Config{
		GitHubToken: "test", RetryMaxCount: 1, RetryBaseDelay: time.Millisecond,
	}))
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	fixture := http.DefaultTransport
	var pages []string
	failed := map[string]bool{}
	http.DefaultTransport = maintenanceTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		payload, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		var query struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.Unmarshal(payload, &query); err != nil {
			return nil, err
		}
		cursorName := "discussionCursor"
		switch {
		case strings.Contains(query.Query, "replies("):
			cursorName = "replyCursor"
		case strings.Contains(query.Query, "comments("):
			cursorName = "commentCursor"
		}
		cursor, _ := query.Variables[cursorName].(string)
		pages = append(pages, cursorName+":"+cursor)
		if cursor != "" && !failed[cursorName] {
			failed[cursorName] = true
			return &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{"data":{"repository":`)), Request: req,
			}, nil
		}
		req = req.Clone(req.Context())
		req.Body = io.NopCloser(bytes.NewReader(payload))
		return fixture.RoundTrip(req)
	})
	require.NoError(t, Sync(ctx, typedef.Repository{URL: "github.com/test/repo", UseCache: true}, nil))
	require.Equal(t, map[string]bool{"replyCursor": true, "commentCursor": true, "discussionCursor": true}, failed)
	for _, cursor := range []string{"replyCursor:reply-next", "commentCursor:comment-next", "discussionCursor:discussion-next"} {
		i := slices.Index(pages, cursor)
		require.GreaterOrEqual(t, i, 0)
		require.Less(t, i+1, len(pages))
		require.Equal(t, cursor, pages[i+1], "the first request for a non-empty cursor was truncated")
	}
	require.Equal(t, "discussionCursor:", pages[0])
	require.NotContains(t, pages[1:], "discussionCursor:", "the first list page must not be replayed")
	cache := filepath.Join(".gitrieve", "github.com", "test", "repo", "discussion")
	for _, file := range []string{"1.md", "2.md", "3.md"} {
		require.FileExists(t, filepath.Join(cache, file))
	}
	data, err := os.ReadFile(filepath.Join(cache, "1.md"))
	require.NoError(t, err)
	require.Equal(t, 2, strings.Count(string(data), "last reply"), "retried replies must not duplicate content")
}
