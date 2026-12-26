package db

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestJobCountsUpgradeAndTrackHistoryWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	legacy, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = legacy.Exec(`
		CREATE TABLE executions(id TEXT PRIMARY KEY, job_name TEXT NOT NULL, start_time DATETIME NOT NULL,
			end_time DATETIME, status TEXT NOT NULL, error_message TEXT);
		INSERT INTO executions(id, job_name, start_time, status) VALUES
			('old', 'old', '2026-01-01', 'completed'),
			('legacy', 'legacy', '2026-01-01', 'old-status'),
			('latest', 'latest', '2026-01-02', 'running');`)
	require.NoError(t, err)
	require.NoError(t, legacy.Close())

	d, err := Initialize(path)
	require.NoError(t, err)
	defer d.Close()
	require.NoError(t, Migrate(d))

	check := func(total, completed, running, failed, old int) {
		t.Helper()
		var gotTotal, gotCompleted, gotRunning, gotFailed, gotOld int
		require.NoError(t, d.QueryRow(`SELECT COALESCE(SUM(run_count),0),
			COALESCE(SUM(run_count) FILTER (WHERE status='completed'),0),
			COALESCE(SUM(run_count) FILTER (WHERE status='running'),0),
			COALESCE(SUM(run_count) FILTER (WHERE status='failed'),0),
			COALESCE(SUM(run_count) FILTER (WHERE status='old-status'),0)
			FROM execution_status_counts`).Scan(&gotTotal, &gotCompleted, &gotRunning, &gotFailed, &gotOld))
		require.Equal(t, []int{total, completed, running, failed, old}, []int{gotTotal, gotCompleted, gotRunning, gotFailed, gotOld})
	}
	check(3, 1, 1, 0, 1)

	tx, err := d.Begin()
	require.NoError(t, err)
	_, err = tx.Exec(`UPDATE executions SET status='failed' WHERE id='latest'`)
	require.NoError(t, err)
	check(3, 1, 1, 0, 1)
	require.NoError(t, tx.Rollback())
	check(3, 1, 1, 0, 1)

	_, err = d.Exec(`UPDATE executions SET status='failed' WHERE id='latest';
		UPDATE executions SET status='failed', error_message='metadata update' WHERE id='latest';
		INSERT OR REPLACE INTO executions(id, job_name, start_time, status) VALUES('old','restore','2026-01-03','failed');
		DELETE FROM executions WHERE id='legacy';`)
	require.NoError(t, err)
	check(2, 0, 0, 2, 0)
	require.NoError(t, Migrate(d))
	check(2, 0, 0, 2, 0)

	_, err = d.Exec(`DROP TRIGGER execution_status_count_delete;
		DELETE FROM executions WHERE id='old';`)
	require.NoError(t, err)
	require.NoError(t, Migrate(d))
	check(1, 0, 0, 1, 0)
}
