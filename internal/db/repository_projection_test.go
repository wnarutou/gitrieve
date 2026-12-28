package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestListReadSchemaOnFreshDatabase(t *testing.T) {
	d, err := Initialize(filepath.Join(t.TempDir(), "new.db"))
	require.NoError(t, err)
	defer d.Close()
	var ready bool
	require.NoError(t, d.QueryRow(`SELECT ready FROM repository_projection_state WHERE id=1`).Scan(&ready))
	require.True(t, ready)
	var index string
	require.NoError(t, d.QueryRow(`SELECT name FROM sqlite_schema WHERE name='idx_executions_start'`).Scan(&index))
	_, err = d.Exec(`INSERT INTO executions(id,job_name,repo_key,start_time,status) VALUES('first','first','host/org/repo','2026-01-01 00:00:00','failed')`)
	require.NoError(t, err)
	var n int
	require.NoError(t, d.QueryRow(`SELECT failed_runs FROM repository_terminal_stats WHERE repo_key='host/org/repo'`).Scan(&n))
	require.Equal(t, 1, n)
}

func TestRepositoryProjectionResumesLegacyDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing.db")
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = raw.Exec(`CREATE TABLE executions(id TEXT PRIMARY KEY,job_name TEXT NOT NULL,repo_key TEXT NOT NULL DEFAULT '',start_time DATETIME NOT NULL,end_time DATETIME,status TEXT NOT NULL,error_message TEXT,created_at DATETIME DEFAULT CURRENT_TIMESTAMP);
 INSERT INTO executions(id,job_name,repo_key,start_time,status) VALUES ('legacy','old','','2026-01-01 00:00:00','failed'),('a','a','host/org/a','2026-01-01 01:00:00','completed'),('b','b','host/org/b','2026-01-01 02:00:00','running');`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	open := func() *DB {
		d, err := Initialize(path)
		require.NoError(t, err)
		require.NoError(t, Migrate(d))
		return d
	}
	d := open()
	ctx := context.Background()
	check := func(want bool) {
		t.Helper()
		var ready bool
		require.NoError(t, d.QueryRow(`SELECT ready FROM repository_projection_state WHERE id=1`).Scan(&ready))
		require.Equal(t, want, ready)
	}
	check(false)
	var count int
	require.NoError(t, d.QueryRow(`SELECT COUNT(*) FROM executions`).Scan(&count))
	require.Equal(t, 3, count)
	require.NoError(t, d.ReadRepositoryRuns(ctx, func(r *RepositoryRunReader) error {
		stats, fast, err := r.Projected(ctx, nil)
		require.Empty(t, stats)
		require.False(t, fast)
		return err
	}))
	done, err := d.advanceRepositoryProjection(ctx, 1)
	require.NoError(t, err)
	require.False(t, done)
	_, err = d.Exec(`INSERT INTO executions(id,job_name,repo_key,start_time,status) VALUES ('new-earlier','a','host/org/0','2026-01-02 00:00:00','failed'); UPDATE executions SET status='failed',end_time='2026-01-01 03:00:00' WHERE id='a'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	d = open()
	defer d.Close()
	check(false)
	require.NoError(t, d.BackfillRepositoryProjection(ctx))
	check(true)
	compareRepositoryProjection(t, d)
	require.NoError(t, Migrate(d))
	check(true)
}

func TestRepositoryProjectionParityAcrossWrites(t *testing.T) {
	d, err := Initialize(":memory:")
	require.NoError(t, err)
	defer d.Close()
	for _, statement := range []string{
		`INSERT INTO executions(id,job_name,repo_key,start_time,end_time,status,error_message) VALUES ('a','a','host/org/a','2026-01-02 00:00:00','2026-01-03 00:00:00','completed',''),('b','a','host/org/a','2026-01-02 00:00:00',NULL,'pending',NULL),('c','a','host/org/a','2026-01-01 00:00:00','2026-01-04 00:00:00','completed',''),('d','a','host/org/a','2026-01-05 00:00:00',NULL,'legacy-status','historic'),('restore','restore','','2026-01-06 00:00:00',NULL,'running',NULL),('only-active','only','host/org/only','2026-01-07 00:00:00',NULL,'running',NULL),('iso','iso','host/org/iso','2026-01-07T00:00:00Z',NULL,'running',NULL)`,
		`DELETE FROM executions WHERE id='d'`,
		`INSERT INTO executions(id,job_name,repo_key,start_time,status) VALUES('z','a','host/org/a','2026-01-02 00:00:00','running')`,
		`UPDATE executions SET start_time='2026-01-01 00:00:00' WHERE id='z'`,
		`UPDATE executions SET repo_key='host/org/only' WHERE id='z'`,
		`UPDATE executions SET start_time='2026-01-08 00:00:00' WHERE id='z'`,
		`DELETE FROM executions WHERE id='z'`,
		`UPDATE executions SET status='running' WHERE id='b'`,
		`UPDATE executions SET status='failed',end_time='2026-01-05 00:00:00',error_message='boom' WHERE id='b'`,
		`UPDATE executions SET repo_key='host/org/other',status='cancelled' WHERE id='c'`,
		`DELETE FROM executions WHERE id='a'`,
		`UPDATE executions SET status='pending' WHERE id='b'`,
		`DELETE FROM executions WHERE id IN ('b','only-active','iso')`,
	} {
		_, err := d.Exec(statement)
		require.NoError(t, err)
		compareRepositoryProjection(t, d)
	}
}

func TestActiveProjectionUpgrade(t *testing.T) {
	d, err := Initialize(":memory:")
	require.NoError(t, err)
	defer d.Close()
	_, err = d.Exec(`INSERT INTO executions(id,job_name,repo_key,start_time,status)
	 VALUES('a','a','host/org/a','2026-01-01 00:00:00','running');
	 DROP TABLE repository_active_stats;`)
	require.NoError(t, err)
	require.NoError(t, Migrate(d))
	compareRepositoryProjection(t, d)
	_, err = d.Exec(`DROP TRIGGER repo_active_delete; DELETE FROM executions WHERE id='a'`)
	require.NoError(t, err)
	require.NoError(t, Migrate(d))
	compareRepositoryProjection(t, d)
}

func TestRepositoryListQueryPlans(t *testing.T) {
	d, err := Initialize(":memory:")
	require.NoError(t, err)
	defer d.Close()
	plan := func(query string, args ...any) string {
		rows, err := d.Query("EXPLAIN QUERY PLAN "+query, args...)
		require.NoError(t, err)
		defer rows.Close()
		var result string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
			result += detail + "\n"
		}
		require.NoError(t, rows.Err())
		return result
	}
	keys := `["host/org/a"]`
	history := plan(`WITH repo_keys(repo_key) AS (`+exactRepositoryKeys+`) `+repositoryLatestStatsSelect, keys)
	require.Contains(t, history, "SEARCH latest USING INTEGER PRIMARY KEY")
	projected := plan(`WITH wanted(repo_key) AS (`+exactRepositoryKeys+groupProjectedKeys+`) `+projectedRepositorySelect, keys, `["host/org"]`)
	require.NotContains(t, projected, "executions")
	require.NotContains(t, projected, "CORRELATED SCALAR SUBQUERY")
}

func compareRepositoryProjection(t *testing.T, d *DB) {
	t.Helper()
	ctx := context.Background()
	expected, err := d.RepositoryRunStats(ctx)
	require.NoError(t, err)
	require.NoError(t, d.ReadRepositoryRuns(ctx, func(r *RepositoryRunReader) error {
		got, fast, err := r.Projected(ctx, nil)
		require.NoError(t, err)
		require.True(t, fast)
		for k, v := range expected {
			require.Contains(t, got, k)
			row := got[k]
			if v.LatestError != "" {
				err := r.tx.QueryRow(`SELECT error_message FROM executions WHERE id=?`, row.LatestExecutionID).Scan(&row.LatestError)
				require.NoError(t, err)
			}
			got[k] = row
		}
		require.Equal(t, expected, got)
		return nil
	}))
}

func TestRepositoryProjectionRollbackAndStartupReconciliation(t *testing.T) {
	ctx := context.Background()
	d, err := Initialize(filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	defer d.Close()
	_, err = d.Exec(`INSERT INTO executions(id,job_name,repo_key,start_time,status) VALUES('old','old','host/org/a','2026-01-01 00:00:00','running')`)
	require.NoError(t, err)
	require.NoError(t, d.ReconcileInterrupted(ctx, time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)))
	compareRepositoryProjection(t, d)
	require.NoError(t, d.ConfigureRepositoryProjection(ctx, "off"))
	_, err = d.Exec(`INSERT INTO executions(id,job_name,repo_key,start_time,status) VALUES('queued','queued','host/org/queued','2026-01-01 02:00:00','pending')`)
	require.NoError(t, err)
	_, err = d.Exec(`INSERT INTO executions(id,job_name,repo_key,start_time,status) VALUES('new','new','host/org/a','2026-01-01 03:00:00','failed')`)
	require.NoError(t, err)
	var n int
	require.NoError(t, d.QueryRow(`SELECT total_runs FROM repository_terminal_stats WHERE repo_key='host/org/a'`).Scan(&n))
	require.Equal(t, 1, n)
	require.NoError(t, d.ConfigureRepositoryProjection(ctx, "on"))
	checkFallback := func(r *RepositoryRunReader) error {
		_, fast, err := r.Projected(ctx, nil)
		require.False(t, fast)
		return err
	}
	require.NoError(t, d.ReadRepositoryRuns(ctx, checkFallback))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, d.BackfillRepositoryProjection(canceled), context.Canceled)
	require.NoError(t, d.ReadRepositoryRuns(ctx, checkFallback))
	require.NoError(t, d.BackfillRepositoryProjection(ctx))
	compareRepositoryProjection(t, d)
	_, err = d.Exec(`INSERT OR REPLACE INTO executions(id,job_name,repo_key,start_time,status) VALUES('new','new','host/org/b','2026-01-01 03:00:00','completed')`)
	require.NoError(t, err)
	compareRepositoryProjection(t, d)
}

func TestJobsFirstPageUsesTimeIndex(t *testing.T) {
	d, err := Initialize(":memory:")
	require.NoError(t, err)
	defer d.Close()
	for _, tc := range []struct{ where, index string }{
		{"", "idx_executions_start"},
		{" WHERE status='running'", "idx_executions_status_start"},
	} {
		t.Run(tc.index, func(t *testing.T) {
			rows, err := d.Query(`EXPLAIN QUERY PLAN SELECT id,job_name,repo_key,start_time,end_time,status,error_message FROM executions` +
				tc.where + ` ORDER BY start_time DESC,rowid ASC LIMIT 20 OFFSET 0`)
			require.NoError(t, err)
			defer rows.Close()
			require.True(t, rows.Next())
			var id, parent, aux int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &aux, &detail))
			require.Contains(t, detail, tc.index)
			require.False(t, rows.Next(), "expected an index-ordered page without a temp sort")
			require.NoError(t, rows.Err())
		})
	}
}

func TestRepositoryBackfillBatchFailureDoesNotPublishPartialRows(t *testing.T) {
	ctx := context.Background()
	d, err := Initialize(":memory:")
	require.NoError(t, err)
	defer d.Close()
	require.NoError(t, d.ConfigureRepositoryProjection(ctx, "off"))
	_, err = d.Exec(`INSERT INTO executions(id,job_name,repo_key,start_time,status) VALUES('a','a','host/org/a','2026-01-01 00:00:00','completed'),('b','b','host/org/b','2026-01-01 00:00:00','failed');
 CREATE TRIGGER abort_projection_batch BEFORE INSERT ON repository_terminal_stats WHEN NEW.repo_key='host/org/b' BEGIN SELECT RAISE(ABORT, 'simulated interruption'); END`)
	require.NoError(t, err)
	require.NoError(t, d.ConfigureRepositoryProjection(ctx, "on"))
	_, err = d.advanceRepositoryProjection(ctx, 3)
	require.ErrorContains(t, err, "simulated interruption")
	var cursor string
	var ready bool
	var projected int
	require.NoError(t, d.QueryRow(`SELECT cursor,ready,(SELECT COUNT(*) FROM repository_terminal_stats) FROM repository_projection_state WHERE id=1`).Scan(&cursor, &ready, &projected))
	require.Empty(t, cursor)
	require.False(t, ready)
	require.Zero(t, projected)
	_, err = d.Exec(`DROP TRIGGER abort_projection_batch`)
	require.NoError(t, err)
	require.NoError(t, d.BackfillRepositoryProjection(ctx))
	compareRepositoryProjection(t, d)
}

func TestRepositoryProjectionReadDoesNotMixConcurrentCommit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d, err := Initialize(filepath.Join(t.TempDir(), "snapshot.db"))
	require.NoError(t, err)
	defer d.Close()
	const key = "host/org/repo"
	_, err = d.Exec(`INSERT INTO executions(id,job_name,repo_key,start_time,status) VALUES('first','repo',?,'2026-01-01 00:00:00','running')`, key)
	require.NoError(t, err)
	require.NoError(t, d.ReadRepositoryRuns(ctx, func(r *RepositoryRunReader) error {
		before, fast, err := r.Projected(ctx, nil)
		require.NoError(t, err)
		require.True(t, fast)
		require.Equal(t, "running", before[key].LatestStatus)
		// Commit after the read snapshot is open but before its detail lookup.
		_, err = d.ExecContext(ctx, `UPDATE executions SET status='failed',end_time='2026-01-01 01:00:00',error_message='new' WHERE id='first'`)
		require.NoError(t, err)
		after, fast, err := r.Projected(ctx, nil)
		require.NoError(t, err)
		require.True(t, fast)
		require.Equal(t, before, after)
		messages, err := r.LatestErrors(ctx, []string{"first"})
		require.NoError(t, err)
		require.Equal(t, "", messages["first"])
		return nil
	}))
	compareRepositoryProjection(t, d)
}

func TestRepositoryProjectionRepairsMissingSummaryOnRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "repair.db")
	func() {
		d, err := Initialize(path)
		require.NoError(t, err)
		defer d.Close()
		_, err = d.Exec(`INSERT INTO executions(id,job_name,repo_key,start_time,status) VALUES('old','repo','host/org/repo','2026-01-01 00:00:00','failed'); DROP TABLE repository_terminal_stats`)
		require.NoError(t, err)
	}()
	d, err := Initialize(path)
	require.NoError(t, err)
	defer d.Close()
	require.NoError(t, Migrate(d))
	var ready bool
	require.NoError(t, d.QueryRow(`SELECT ready FROM repository_projection_state WHERE id=1`).Scan(&ready))
	require.False(t, ready)
	_, err = d.Exec(`INSERT INTO executions(id,job_name,repo_key,start_time,status) VALUES('new','repo','host/org/repo','2026-01-02 00:00:00','running')`)
	require.NoError(t, err)
	require.NoError(t, d.BackfillRepositoryProjection(ctx))
	compareRepositoryProjection(t, d)
}

func TestRepositoryProjectionReadsLegacyISOTimeWithoutZone(t *testing.T) {
	d, err := Initialize(":memory:")
	require.NoError(t, err)
	defer d.Close()
	_, err = d.Exec(`INSERT INTO executions(id,job_name,repo_key,start_time,end_time,status) VALUES
 ('old','repo','host/org/repo','2026-12-11T05:00:00','2026-12-11T05:01:00','completed'),
 ('new','repo','host/org/repo','2026-12-11T06:00:00',NULL,'running')`)
	require.NoError(t, err)
	compareRepositoryProjection(t, d)
}
