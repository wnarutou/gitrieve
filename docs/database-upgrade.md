# Server database upgrade

Keep the existing `server.dbPath` or Docker volume when upgrading. Do not
create a replacement database or copy execution rows by hand. A new install
creates all tables and indexes and starts with an empty, ready Repo summary.

## Upgrade an existing installation

1. Stop the old server cleanly, and back up the configured database. With the
   server stopped, use a SQLite-consistent backup (the SQLite `.backup` command
   is one option). Do not copy only the main file while a writer is running;
   committed changes may still be in the WAL. Keep the original backup until
   the upgrade is validated. Use only one server per database during the upgrade.
2. Start the new binary or container with the same `server.dbPath`. The startup
   schema update is additive; jobs, logs, and components are kept. Very old jobs
   that did not have `repo_key` remain visible in Jobs but are not matched to a
   repo by name. Allow time and disk headroom for the new SQLite indexes and
   the one-time build of exact Jobs status counts before the server starts
   listening. Build time and temporary and WAL space depend on the data and
   disk. The Jobs counts are then updated in the same transactions as the
   executions; existing Jobs text searches still match substrings.
3. Repo summary backfill runs in batches after startup while syncing is
   available. A committed progress marker allows it to resume after interruption.
   Repositories still works using a scoped query of the execution history
   until the last batch commits; then new requests use the summary automatically.
   Both paths read only configured repositories that match the search and
   descendants of matching configured organizations or users. No page refresh,
   polling, or manual migration is required to complete the backfill.

On upgrade, a ready or partially backfilled summary gains `repository_active_stats`
from the active execution index at startup without resetting terminal progress.
Triggers maintain active counts and the latest active run in the same transaction
as each execution change. The projected summary reads only the active and
terminal tables; visible rows may still fetch error details from history.

An optional read-only check, against a readable DB or a consistent snapshot:

```sql
SELECT ready, cursor, mode FROM repository_projection_state WHERE id = 1;
```

Normally `ready=1` and `mode=2` indicate the new read path is active. A repeated
backfill failure is logged; the old query remains available while it retries.

## Diagnose slow list requests

When a list is slow, capture the browser Network request for
`/api/repositories` or `/api/jobs` and the matching server access log line.
Compare the browser's **Waiting for server response (TTFB)** with the server
duration. If the Repo request is slow on the server, check the projection
state above and look for `Repository summary unavailable` or
`Repository summary backfill will retry` in the logs. Even `ready=1` and
`mode=2` can accompany a per-request fallback if reading the summary fails.
Record the database and `-wal` file sizes if investigating slow storage;
do not remove those files or clear history to diagnose the request.

Look for `Repository list timings` when page construction takes at least 500 ms,
fails, or falls back after a projection error. `path` distinguishes snapshot
acquisition failure (`snapshot`), projected reads (`projection`), ordinary
history reads (`history`), and projection errors followed by history (`fallback`).
Compare `catalog` (configuration and search scope), `snapshot_wait` (opening the
read transaction), `projection` (readiness and summary), `selection` (matching,
sorting and pagination), `hydrate` (visible row details), `history` (historical
lookup), and `counts` (historical page counts). `total` excludes JSON encoding
and network transfer.

## Roll back

Set `GITRIEVE_REPOSITORY_PROJECTION=history` and restart to use the old Repo
query while still maintaining the summary. Set it to `off` and restart to stop
both reading and maintaining the summary. Removing the override or setting
`on` enables it; moving from `off` rebuilds the summary from current history
before using it. The switches do not undo the Jobs indexes or status counts. They
are database-wide, not tab or request options.

The app uses ordinary INSERT/UPDATE/DELETE for history. When doing out-of-band
SQLite maintenance, prefer ordinary writes too. Do not disable triggers; if
history is restored, replaced, or changed by a tool that bypasses trigger
maintenance, restart once in `off` and then in `on` to rebuild. A full DB backup
and restore should preserve all tables and indexes together. Rolling back to
an older release ignores the summary; if that release or external maintenance
might have bypassed it, rebuild when returning to the new release.
