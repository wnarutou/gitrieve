package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wnarutou/gitrieve/internal/config"
	"github.com/wnarutou/gitrieve/internal/db"
	"github.com/wnarutou/gitrieve/internal/typedef"
)

func TestRepositoryPageProjectionMatchesHistory(t *testing.T) {
	ctx := context.Background()
	d, err := db.Initialize(":memory:")
	require.NoError(t, err)
	defer d.Close()
	a := NewAPI(&config.Config{SyncStuckThreshold: time.Hour, SyncOverdueGrace: 10 * time.Minute, Repository: []typedef.Repository{
		{Name: "team", URL: "https://github.com/team", Type: typedef.TypeOrg, Cron: "0 * * * *"},
		{Name: "z", URL: "https://github.com/team/a", Cron: "0 * * * *"},
		{Name: "A", URL: "https://github.com/team/b", Cron: "0 * * * *"},
		{Name: "a", URL: "https://github.com/team/new", Cron: "invalid"},
		{Name: "empty", URL: "https://github.com/team/empty"},
	}}, d, nil)
	defer a.Close()
	_, err = d.Exec(`INSERT INTO executions(id,job_name,repo_key,start_time,end_time,status,error_message) VALUES
 ('a','a','github.com/team/a','2026-08-01 01:00:00','2026-08-01 01:40:00','completed',NULL),
 ('b','a','github.com/team/a','2026-08-01 01:00:00','2026-08-01 01:45:00','failed','same-time error'),
 ('c','b','github.com/team/b','2026-08-01 02:00:00',NULL,'pending',NULL),
 ('d','gone','github.com/team/removed','2026-08-01 02:05:00','2026-08-01 02:10:00','cancelled','historical member'),
 ('e','other','github.com/team-other/repo','2026-08-01 03:00:00',NULL,'running',NULL),
 ('restore','restore','','2026-08-01 03:00:00',NULL,'failed','restore')`)
	require.NoError(t, err)
	yes := true
	for _, clock := range []time.Time{time.Date(2026, 8, 1, 2, 30, 0, 0, time.UTC), time.Date(2026, 8, 1, 3, 10, 0, 0, time.UTC)} {
		for _, sortKey := range []string{"attention", "name", "last_attempt", "last_success", "next_run"} {
			for _, dir := range []string{"asc", "desc"} {
				for _, filter := range []RepositoryHealthFilter{{}, {Health: "syncing"}, {Search: "TEAM", Overdue: &yes}} {
					filter.Sort, filter.Direction = sortKey, dir
					for _, p := range []int{1, 2, 20} {
						require.NoError(t, d.ConfigureRepositoryProjection(ctx, "history"))
						old, err := a.repositoryPage(ctx, filter, p, 2, clock)
						require.NoError(t, err)
						require.NoError(t, d.ConfigureRepositoryProjection(ctx, "on"))
						current, err := a.repositoryPage(ctx, filter, p, 2, clock)
						require.NoError(t, err)
						oldJSON, err := json.Marshal(old)
						require.NoError(t, err)
						newJSON, err := json.Marshal(current)
						require.NoError(t, err)
						require.JSONEq(t, string(oldJSON), string(newJSON))
					}
				}
			}
		}
	}
}

// Integration guard: the new route must not depend on the historical index.
func TestRepositoryPageUsesProjectionWhenReady(t *testing.T) {
	ctx := context.Background()
	d, err := db.Initialize(":memory:")
	require.NoError(t, err)
	defer d.Close()
	a := NewAPI(&config.Config{Repository: []typedef.Repository{{Name: "repo", URL: "host/org/repo"}}}, d, nil)
	defer a.Close()
	_, err = d.Exec(`INSERT INTO executions(id,job_name,repo_key,start_time,status,error_message) VALUES('a','repo','host/org/repo','2026-08-01 01:00:00','failed','detail'); DROP INDEX idx_executions_repo_start`)
	require.NoError(t, err)
	result, err := a.repositoryPage(ctx, RepositoryHealthFilter{Sort: "attention", Direction: "asc"}, 1, 20, time.Now())
	require.NoError(t, err)
	require.Len(t, result.Repositories, 1)
	require.Equal(t, int64(1), result.Repositories[0].TotalRuns)
	require.Equal(t, "detail", result.Repositories[0].LastErrorMessage)
}

