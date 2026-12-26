package db

import (
	"context"
	"database/sql"
)

const jobCountSchema = `
CREATE TABLE IF NOT EXISTS execution_status_counts (
	status TEXT PRIMARY KEY,
	run_count INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TRIGGER IF NOT EXISTS execution_status_count_insert AFTER INSERT ON executions
BEGIN
	INSERT INTO execution_status_counts(status, run_count) VALUES (NEW.status, 1)
	ON CONFLICT(status) DO UPDATE SET run_count = run_count + 1;
END;

CREATE TRIGGER IF NOT EXISTS execution_status_count_delete AFTER DELETE ON executions
BEGIN
	UPDATE execution_status_counts SET run_count = run_count - 1 WHERE status = OLD.status;
	DELETE FROM execution_status_counts WHERE status = OLD.status AND run_count = 0;
END;

CREATE TRIGGER IF NOT EXISTS execution_status_count_update AFTER UPDATE OF status ON executions
WHEN OLD.status <> NEW.status
BEGIN
	UPDATE execution_status_counts SET run_count = run_count - 1 WHERE status = OLD.status;
	DELETE FROM execution_status_counts WHERE status = OLD.status AND run_count = 0;
	INSERT INTO execution_status_counts(status, run_count) VALUES (NEW.status, 1)
	ON CONFLICT(status) DO UPDATE SET run_count = run_count + 1;
END;
`

func installJobCountSchema(tx *sql.Tx) error {
	var objects int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE
		(type='table' AND name='execution_status_counts') OR
		(type='trigger' AND name IN ('execution_status_count_insert','execution_status_count_delete','execution_status_count_update'))`).Scan(&objects); err != nil {
		return err
	}
	if _, err := tx.Exec(jobCountSchema); err != nil {
		return err
	}
	if objects == 4 {
		return nil
	}
	// Rebuild once on upgrade or repair, atomically with the triggers. Legacy
	// jobs and jobs with empty repo_key count just like other executions.
	_, err := tx.Exec(`DELETE FROM execution_status_counts;
		INSERT INTO execution_status_counts(status, run_count)
		SELECT status, COUNT(*) FROM executions INDEXED BY idx_executions_status GROUP BY status;`)
	return err
}

// CountJobsByStatus reads exact counts in the same snapshot as the page rows.
// It applies only when there's no free-text repository filter.
func CountJobsByStatus(ctx context.Context, tx *sql.Tx, status string) (int64, error) {
	var total int64
	var err error
	if status == "" || status == "all" {
		err = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(run_count),0) FROM execution_status_counts`).Scan(&total)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT run_count FROM execution_status_counts WHERE status=?),0)`, status).Scan(&total)
	}
	return total, err
}
