# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

**gitrieve** is a Go-based tool for archiving repositories from any Git server (GitHub, etc.) to local file storage. It supports scheduling via cron, downloading repository metadata (releases, issues, wiki, discussions), and storing to the local filesystem.

## Build & Development

```bash
# Build
go build -o gitrieve main.go

# Run
./gitrieve -c config.yaml
./gitrieve              # uses config.yaml by default

# Commands
./gitrieve run          # archive all repos in config
./gitrieve repository <name>  # archive single repo
./gitrieve restore <name>     # restore local caches from storage backups
./gitrieve release <name>     # download release assets
./gitrieve daemon       # run cron schedules without the Web UI/API
./gitrieve server       # run Web UI/API and cron schedules together

# Release (tagged pushes only)
# Uses GoReleaser; builds multi-arch binaries and Docker image
```

## Architecture

### Directory Structure
- `cmd/` - Cobra CLI commands (root, run, repository, restore, daemon, release, issue, wiki, discussion)
- `internal/` - Core logic organized by domain:
  - `config/` - Viper-based configuration loading
  - `repository/` - Git cloning/fetching logic
  - `scm/` - SCM abstraction (currently GitHub via `githubv4`/`go-github`)
  - `storage/` - Local file storage
  - `typedef/` - Shared types (Repository, Storage, MultiStorage)
  - `ui/` - Terminal output helpers

### Key Patterns
- Configuration initialized via `cobra.OnInitialize(config.Init)` in root.go
- Config parsed into `Config` struct with `Repository[]`, `Storage[]`, and global settings
- Storage backends selected by name reference in repository config
- Daemon and server modes use `gocron/v2` for scheduled jobs
- Archives stream through Go's `archive/tar` and `compress/gzip` into temporary
  disk files beside each source directory. Close the returned archive to remove
  it. Rewind it before each storage destination; never materialize it as `[]byte`.
- File storage stages streamed writes beside the destination, syncs and closes
  them, then renames over the old file. Never delete/truncate an old archive
  before its replacement succeeds. Preserve cancellation and cleanup errors.

### Concurrency: cross-process per-repo locks
Same repo + same component syncs are serialized across goroutines AND processes
by `internal/lock` — a per-key in-process semaphore plus a `gofrs/flock` advisory
file lock on `.gitrieve/locks/<host>/<owner>/<repo>/<component>.lock`. Covers
code/wiki/issue/discussion/release. The lock is per-host and per-working-directory:
multi-host writes to shared storage (e.g. two machines writing one network filesystem) are
not guarded. Lock files are never deleted.

### Server repository sync health

`executions` remains the historical source of truth. The Repositories list
reads the per-key terminal projection plus active executions from one read
snapshot. Check the projection readiness marker in the same snapshot; during
backfill or operator rollback use the historical indexed query and page counts.
Scope both paths to search-matching configuration keys and group descendants.
Do not cache time-dependent health. Jobs without text search gets exact counts
from transactional status counters in the same snapshot as its page rows.
Keep the 6,000 repositories × 100 executions benchmarks and old/new response
parity tests. See [database upgrade](docs/database-upgrade.md).

Server cron, `POST /api/jobs`, and `POST /api/jobs/bulk` all enqueue through the
same `Executor`. `cocurrencyNum` (intentional legacy spelling) caps actual
running work, not just scheduler callbacks. Pending and running work must remain
cancellable, and a repository with an active execution must not be enqueued a
second time. Startup reconciles orphaned pending/running executions and active
component rows to failed.

Overall `completed` means every enabled component is `completed` or `skipped`.
Any enabled component failure makes the execution `failed`, but ordinary
failure does not prevent later enabled components from running. A skip is only
for a recognizable unsupported capability, never for permission, network,
storage, parsing, or rate-limit errors. Historical executions may legitimately
have no component rows.

Repository health precedence is never-synced, stuck, active pending/running,
failed/cancelled, overdue, then healthy. Keep last attempt separate from last
success, and compute summary counts across all search matches before health/
diagnostic filters and pagination. Bulk retry must recompute and confirm the
current eligible count, then account for partial outcomes.

The Repositories page `Restore from backup` action is a one-time maintenance
workflow: it scans a configured file storage tree for archives, not configured
repositories or execution history. It must use an empty `repo_key` so restore
jobs never change repository last-success or health state, and completion must
not auto-refresh the page.

Restore treats a Git cache as valid only when the required `.git` structure is
present, the repository opens, and a present HEAD resolves to a readable
commit. Issue/discussion caches carry completion metadata so an empty cache can
be distinguished from a partial directory. New archives write SHA-256 sidecars
that restores verify when present, while legacy archives without sidecars stay
supported.

Stuck classification applies when the latest execution has remained either
`pending` or `running` beyond `syncStuckThreshold`; do not narrow it to only
running work.

