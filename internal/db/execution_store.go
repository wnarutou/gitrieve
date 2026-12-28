package db

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"time"
)

var monotonicTimeSuffix = regexp.MustCompile(` m=[+-][0-9]+(\.[0-9]+)?$`)

const interruptedExecutionMessage = "previous server process ended before completion"

// PendingExecution describes one execution and its component rows for atomic creation.
type PendingExecution struct {
	ID         string
	JobName    string
	RepoKey    string
	StartTime  time.Time
	Components []ComponentName
}

// CreatePendingExecutions creates a batch of pending executions and all of
// their component rows atomically.
func (d *DB) CreatePendingExecutions(ctx context.Context, executions []PendingExecution) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin create pending executions: %w", err)
	}
	defer tx.Rollback()

	for _, execution := range executions {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO executions (id, job_name, repo_key, start_time, status)
			VALUES (?, ?, ?, ?, ?)`,
			execution.ID, execution.JobName, execution.RepoKey, execution.StartTime, ComponentPending,
		); err != nil {
			return fmt.Errorf("create pending execution %q: %w", execution.ID, err)
		}
		for _, component := range execution.Components {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO execution_components (execution_id, component, status) VALUES (?, ?, ?)`,
				execution.ID, component, ComponentPending,
			); err != nil {
				return fmt.Errorf("create component %q for execution %q: %w", component, execution.ID, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit create pending executions: %w", err)
	}
	return nil
}

// DiscardPendingExecutions atomically removes an unaccepted batch that was
// committed but never published to the executor queue.
func (d *DB) DiscardPendingExecutions(ctx context.Context, executionIDs []string) error {
	if len(executionIDs) == 0 {
		return nil
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin discard pending executions: %w", err)
	}
	defer tx.Rollback()

	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(executionIDs)), ",")
	args := make([]interface{}, len(executionIDs))
	for i, executionID := range executionIDs {
		args[i] = executionID
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM execution_components WHERE execution_id IN (`+placeholders+`)`, args...,
	); err != nil {
		return fmt.Errorf("discard pending execution components: %w", err)
	}
	result, err := tx.ExecContext(ctx,
		`DELETE FROM executions WHERE status = 'pending' AND id IN (`+placeholders+`)`, args...,
	)
	if err != nil {
		return fmt.Errorf("discard pending executions: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("inspect discarded pending executions: %w", err)
	}
	if deleted != int64(len(executionIDs)) {
		return fmt.Errorf("expected %d pending execution rows, deleted %d", len(executionIDs), deleted)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit discard pending executions: %w", err)
	}
	return nil
}

// CreateComponents creates pending component records for an execution.
func (d *DB) CreateComponents(ctx context.Context, executionID string, components []ComponentName) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin create components: %w", err)
	}
	defer tx.Rollback()

	for _, component := range components {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO execution_components (execution_id, component, status) VALUES (?, ?, ?)`,
			executionID, component, ComponentPending,
		); err != nil {
			return fmt.Errorf("create component %q for execution %q: %w", component, executionID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit create components: %w", err)
	}
	return nil
}

// StartComponent marks a component as running at startedAt.
func (d *DB) StartComponent(ctx context.Context, executionID string, component ComponentName, startedAt time.Time) error {
	result, err := d.ExecContext(ctx, `
		UPDATE execution_components
		SET status = ?, start_time = ?, end_time = NULL, error_message = NULL
		WHERE execution_id = ? AND component = ? AND status = ?`,
		ComponentRunning, startedAt, executionID, component, ComponentPending,
	)
	if err != nil {
		return fmt.Errorf("start component %q for execution %q: %w", component, executionID, err)
	}
	return requireOneComponentRow(result, "start", executionID, component)
}

// FinishComponent records a component's terminal status and outcome details.
func (d *DB) FinishComponent(ctx context.Context, executionID string, component ComponentName, status ComponentStatus, finishedAt time.Time, errorMessage string) error {
	if !isTerminalComponentStatus(status) {
		return fmt.Errorf("finish component %q for execution %q: invalid terminal status %q", component, executionID, status)
	}

	result, err := d.ExecContext(ctx, `
		UPDATE execution_components
		SET status = ?, end_time = ?, error_message = ?
		WHERE execution_id = ? AND component = ? AND status IN (?, ?)`,
		status, finishedAt, errorMessage, executionID, component, ComponentPending, ComponentRunning,
	)
	if err != nil {
		return fmt.Errorf("finish component %q for execution %q: %w", component, executionID, err)
	}
	return requireOneComponentRow(result, "finish", executionID, component)
}

