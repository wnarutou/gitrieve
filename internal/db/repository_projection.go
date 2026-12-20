package db

import (
	"context"
	"fmt"
	"strings"
	"time"
)

const repositoryProjectionSchema = `
CREATE TABLE IF NOT EXISTS repository_projection_state (
 id INTEGER PRIMARY KEY CHECK(id=1),
 cursor TEXT NOT NULL DEFAULT '',
 ready INTEGER NOT NULL,
 mode INTEGER NOT NULL DEFAULT 2
);
CREATE TABLE IF NOT EXISTS repository_terminal_stats (
 repo_key TEXT PRIMARY KEY,
 latest_id TEXT NOT NULL,
 latest_start DATETIME NOT NULL,
 latest_end DATETIME,
 latest_status TEXT NOT NULL,
 last_success DATETIME,
 total_runs INTEGER NOT NULL,
 success_runs INTEGER NOT NULL,
 failed_runs INTEGER NOT NULL
) WITHOUT ROWID;
INSERT OR IGNORE INTO repository_projection_state(id,ready)
 VALUES(1,NOT EXISTS(SELECT 1 FROM executions WHERE repo_key > ''));
`

const projectionColumns = `repo_key, latest_id, latest_start, latest_end, latest_status, last_success, total_runs, success_runs, failed_runs`
const terminalPredicate = `status NOT IN ('pending', 'running')`

// Compute one key from canonical history. The normal completion path uses a
// delta; only backfill and edits to existing terminal rows need this query.
func projectionKeyInsert(key string) string {
	return `INSERT INTO repository_terminal_stats (` + projectionColumns + `)
 SELECT e.repo_key,e.id,e.start_time,e.end_time,e.status,
   (SELECT end_time FROM executions WHERE repo_key=e.repo_key AND status='completed' ORDER BY end_time DESC LIMIT 1),
   n,ok,bad
 FROM executions AS e, (
   SELECT COUNT(*) n,COUNT(*) FILTER(WHERE status='completed') ok,COUNT(*) FILTER(WHERE status='failed') bad
   FROM executions WHERE repo_key=` + key + ` AND ` + terminalPredicate + `
 )
 WHERE e.repo_key=` + key + ` AND e.` + terminalPredicate + `
 ORDER BY e.start_time DESC,e.id DESC LIMIT 1;`
}

func projectionTracks(row string) string {
	return row + `.repo_key <> '' AND ` + row + `.` + terminalPredicate + `
 AND EXISTS(SELECT 1 FROM repository_projection_state
            WHERE id=1 AND mode<>0 AND (ready=1 OR ` + row + `.repo_key<=cursor))`
}

func projectionAddNew() string {
	const newer = `(excluded.latest_start,excluded.latest_id)>(latest_start,latest_id)`
	return `INSERT INTO repository_terminal_stats (` + projectionColumns + `)
 VALUES(NEW.repo_key,NEW.id,NEW.start_time,NEW.end_time,NEW.status,
   CASE WHEN NEW.status='completed' THEN NEW.end_time END,1,NEW.status='completed',NEW.status='failed')
 ON CONFLICT(repo_key) DO UPDATE SET
 latest_id=CASE WHEN ` + newer + ` THEN excluded.latest_id ELSE latest_id END,
 latest_start=CASE WHEN ` + newer + ` THEN excluded.latest_start ELSE latest_start END,
 latest_end=CASE WHEN ` + newer + ` THEN excluded.latest_end ELSE latest_end END,
 latest_status=CASE WHEN ` + newer + ` THEN excluded.latest_status ELSE latest_status END,
 last_success=CASE WHEN last_success IS NULL OR excluded.last_success>last_success THEN excluded.last_success ELSE last_success END,
 total_runs=total_runs+1,success_runs=success_runs+excluded.success_runs,failed_runs=failed_runs+excluded.failed_runs;`
}