func TestRepositoryPageOnlyReadsSearchMatchingRepositoriesAndGroupMembers(t *testing.T) {
	d, err := db.Initialize(":memory:")
	require.NoError(t, err)
	defer d.Close()
	a := NewAPI(&config.Config{Repository: []typedef.Repository{
		{Name: "match group", URL: "host/org", Type: typedef.TypeOrg},
		{Name: "match exact", URL: "host/org/repo"},
		{Name: "unmatched", URL: "host/unmatched/repo"},
	}}, d, nil)
	defer a.Close()
	_, err = d.Exec(`INSERT INTO executions(id,job_name,repo_key,start_time,status) VALUES
		('first','repo','host/org/repo','2026-08-01 01:00:00','completed'),
		('active','repo','host/org/repo','2026-08-01 02:00:00','pending'),
		('member','removed','host/org/removed','2026-08-01 03:00:00','failed'),
		('anchor','anchor','host/org','not a timestamp','failed'),
		('neighbor','neighbor','host/org-other/repo','not a timestamp','running'),
		('unmatched','unmatched','host/unmatched/repo','not a timestamp','running'),
		('old','old','host/retired/repo','not a timestamp','failed')`)
	require.NoError(t, err)

	for _, mode := range []string{"on", "history"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			require.NoError(t, d.ConfigureRepositoryProjection(ctx, mode))
			page, err := a.repositoryPage(ctx, RepositoryHealthFilter{Search: "MATCH ", Sort: "name", Direction: "asc"},
				1, 20, time.Date(2026, 8, 1, 4, 0, 0, 0, time.UTC))
			require.NoError(t, err)
			require.Equal(t, 2, page.Summary.Total)
			require.Equal(t, 1, page.Summary.Failed)
			require.Equal(t, 1, page.Summary.Pending)
			require.Len(t, page.Repositories, 2)
			require.Equal(t, "active", page.Repositories[0].LatestExecutionID)
			require.Equal(t, int64(2), page.Repositories[0].TotalRuns)
			require.Equal(t, "member", page.Repositories[1].LatestExecutionID)
			require.Equal(t, int64(3), page.Repositories[1].TotalRuns)
		})
	}
}

func TestBulkCandidateNeverSucceededUsesHistoryBeforeLatestFailure(t *testing.T) {
	d, err := db.Initialize(":memory:")
	require.NoError(t, err)
	defer d.Close()
	a := NewAPI(&config.Config{}, d, nil)
	defer a.Close()
	_, err = d.Exec(`INSERT INTO executions(id,job_name,repo_key,start_time,status) VALUES
		('completed','repo','host/org/repo','2026-01-01','completed'),
		('failed','repo','host/org/repo','2026-01-02','failed'),
		('failed-member','member','host/org/member','2026-01-03','failed')`)
	require.NoError(t, err)

	for _, repo := range []typedef.Repository{
		{Name: "repo", URL: "host/org/repo"},
		{Name: "org", URL: "host/org", Type: typedef.TypeOrg},
	} {
		t.Run(repo.Name, func(t *testing.T) {
			stats, err := a.repositoryRunStatsForCandidate(context.Background(), repo)
			require.NoError(t, err)
			snapshot := buildRepositorySnapshot([]typedef.Repository{repo}, stats, time.Now(), 0, 0)
			require.Len(t, selectBulkEligible(snapshot, BulkJobSelector{}), 1)
			require.Empty(t, selectBulkEligible(snapshot, BulkJobSelector{Health: "never_succeeded"}))

			// A different repo with only failures should remain eligible.
			member := typedef.Repository{Name: "member", URL: "host/org/member"}
			stats, err = a.repositoryRunStatsForCandidate(context.Background(), member)
			require.NoError(t, err)
			snapshot = buildRepositorySnapshot([]typedef.Repository{member}, stats, time.Now(), 0, 0)
			require.Len(t, selectBulkEligible(snapshot, BulkJobSelector{Health: "never_succeeded"}), 1)
		})
	}
}

func TestRepositoryPageFallsBackIfProjectionIsUnavailable(t *testing.T) {
	ctx := context.Background()
	d, err := db.Initialize(":memory:")
	require.NoError(t, err)
	defer d.Close()
	a := NewAPI(&config.Config{Repository: []typedef.Repository{{Name: "repo", URL: "host/org/repo"}}}, d, nil)
	defer a.Close()
	_, err = d.Exec(`INSERT INTO executions(id,job_name,repo_key,start_time,status,error_message) VALUES('','repo','host/org/repo','2026-08-01 01:00:00','failed','detail')`)
	require.NoError(t, err)
	filter := RepositoryHealthFilter{Sort: "attention", Direction: "asc"}
	first, err := a.repositoryPage(ctx, filter, 1, 20, time.Now())
	require.NoError(t, err)
	require.Len(t, first.Repositories, 1)
	require.Equal(t, "detail", first.Repositories[0].LastErrorMessage)
	_, err = d.Exec(`DROP TABLE repository_terminal_stats`)
	require.NoError(t, err)
	var logs bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logs)
	fallback, err := a.repositoryPage(ctx, filter, 1, 20, time.Now())
	require.NoError(t, err)
	require.Equal(t, first, fallback)
	require.Contains(t, logs.String(), "Repository list timings path=fallback")
	for _, field := range []string{"catalog", "snapshot_wait", "projection", "selection", "hydrate", "history", "counts"} {
		require.Contains(t, logs.String(), " "+field+"=")
	}
}