func isTerminalComponentStatus(status ComponentStatus) bool {
	switch status {
	case ComponentCompleted, ComponentFailed, ComponentSkipped, ComponentCancelled:
		return true
	default:
		return false
	}
}

func requireOneComponentRow(result sql.Result, action, executionID string, component ComponentName) error {
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s component %q for execution %q: inspect affected rows: %w", action, component, executionID, err)
	}
	if rows != 1 {
		return fmt.Errorf("%s component %q for execution %q: expected one pending or running row, updated %d", action, component, executionID, rows)
	}
	return nil
}

// ListComponents returns component execution records in display order.
func (d *DB) ListComponents(ctx context.Context, executionID string) ([]ComponentExecution, error) {
	rows, err := d.QueryContext(ctx, `
		SELECT id, execution_id, component, status, start_time, end_time, error_message
		FROM execution_components
		WHERE execution_id = ?
		ORDER BY CASE component
			WHEN 'code' THEN 1
			WHEN 'release' THEN 2
			WHEN 'issues' THEN 3
			WHEN 'wiki' THEN 4
			WHEN 'discussion' THEN 5
			ELSE 6
		END, id`, executionID)
	if err != nil {
		return nil, fmt.Errorf("list components for execution %q: %w", executionID, err)
	}
	defer rows.Close()

	components := make([]ComponentExecution, 0)
	for rows.Next() {
		var (
			component ComponentExecution
			startTime sql.NullTime
			endTime   sql.NullTime
			errorText sql.NullString
		)
		if err := rows.Scan(
			&component.ID,
			&component.ExecutionID,
			&component.Component,
			&component.Status,
			&startTime,
			&endTime,
			&errorText,
		); err != nil {
			return nil, fmt.Errorf("scan component for execution %q: %w", executionID, err)
		}
		if startTime.Valid {
			component.StartTime = &startTime.Time
		}
		if endTime.Valid {
			component.EndTime = &endTime.Time
		}
		if errorText.Valid {
			component.ErrorMessage = errorText.String
		}
		components = append(components, component)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate components for execution %q: %w", executionID, err)
	}
	return components, nil
}

// ExecutionExists reports whether an execution ID is known.
func (d *DB) ExecutionExists(ctx context.Context, executionID string) (bool, error) {
	var exists bool
	if err := d.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM executions WHERE id = ?)`, executionID,
	).Scan(&exists); err != nil {
		return false, fmt.Errorf("check execution %q: %w", executionID, err)
	}
	return exists, nil
}

// ActiveExecutionExists reports whether a repository has a pending or running execution.
func (d *DB) ActiveExecutionExists(ctx context.Context, repoKey string) (bool, error) {
	var exists bool
	if err := d.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM executions
			WHERE repo_key = ? AND status IN ('pending', 'running')
		)`, repoKey,
	).Scan(&exists); err != nil {
		return false, fmt.Errorf("check active execution for repository %q: %w", repoKey, err)
	}
	return exists, nil
}

const repositoryLatestRunColumns = `
	SELECT latest.id, latest.repo_key, latest.start_time, latest.end_time,
	       latest.status, latest.error_message,
	       (
		       SELECT successful.end_time
		       FROM executions AS successful INDEXED BY idx_executions_repo_status_end
		       WHERE successful.repo_key = keys.repo_key
		         AND successful.status = 'completed'
		       ORDER BY successful.end_time DESC
		       LIMIT 1
	       ) AS last_success`

const repositoryLatestRunJoin = `
	JOIN executions AS latest ON latest.rowid = (
		SELECT recent.rowid
		FROM executions AS recent INDEXED BY idx_executions_repo_start
		WHERE recent.repo_key = keys.repo_key
		ORDER BY recent.start_time DESC, recent.id DESC
		LIMIT 1
	)`

const repositoryFullRunStatsQuery = `
	WITH totals AS (
		SELECT repo_key,
		       COUNT(*) AS total_runs,
		       COALESCE(SUM(status = 'completed'), 0) AS success_runs,
		       COALESCE(SUM(status = 'failed'), 0) AS failed_runs
		FROM executions INDEXED BY idx_executions_repo_status_end
		WHERE repo_key <> ''
		GROUP BY repo_key
	)` + repositoryLatestRunColumns + `,
	       keys.total_runs, keys.success_runs, keys.failed_runs, keys.success_runs > 0
	FROM totals AS keys` + repositoryLatestRunJoin