**Critical UI invariant:** the Repositories page refreshes only on an explicit
user request. Never add polling, timer-triggered reloads, or SSE-completion
reloads for this page.

### Deletion-safe sync (critical invariant — do not regress)
A core design goal: **once code and history are pulled locally, a sync must never delete them**, even when the upstream repo is taken down, DMCA-disabled, deleted, made private, or replaced with a single README. This makes gitrieve a true archive/backup tool, not a mirror. When modifying `internal/repository/repository.go` (`Sync`), preserve these guarantees:

- **Remote unreachable → early exit.** `syncBranches` lists the remote before changing refs. Network, permission, storage and unexplained reference failures return before archive upload or cache cleanup. Confirmed upstream-deleted branches, including a reachable upstream with no remaining branches, are logged at info level and skipped while cached history is retained. Missing-ref recovery retries only surviving paths from the examined fetch plan. A failed fetch may leave additive archive refs or relocated tracking names, but their old history stays reachable. Do NOT move cleanup before fetch or swallow other fetch errors to continue.
- **Local branches are added, never deleted.** Upstream-deleted local branches remain unchanged. New branches that collide with an existing local branch path use a stable `gitrieve-<hash>` alias with the original upstream recorded in Git branch configuration.
- **Fast-forward merge, never reset.** Default-branch updates merge already-fetched tips with `Repository.Merge(FastForwardMerge)`; non-default branches use `updateArchivedBranch` to prove ancestry before updating refs, retaining the same fast-forward-only rule as `w.Pull` without its extra network fetch. A force-push may move `origin/*` tracking refs, but never force-moves existing local branches. Checkout refreshes the working tree after a successful merge.
- **Old commits retained by permanent refs.** Before and after fetch, origin tracking tips are pinned under `refs/gitrieve/archive/`. Only a tracking ref whose path conflicts with an incoming branch may be removed, after its archive ref has been written and verified; unrelated stale refs stay in place. This also protects branches when `allBranches: false`. Archive refs are never pruned automatically.
- **Interrupted uploads retry.** `.git/gitrieve-sync-pending` is set before reference changes and cleared only after a successful sync and all configured archive writes. An up-to-date fetch must not skip publishing pending history.

- **Only materialize the default branch.** Non-default branches are archived as Git refs and objects without checkout, so filenames that exceed host filesystem limits do not break the backup. A cache left on another branch by a failed checkout must return to the default branch and produce an archive on retry.
- **Preserve symlink targets.** Fresh clones and cached worktrees use `newManagedWorktreeFS`, including child filesystems. Do not restore the default ChrootOS: it rewrites absolute targets and makes go-git report false modifications. Recovery must unlink a symlink itself, never the file it points at; this also lets existing caches recover without deleting `.git`.

See `docs/git-history-preservation.md` for archive reference encoding and recovery.

Recommended-for-recoverability config: `allBranches: true` (pull every branch's commits) and `useCache: true` (keep the local `.git` cache across syncs; otherwise the working dir is removed at the end of each sync).

Known limitation (not yet a regression to fix unless asked): archiving writes a fixed filename (e.g. `repo.tar.gz`) and overwrites any prior archive at the same path. If the upstream is still reachable but its default branch was rewritten to a single README, the new snapshot replaces the previous normal one at that path. Local cached code/history is still safe, but distinct historical snapshots need separate copies under versioned archive paths.

### Configuration Schema
```yaml
repository:
  - name: <id>
    url: <host/owner/repo>        # OR use orgName + type: user/org
    cron: "<cron expression>"
    storage: [<storage names>]
    useCache: true/false
    allBranches: true/false
    depth: <int, 0=all>
    downloadReleases/Issues/Wiki/Discussion: true/false

storage:
  - name: <id>
    type: file
    path: <local path>

githubToken: <token>
cocurrencyNum: <int>
releaseSizeLimit: <bytes>
releaseNumLimit: <count>
retryMaxCount: <int, default 3>    # per-call max retries on rate-limit/5xx/network errors
retryBaseDelay: <duration, default 5s>  # exponential-backoff base (doubles per retry)
githubApiConcurrency: <uint, default 2>
githubMinRequestInterval: <duration, default 200ms>
githubLowRemainingThreshold: <int, default 100>
githubScheduleJitter: <duration, default 30s; 0s disables daemon staggering>
syncOverdueGrace: <duration, default 30m>
syncStuckThreshold: <duration, default 24h>
```

## Testing

Go tests live alongside the code they test as `_test.go` files (e.g. `internal/retry/retry_test.go`, `internal/lock/lock_test.go`), following Go conventions. Run the full Go and web suite with `make test`; the underlying commands are `go test ./...` and `node --test web/main.test.cjs web/tests/*.test.js`.
