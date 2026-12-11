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
   repo by name. Allow time and disk headroom for one SQLite index build for Jobs
   before the server starts listening. On the 600,000-row lab fixture the time
   index was about 16 MiB; temporary and WAL space and build time depend on the
   real data and disk. Do not copy that size estimate into a production quota.
3. Repo summary backfill runs in batches after startup while syncing is
   available. A committed progress marker allows it to resume after interruption.
   Repositories still works using the original query until the last batch
   commits; then new requests use the summary automatically. No page refresh,
   polling, or manual migration is required to complete the backfill.

An optional read-only check, against a readable DB or a consistent snapshot:

```sql
SELECT ready, cursor, mode FROM repository_projection_state WHERE id = 1;
```

Normally `ready=1` and `mode=2` indicate the new read path is active. A repeated
backfill failure is logged; the old query remains available while it retries.

## Roll back

Set `GITRIEVE_REPOSITORY_PROJECTION=history` and restart to use the old Repo
query while still maintaining the summary. Set it to `off` and restart to stop
both reading and maintaining the summary. Removing the override or setting
`on` enables it; moving from `off` rebuilds the summary from current history
before using it. The switches do not undo the additive Jobs time index. They
are database-wide, not tab or request options.

The app uses ordinary INSERT/UPDATE/DELETE for history. When doing out-of-band
SQLite maintenance, prefer ordinary writes too. Do not disable triggers; if
history is restored, replaced, or changed by a tool that bypasses trigger
maintenance, restart once in `off` and then in `on` to rebuild. A full DB backup
and restore should preserve all tables and indexes together. Rolling back to
an older release ignores the summary; if that release or external maintenance
might have bypassed it, rebuild when returning to the new release.