// Seek directly to the next distinct key instead of using DISTINCT or GROUP BY,
// which would visit every historical index entry. The NULL seed/terminator is
// excluded, as are executions with an empty key (e.g. a backup restore).
const repositoryRunStatsQuery = `
	WITH RECURSIVE repo_keys(repo_key) AS (
		SELECT (
			SELECT first_key.repo_key
			FROM executions AS first_key INDEXED BY idx_executions_repo_start
			WHERE first_key.repo_key > ''
			ORDER BY first_key.repo_key
			LIMIT 1
		)
		UNION ALL
		SELECT (
			SELECT next_key.repo_key
			FROM executions AS next_key INDEXED BY idx_executions_repo_start
			WHERE next_key.repo_key > previous.repo_key
			ORDER BY next_key.repo_key
			LIMIT 1
		)
		FROM repo_keys AS previous
		WHERE previous.repo_key IS NOT NULL
	)` + repositoryLatestStatsSelect

const repositoryLatestStatsSelect = repositoryLatestRunColumns + `, 0, 0, 0,
	       EXISTS (
		       SELECT 1
		       FROM executions AS completed_run INDEXED BY idx_executions_repo_status_end
		       WHERE completed_run.repo_key = keys.repo_key AND completed_run.status = 'completed'
	       )
	FROM repo_keys AS keys` + repositoryLatestRunJoin + `
	WHERE keys.repo_key IS NOT NULL`

// For each watched group, keep the same seek-to-next-key algorithm as the
// unscoped fallback, but stop at the end of the group's binary prefix range.
const historicalGroupKeys = `member_keys(repo_key, upper_key) AS (
	SELECT (
		SELECT repo_key FROM executions INDEXED BY idx_executions_repo_start
		WHERE repo_key >= g.value || '/' AND repo_key < g.value || '0'
		ORDER BY repo_key LIMIT 1
	), g.value || '0' FROM json_each(?2) AS g
	UNION ALL
	SELECT (
		SELECT repo_key FROM executions INDEXED BY idx_executions_repo_start
		WHERE repo_key > m.repo_key AND repo_key < m.upper_key
		ORDER BY repo_key LIMIT 1
	), m.upper_key FROM member_keys AS m WHERE m.repo_key IS NOT NULL
), `

// RepositoryRunStats loads the latest execution and cumulative outcome counts
// for every repository key in one indexed query.
func (d *DB) RepositoryRunStats(ctx context.Context) (map[string]RepositoryRunStats, error) {
	return queryRepositoryRunStats(ctx, d, repositoryFullRunStatsQuery)
}

// RepositoryRunReader loads overview facts and page counts from one snapshot.
// It is only valid during the callback passed to ReadRepositoryRuns.
type RepositoryRunReader struct {
	tx *sql.Tx
}

func (d *DB) ReadRepositoryRuns(ctx context.Context, read func(*RepositoryRunReader) error) error {
	return d.ReadSnapshot(ctx, func(tx *sql.Tx) error {
		return read(&RepositoryRunReader{tx: tx})
	})
}

// Latest loads the fields needed for global health, filters and sorting,
// leaving cumulative counts unset.
func (r *RepositoryRunReader) Latest(ctx context.Context) (map[string]RepositoryRunStats, error) {
	return queryRepositoryRunStats(ctx, r.tx, repositoryRunStatsQuery)
}

// LatestFor applies the configured scope even when the projection is not ready.
func (r *RepositoryRunReader) LatestFor(ctx context.Context, scope RepositoryRunScope) (map[string]RepositoryRunStats, error) {
	if len(scope.Keys) == 0 && len(scope.Groups) == 0 {
		return nil, nil
	}
	args, err := scope.queryArgs()
	if err != nil {
		return nil, err
	}
	prefix, keys := `WITH RECURSIVE `, exactRepositoryKeys
	if len(scope.Groups) != 0 {
		prefix += historicalGroupKeys
		keys += ` UNION SELECT repo_key FROM member_keys WHERE repo_key IS NOT NULL`
	}
	query := prefix + `repo_keys(repo_key) AS (` + keys + `) ` + repositoryLatestStatsSelect
	return queryRepositoryRunStats(ctx, r.tx, query, args...)
}

