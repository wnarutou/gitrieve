package db

import (
	"context"
	"database/sql"
	"encoding/json"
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
CREATE TABLE IF NOT EXISTS repository_active_stats (
 repo_key TEXT PRIMARY KEY,
 active_count INTEGER NOT NULL,
 latest_id TEXT NOT NULL,
 latest_status TEXT NOT NULL,
 latest_start DATETIME NOT NULL,
 latest_end DATETIME
) WITHOUT ROWID;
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
const activeRepositoryPredicate = `repo_key <> '' AND status IN ('pending','running')`

// Active keys are maintained independently of the terminal backfill cursor.
// Only use rowid inside this statement; execution IDs remain the durable keys.
func refreshActiveStats(key string) string {
	where := ""
	filter := " WHERE " + activeRepositoryPredicate
	if key != "" {
		where = " WHERE repo_key=" + key
		filter += " AND repo_key=" + key
	}
	return `DELETE FROM repository_active_stats` + where + `;
 INSERT INTO repository_active_stats(repo_key,active_count,latest_id,latest_status,latest_start,latest_end)
 SELECT k.repo_key,k.n,a.id,a.status,a.start_time,a.end_time FROM (
   SELECT repo_key,COUNT(*) n FROM executions INDEXED BY idx_executions_active_repo_start
   ` + filter + ` GROUP BY repo_key
 ) k JOIN executions a ON a.rowid=(
   SELECT rowid FROM executions INDEXED BY idx_executions_active_repo_start
   WHERE repo_key=k.repo_key AND ` + activeRepositoryPredicate + `
   ORDER BY start_time DESC,id DESC LIMIT 1);`
}

func activeProjectionTriggers() string {
	const enabled = `EXISTS(SELECT 1 FROM repository_projection_state WHERE id=1 AND mode<>0)`
	const oldActive = `OLD.repo_key<>'' AND OLD.status IN ('pending','running')`
	const newActive = `NEW.repo_key<>'' AND NEW.status IN ('pending','running')`
	oldKey, newKey := refreshActiveStats("OLD.repo_key"), refreshActiveStats("NEW.repo_key")
	// A same-key active-to-active update is already covered by the old key.
	return `CREATE TRIGGER IF NOT EXISTS repo_active_insert AFTER INSERT ON executions
 WHEN ` + newActive + ` AND ` + enabled + ` BEGIN ` + newKey + ` END;
 CREATE TRIGGER IF NOT EXISTS repo_active_delete AFTER DELETE ON executions
 WHEN ` + oldActive + ` AND ` + enabled + ` BEGIN ` + oldKey + ` END;
 CREATE TRIGGER IF NOT EXISTS repo_active_update_old AFTER UPDATE OF id,repo_key,start_time,end_time,status ON executions
 WHEN ` + oldActive + ` AND ` + enabled + ` BEGIN ` + oldKey + ` END;
 CREATE TRIGGER IF NOT EXISTS repo_active_update_new AFTER UPDATE OF id,repo_key,start_time,end_time,status ON executions
 WHEN ` + newActive + ` AND (OLD.repo_key<>NEW.repo_key OR OLD.status NOT IN ('pending','running'))
 AND ` + enabled + ` BEGIN ` + newKey + ` END;`
}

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
	var activeObjects int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE
	 (type='table' AND name='repository_active_stats') OR
	 (type='trigger' AND name IN ('repo_active_insert','repo_active_delete','repo_active_update_old','repo_active_update_new'))`).Scan(&activeObjects); err != nil {
		return err
	}
	// CREATE INDEX is indivisible. Build new indexes before the scheduler starts.
	if _, err = tx.Exec(`CREATE INDEX IF NOT EXISTS idx_executions_start ON executions(start_time DESC);` +
		`CREATE INDEX IF NOT EXISTS idx_executions_status_start ON executions(status, start_time DESC);` +
		`CREATE INDEX IF NOT EXISTS idx_executions_active_repo_start ON executions(repo_key, start_time DESC, id DESC) WHERE ` + activeRepositoryPredicate + `;` +
		repositoryProjectionSchema + repositoryProjectionTriggers() + activeProjectionTriggers()); err != nil {
		return err
	}
	if err := installJobCountSchema(tx); err != nil {
		return fmt.Errorf("install job counts: %w", err)
	}
	if objects != 6 {
		if _, err := tx.Exec(`UPDATE repository_projection_state SET cursor='',
		 ready=NOT EXISTS(SELECT 1 FROM executions WHERE repo_key > '') WHERE id=1`); err != nil {
			return err
		}
	}
	// Upgrade a ready or partially backfilled database without resetting its
	// terminal cursor. A fresh backfill rebuilds active keys in its first batch.
	if activeObjects != 5 {
		var rebuild bool
		if err := tx.QueryRow(`SELECT mode<>0 AND (ready=1 OR cursor<>'') FROM repository_projection_state WHERE id=1`).Scan(&rebuild); err != nil {
			return err
		}
		if rebuild {
			if _, err := tx.Exec(refreshActiveStats("")); err != nil {
				return fmt.Errorf("install active repository stats: %w", err)
			}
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
		if _, err = tx.ExecContext(ctx, `DELETE FROM repository_terminal_stats;`+refreshActiveStats("")); err != nil {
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

// RepositoryRunScope identifies direct repositories and organization/user
// roots. A group includes historical descendants, not the root's own runs.
// A nil scope selects all keys; an empty scope selects none.
type RepositoryRunScope struct {
	Keys   []string
	Groups []string
}

const allProjectedKeys = `SELECT repo_key FROM repository_terminal_stats
 UNION SELECT repo_key FROM repository_active_stats`
const exactRepositoryKeys = `SELECT value FROM json_each(?1) WHERE value <> ''`
const groupProjectedKeys = `
 UNION SELECT t.repo_key FROM json_each(?2) AS g CROSS JOIN repository_terminal_stats AS t
  WHERE t.repo_key >= g.value || '/' AND t.repo_key < g.value || '0'
 UNION SELECT a.repo_key FROM json_each(?2) AS g CROSS JOIN repository_active_stats AS a
  WHERE a.repo_key >= g.value || '/' AND a.repo_key < g.value || '0'`

// Compare raw timestamps and IDs in SQLite, but read DATETIME columns directly
// so the driver still decodes legacy timestamp strings. Count even older active runs.
const activeIsLatest = `a.repo_key IS NOT NULL AND (t.repo_key IS NULL OR (a.latest_start,a.latest_id) > (t.latest_start,t.latest_id))`
const projectedRepositorySelect = `
SELECT k.repo_key, CASE WHEN ` + activeIsLatest + ` THEN a.latest_id ELSE t.latest_id END,
 CASE WHEN ` + activeIsLatest + ` THEN a.latest_status ELSE t.latest_status END,
 t.latest_start,t.latest_end,a.latest_start,a.latest_end,` + activeIsLatest + `,t.last_success,
 COALESCE(t.total_runs,0) + COALESCE(a.active_count,0),
 COALESCE(t.success_runs,0),COALESCE(t.failed_runs,0)
FROM wanted AS k
LEFT JOIN repository_terminal_stats AS t ON t.repo_key=k.repo_key
LEFT JOIN repository_active_stats AS a ON a.repo_key=k.repo_key
WHERE t.repo_key IS NOT NULL OR a.repo_key IS NOT NULL`

// Projected returns fast=false when the history fallback is required. The
// readiness check and the facts share a read snapshot.
func (r *RepositoryRunReader) Projected(ctx context.Context, scope *RepositoryRunScope) (map[string]RepositoryRunStats, bool, error) {
	var use bool
	if err := r.tx.QueryRowContext(ctx, `SELECT ready=1 AND mode=2 FROM repository_projection_state WHERE id=1`).Scan(&use); err != nil {
		return nil, false, err
	}
	if !use {
		return nil, false, nil
	}
	if scope != nil && len(scope.Keys) == 0 && len(scope.Groups) == 0 {
		return nil, true, nil
	}
	stats, err := r.queryProjected(ctx, scope)
	return stats, true, err
}

func (r *RepositoryRunReader) queryProjected(ctx context.Context, scope *RepositoryRunScope) (map[string]RepositoryRunStats, error) {
	keysQuery := allProjectedKeys
	var args []any
	if scope != nil {
		var err error
		args, err = scope.queryArgs()
		if err != nil {
			return nil, err
		}
		keysQuery = exactRepositoryKeys
		if len(scope.Groups) != 0 {
			keysQuery += groupProjectedKeys
		}
	}
	rows, err := r.tx.QueryContext(ctx, `WITH wanted(repo_key) AS (`+keysQuery+`) `+projectedRepositorySelect, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stats := make(map[string]RepositoryRunStats)
	for rows.Next() {
		var key string
		var latest RepositoryRunStats
		var terminalStart, terminalEnd, activeStart, activeEnd, lastSuccess any
		var activeWins bool
		if err := rows.Scan(&key, &latest.LatestExecutionID, &latest.LatestStatus,
			&terminalStart, &terminalEnd, &activeStart, &activeEnd, &activeWins, &lastSuccess,
			&latest.TotalRuns, &latest.SuccessRuns, &latest.FailedRuns); err != nil {
			return nil, err
		}
		start, end := terminalStart, terminalEnd
		if activeWins {
			start, end = activeStart, activeEnd
		}
		var ok bool
		if latest.LatestStart, ok = start.(time.Time); !ok {
			return nil, fmt.Errorf("invalid latest start time type %T for repository %q", start, key)
		}
		var latestEnd sql.NullTime
		if err := latestEnd.Scan(end); err != nil {
			return nil, fmt.Errorf("scan latest end time for repository %q: %w", key, err)
		}
		if latestEnd.Valid {
			latest.LatestEnd = &latestEnd.Time
		}
		latest.LastSuccess, err = nullableAggregateTime(lastSuccess)
		if err != nil {
			return nil, fmt.Errorf("scan last success for repository %q: %w", key, err)
		}
		latest.HasSuccess = latest.SuccessRuns > 0
		stats[key] = latest
	}
	return stats, rows.Err()
}

func (s RepositoryRunScope) queryArgs() ([]any, error) {
	// JSON arrays keep the statement size and binding count fixed even
	// for configurations with thousands of watched repositories.
	keys, err := json.Marshal(s.Keys)
	if err != nil {
		return nil, err
	}
	args := []any{string(keys)}
	if len(s.Groups) != 0 {
		groups, err := json.Marshal(s.Groups)
		if err != nil {
			return nil, err
		}
		args = append(args, string(groups))
	}
	return args, nil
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
