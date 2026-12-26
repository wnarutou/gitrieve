package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"github.com/wnarutou/gitrieve/internal/config"
	"github.com/wnarutou/gitrieve/internal/db"
	internalserver "github.com/wnarutou/gitrieve/internal/server"
	"github.com/wnarutou/gitrieve/internal/typedef"
)

func TestServerRootRoute(t *testing.T) {
	server := NewServer(nil)
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	req, _ := http.NewRequest("GET", "/", nil)
	resp := httptest.NewRecorder()

	server.ServeHTTP(resp, req)

	if resp.Code != 200 {
		t.Errorf("Expected status 200, got %d", resp.Code)
	}
}

func TestServerReconcilesInterruptedExecutionsBeforeServing(t *testing.T) {
	executionID := fmt.Sprintf("interrupted-startup-%d", time.Now().UnixNano())
	database, err := db.Initialize(internalserver.GetServerConfig().DbPath)
	require.NoError(t, err)
	require.NoError(t, db.Migrate(database))
	_, err = database.Exec(`
		INSERT INTO executions (id, job_name, repo_key, start_time, status)
		VALUES (?, ?, ?, ?, ?)`, executionID, "repo", "github.com/test/interrupted", time.Now(), "running")
	require.NoError(t, err)
	require.NoError(t, database.CreateComponents(context.Background(), executionID, []db.ComponentName{db.ComponentCode}))
	require.NoError(t, database.StartComponent(context.Background(), executionID, db.ComponentCode, time.Now()))
	require.NoError(t, database.Close())

	server := NewServer(nil)
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	var executionStatus, componentStatus string
	require.NoError(t, server.database.QueryRow(
		`SELECT status FROM executions WHERE id = ?`, executionID,
	).Scan(&executionStatus))
	require.NoError(t, server.database.QueryRow(
		`SELECT status FROM execution_components WHERE execution_id = ?`, executionID,
	).Scan(&componentStatus))
	require.Equal(t, "failed", executionStatus)
	require.Equal(t, "failed", componentStatus)
}

func TestServerStartsConfiguredCronJobs(t *testing.T) {
	const repoKey = "invalid-server-cron"
	server := NewServer(&config.Config{
		ConcurrencyNum: 1,
		Repository: []typedef.Repository{
			{
				Name: "server-cron-test",
				URL:  repoKey,
				Cron: "@every 1s",
			},
		},
	})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	waitForScheduledJob(t, server, repoKey)
}

func TestServerSchedulesRepositoryCreatedAtRuntime(t *testing.T) {
	const repoKey = "invalid-runtime-cron"
	server := NewServer(&config.Config{ConcurrencyNum: 1})
	t.Cleanup(func() { require.NoError(t, server.Close()) })

	createReq := httptest.NewRequest(http.MethodPost, "/api/repositories", strings.NewReader(`{
		"Name":"runtime-cron-test",
		"URL":"invalid-runtime-cron",
		"Cron":"@every 1s"
	}`))
	createReq.Header.Set("Content-Type", "application/json")
	createResp := httptest.NewRecorder()
	server.ServeHTTP(createResp, createReq)
	require.Equal(t, http.StatusOK, createResp.Code, createResp.Body.String())
	waitForScheduledJob(t, server, repoKey)
}

func TestServerRefreshesCronWhenRepositoryUpdated(t *testing.T) {
	const repoKey = "invalid-updated-cron"
	server := NewServer(&config.Config{
		ConcurrencyNum: 1,
		Repository: []typedef.Repository{
			{
				Name: "updated-cron-test",
				URL:  repoKey,
			},
		},
	})
	t.Cleanup(func() { require.NoError(t, server.Close()) })

	updateReq := httptest.NewRequest(http.MethodPut, "/api/repositories/"+repoKey, strings.NewReader(`{
		"Cron":"@every 1s"
	}`))
	updateReq.Header.Set("Content-Type", "application/json")
	updateResp := httptest.NewRecorder()
	server.ServeHTTP(updateResp, updateReq)
	require.Equal(t, http.StatusOK, updateResp.Code, updateResp.Body.String())
	waitForScheduledJob(t, server, repoKey)
}

func TestServerStopsCronWhenRepositoryDeleted(t *testing.T) {
	const repoKey = "invalid-deleted-cron"
	server := NewServer(&config.Config{
		ConcurrencyNum: 1,
		Repository: []typedef.Repository{
			{
				Name: "deleted-cron-test",
				URL:  repoKey,
				Cron: "@every 1s",
			},
		},
	})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	require.Len(t, server.scheduler.Jobs(), 1, "precondition: repository cron should be registered")

	deleteReq := httptest.NewRequest(http.MethodDelete, "/api/repositories/"+repoKey, nil)
	deleteResp := httptest.NewRecorder()
	server.ServeHTTP(deleteResp, deleteReq)
	require.Equal(t, http.StatusOK, deleteResp.Code, deleteResp.Body.String())
	require.Empty(t, server.scheduler.Jobs(), "deleted repository cron remained registered")
}

func waitForScheduledJob(t *testing.T, server *Server, repoKey string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if scheduledJobTotal(t, server, repoKey) > 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("repository %q was not launched at its configured cron schedule", repoKey)
}

func scheduledJobTotal(t *testing.T, server *Server, repoKey string) int64 {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/jobs?repository="+repoKey, nil)
	resp := httptest.NewRecorder()
	server.ServeHTTP(resp, req)
	require.Equal(t, http.StatusOK, resp.Code)

	var body struct {
		Data struct {
			Total int64 `json:"total"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &body))
	return body.Data.Total
}

func TestServerAutomaticallyBackfillsRepoHistoryOnUpgrade(t *testing.T) {
	const repoKey = "github.com/upgrade/repo"
	path := filepath.Join(t.TempDir(), "existing.db")
	oldPath := viper.GetString("server.dbPath")
	viper.Set("server.dbPath", path)
	t.Cleanup(func() { viper.Set("server.dbPath", oldPath) })
	t.Setenv("GITRIEVE_REPOSITORY_PROJECTION", "on")
	legacy, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = legacy.Exec(`CREATE TABLE executions(id TEXT PRIMARY KEY,job_name TEXT NOT NULL,repo_key TEXT NOT NULL DEFAULT '',start_time DATETIME NOT NULL,end_time DATETIME,status TEXT NOT NULL,error_message TEXT,created_at DATETIME DEFAULT CURRENT_TIMESTAMP);
 INSERT INTO executions(id,job_name,repo_key,start_time,status,error_message) VALUES ('previous','repo',?,'2026-08-01 01:00:00','running',NULL)`, repoKey)
	closeErr := legacy.Close()
	require.NoError(t, err)
	require.NoError(t, closeErr)
	s := NewServer(&config.Config{Repository: []typedef.Repository{{Name: "repo", URL: repoKey}}})
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	require.Eventually(t, func() bool {
		var ready bool
		return s.database.QueryRow(`SELECT ready FROM repository_projection_state WHERE id=1`).Scan(&ready) == nil && ready
	}, 3*time.Second, 10*time.Millisecond)
	ctx := context.Background()
	require.NoError(t, s.database.ReadRepositoryRuns(ctx, func(r *db.RepositoryRunReader) error {
		rows, fast, err := r.Projected(ctx, &db.RepositoryRunScope{Keys: []string{repoKey}})
		require.NoError(t, err)
		require.True(t, fast)
		require.Equal(t, "previous", rows[repoKey].LatestExecutionID)
		require.Equal(t, "failed", rows[repoKey].LatestStatus)
		require.Equal(t, int64(1), rows[repoKey].TotalRuns)
		return nil
	}))
}