func (r *RepositoryRunReader) Counts(ctx context.Context, key string, descendants bool) (total, success, failed int64, err error) {
	if key == "" {
		return 0, 0, 0, nil
	}
	query, args := repositoryRunCountsQuery(key, descendants)
	err = r.tx.QueryRowContext(ctx, query, args...).Scan(&total, &success, &failed)
	if err != nil {
		err = fmt.Errorf("query repository run counts for %q: %w", key, err)
	}
	return
}

func repositoryRunCountsQuery(key string, descendants bool) (string, []any) {
	const counts = `
		SELECT COUNT(*),
		       COUNT(*) FILTER (WHERE status = 'completed'),
		       COUNT(*) FILTER (WHERE status = 'failed')
		FROM executions AS history INDEXED BY idx_executions_repo_status_end`
	if descendants {
		// In the repo_key index's binary ordering, "0" immediately follows "/".
		return counts + ` WHERE repo_key >= ? AND repo_key < ?`, []any{key + "/", key + "0"}
	}
	return counts + ` WHERE repo_key = ?`, []any{key}
}

func queryRepositoryRunStats(ctx context.Context, source interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, query string, args ...any) (map[string]RepositoryRunStats, error) {
	rows, err := source.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query repository run stats: %w", err)
	}
	defer rows.Close()

	stats := make(map[string]RepositoryRunStats)
	for rows.Next() {
		var (
			key            string
			latest         RepositoryRunStats
			latestEnd      sql.NullTime
			latestError    sql.NullString
			lastSuccessRaw interface{}
		)
		if err := rows.Scan(
			&latest.LatestExecutionID,
			&key,
			&latest.LatestStart,
			&latestEnd,
			&latest.LatestStatus,
			&latestError,
			&lastSuccessRaw,
			&latest.TotalRuns,
			&latest.SuccessRuns,
			&latest.FailedRuns,
			&latest.HasSuccess,
		); err != nil {
			return nil, fmt.Errorf("scan repository run stats: %w", err)
		}
		if latestEnd.Valid {
			end := latestEnd.Time
			latest.LatestEnd = &end
		}
		if latestError.Valid {
			latest.LatestError = latestError.String
		}
		lastSuccess, err := nullableAggregateTime(lastSuccessRaw)
		if err != nil {
			return nil, fmt.Errorf("scan last success for repository %q: %w", key, err)
		}
		latest.LastSuccess = lastSuccess
		stats[key] = latest
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate repository run stats: %w", err)
	}
	return stats, nil
}

func nullableAggregateTime(value interface{}) (*time.Time, error) {
	if value == nil {
		return nil, nil
	}
	if parsed, ok := value.(time.Time); ok {
		return &parsed, nil
	}

	var raw string
	switch value := value.(type) {
	case string:
		raw = value
	case []byte:
		raw = string(value)
	default:
		return nil, fmt.Errorf("unsupported timestamp type %T", value)
	}
	// SQLite aggregate expressions lose the DATETIME column type that normally
	// lets the driver scan directly into time.Time. A Go time.Time persisted by
	// the driver can retain its optional monotonic annotation in that text form;
	// it is not part of a wall-clock timestamp and time.Parse cannot read it.
	if suffix := monotonicTimeSuffix.FindStringIndex(raw); suffix != nil {
		raw = raw[:suffix[0]]
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05.999999999-07:00",
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999",
	} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return &parsed, nil
		}
	}
	return nil, fmt.Errorf("unsupported timestamp %q", raw)
}

// ReconcileInterrupted marks executions and component rows left active by a
// previous server process as failed.
func (d *DB) ReconcileInterrupted(ctx context.Context, now time.Time) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin interrupted execution reconciliation: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `
		UPDATE execution_components
		SET status = 'failed', end_time = ?, error_message = ?
		WHERE status IN ('pending', 'running')`, now, interruptedExecutionMessage); err != nil {
		return fmt.Errorf("reconcile active component executions: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE executions
		SET status = 'failed', end_time = ?, error_message = ?
		WHERE status IN ('pending', 'running')`, now, interruptedExecutionMessage); err != nil {
		return fmt.Errorf("reconcile active executions: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit interrupted execution reconciliation: %w", err)
	}
	return nil
}