func repositoryProjectionTriggers() string {
	const changed = `(OLD.id,OLD.repo_key,OLD.start_time,OLD.end_time,OLD.status) IS NOT (NEW.id,NEW.repo_key,NEW.start_time,NEW.end_time,NEW.status)`
	// Updates to terminal rows rebuild the old key from the post-write state. If
	// the new row is terminal under that same key, it was already counted there.
	recomputeOld := `DELETE FROM repository_terminal_stats WHERE repo_key=OLD.repo_key;` + projectionKeyInsert("OLD.repo_key")
	return `CREATE TRIGGER IF NOT EXISTS repo_terminal_insert AFTER INSERT ON executions
 WHEN ` + projectionTracks("NEW") + ` BEGIN ` + projectionAddNew() + ` END;
 CREATE TRIGGER IF NOT EXISTS repo_terminal_delete AFTER DELETE ON executions
 WHEN ` + projectionTracks("OLD") + ` BEGIN ` + recomputeOld + ` END;
 CREATE TRIGGER IF NOT EXISTS repo_terminal_update_old AFTER UPDATE OF id,repo_key,start_time,end_time,status ON executions
 WHEN ` + changed + ` AND ` + projectionTracks("OLD") + ` BEGIN ` + recomputeOld + ` END;
 CREATE TRIGGER IF NOT EXISTS repo_terminal_update_new AFTER UPDATE OF id,repo_key,start_time,end_time,status ON executions
 WHEN ` + changed + ` AND ` + projectionTracks("NEW") + ` AND (OLD.repo_key<>NEW.repo_key OR OLD.status IN ('pending','running'))
 BEGIN ` + projectionAddNew() + ` END;`
}

func installListReadSchema(d *DB) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// If any derived object was repaired (e.g. after maintenance), do not
	// trust an old ready marker or cursor for the rebuilt schema.
	var objects int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE
	 (type='table' AND name IN ('repository_projection_state','repository_terminal_stats')) OR
	 (type='trigger' AND name IN ('repo_terminal_insert','repo_terminal_delete','repo_terminal_update_old','repo_terminal_update_new'))`).Scan(&objects); err != nil {
		return err
	}
	// CREATE INDEX is indivisible. Build it once before the scheduler starts.
	if _, err = tx.Exec(`CREATE INDEX IF NOT EXISTS idx_executions_start ON executions(start_time DESC);` +
		repositoryProjectionSchema + repositoryProjectionTriggers()); err != nil {
		return err
	}
	if objects != 6 {
		if _, err := tx.Exec(`UPDATE repository_projection_state SET cursor='',
		 ready=NOT EXISTS(SELECT 1 FROM executions WHERE repo_key > '') WHERE id=1`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ConfigureRepositoryProjection rolls back just reading ("history"), or also
// maintenance ("off"). Re-enabling after off entails rebuilding from history.
func (d *DB) ConfigureRepositoryProjection(ctx context.Context, mode string) error {
	var v int
	switch mode {
	case "off":
		v = 0
	case "history":
		v = 1
	case "", "on":
		v = 2
	default:
		return fmt.Errorf("unknown repository projection mode %q (want on, history or off)", mode)
	}
	_, err := d.ExecContext(ctx, `UPDATE repository_projection_state SET mode=?,
  ready=CASE WHEN ?=0 THEN 0 ELSE ready END,
  cursor=CASE WHEN ?=0 THEN '' ELSE cursor END WHERE id=1 AND mode<>?`, v, v, v, v)
	return err
}

// BackfillRepositoryProjection leaves reads on history until the final batch
// commits. Each batch holds the writer for a limited number of keys and yields.
func (d *DB) BackfillRepositoryProjection(ctx context.Context) error {
	for {
		done, err := d.advanceRepositoryProjection(ctx, 32)
		if err != nil {
			return fmt.Errorf("backfill repository projection: %w", err)
		}
		if done {
			return nil
		}
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (d *DB) advanceRepositoryProjection(ctx context.Context, batch int) (bool, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// Acquire SQLite's writer before taking the read snapshot to serialize
	// cursor publication with concurrent transactions and the triggers.
	if _, err = tx.ExecContext(ctx, `UPDATE repository_projection_state SET cursor=cursor WHERE id=1`); err != nil {
		return false, err
	}
	var cursor string
	var ready bool
	var mode int
	if err = tx.QueryRowContext(ctx, `SELECT cursor,ready,mode FROM repository_projection_state WHERE id=1`).Scan(&cursor, &ready, &mode); err != nil {
		return false, err
	}
	if ready || mode == 0 {
		return true, nil
	}
	// Off invalidates old rows. Clear them before restarting at the beginning.
	if cursor == "" {
		if _, err = tx.ExecContext(ctx, `DELETE FROM repository_terminal_stats`); err != nil {
			return false, err
		}
	}
	rows, err := tx.QueryContext(ctx, `WITH RECURSIVE keys(k) AS (
  SELECT (SELECT repo_key FROM executions INDEXED BY idx_executions_repo_start WHERE repo_key>?1 ORDER BY repo_key LIMIT 1)
  UNION ALL
  SELECT (SELECT repo_key FROM executions INDEXED BY idx_executions_repo_start WHERE repo_key>keys.k ORDER BY repo_key LIMIT 1)
  FROM keys WHERE k IS NOT NULL LIMIT ?2
 ) SELECT k FROM keys WHERE k IS NOT NULL`, cursor, batch)
	if err != nil {
		return false, err
	}
	keys := make([]string, 0, batch)
	for rows.Next() {
		var key string
		if err = rows.Scan(&key); err != nil {
			rows.Close()
			return false, err
		}
		keys = append(keys, key)
	}
	if err = rows.Close(); err != nil {
		return false, err
	}
	if err = rows.Err(); err != nil {
		return false, err
	}
	stmt, err := tx.PrepareContext(ctx, projectionKeyInsert("?1"))
	if err != nil {
		return false, err
	}
	defer stmt.Close()
	for _, key := range keys {
		if _, err = stmt.ExecContext(ctx, key); err != nil {
			return false, err
		}
		cursor = key
	}
	ready = len(keys) < batch
	if _, err = tx.ExecContext(ctx, `UPDATE repository_projection_state SET cursor=?,ready=? WHERE id=1`, cursor, ready); err != nil {
		return false, err
	}
	return ready, tx.Commit()
}

// Preserve the raw timestamp and ID ordering of the historical SQLite query.
// Select last_success directly from its DATETIME column: aggregating it would
// lose the column type that lets the driver decode legacy timestamp strings.
const projectedRepositoryQuery = `WITH candidates AS (
 SELECT repo_key,latest_id,latest_start,latest_end,latest_status,total_runs,success_runs,failed_runs
 FROM repository_terminal_stats
 UNION ALL
 SELECT repo_key,id,start_time,end_time,status,1,0,0 FROM executions INDEXED BY idx_executions_status
 WHERE status IN ('pending','running') AND repo_key<>''
), merged AS (
 SELECT *,ROW_NUMBER() OVER (PARTITION BY repo_key ORDER BY latest_start DESC,latest_id DESC) AS ordinal,
  SUM(total_runs) OVER by_key AS total,SUM(success_runs) OVER by_key AS ok,SUM(failed_runs) OVER by_key AS bad
 FROM candidates WINDOW by_key AS (PARTITION BY repo_key)
)
SELECT m.latest_id,m.repo_key,m.latest_start,m.latest_end,m.latest_status,NULL,t.last_success,m.total,m.ok,m.bad,m.ok>0
FROM merged AS m LEFT JOIN repository_terminal_stats AS t ON t.repo_key=m.repo_key WHERE m.ordinal=1`

// Projected returns fast=false when the history fallback is required. The
// readiness check and the facts share a read snapshot.
func (r *RepositoryRunReader) Projected(ctx context.Context) (map[string]RepositoryRunStats, bool, error) {
	var use bool
	if err := r.tx.QueryRowContext(ctx, `SELECT ready=1 AND mode=2 FROM repository_projection_state WHERE id=1`).Scan(&use); err != nil {
		return nil, false, err
	}
	if !use {
		return nil, false, nil
	}
	result, err := queryRepositoryRunStats(ctx, r.tx, projectedRepositoryQuery)
	return result, true, err
}

// LatestErrors fetches display detail only for the visible executions.
func (r *RepositoryRunReader) LatestErrors(ctx context.Context, ids []string) (map[string]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := r.tx.QueryContext(ctx, `SELECT id,COALESCE(error_message,'') FROM executions WHERE id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages := make(map[string]string, len(ids))
	for rows.Next() {
		var id, message string
		if err := rows.Scan(&id, &message); err != nil {
			return nil, err
		}
		messages[id] = message
	}
	return messages, rows.Err()
}
