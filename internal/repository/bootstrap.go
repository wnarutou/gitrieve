package repository

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	configformat "github.com/go-git/go-git/v5/plumbing/format/config"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/wnarutou/gitrieve/internal/ui"
)

const (
	bootstrapSuffix             = "-bootstrap"
	bootstrapSeed               = "gitrieve-bootstrap-seed"
	bootstrapRefs               = "gitrieve-bootstrap-refs"
	bootstrapRemote             = "gitrieve-bootstrap"
	bootstrapHistoryGrowthAfter = 2
)

type bootstrapRunner func(ctx context.Context, dir string, args ...string) (string, error)
type bootstrapHistoryRunner func(ctx context.Context, dir string, depth int, args func(int) []string) (usedDepth int, interrupted bool, err error)

// bootstrapClone uses native Git while the unpublished repository is shallow
// or missing blobs. The managed checkout takes over only after verification.
func bootstrapClone(ctx context.Context, target, remoteURL string, batch int, accounts *gitAccounts) error {
	if _, err := exec.LookPath("git"); err != nil {
		return fmt.Errorf("cloneBatchSize requires native Git on PATH: %w", err)
	}
	return batchedClone(ctx, target, remoteURL, batch, nativeGitRunner(accounts, "initial clone batch"),
		nativeBootstrapHistoryRunner(accounts, runBootstrapGit))
}

func nativeGitRunner(accounts *gitAccounts, phase string) bootstrapRunner {
	return func(ctx context.Context, dir string, args ...string) (string, error) {
		command := bootstrapCommand(args)
		if command != "fetch" && command != "ls-remote" {
			return runBootstrapGit(ctx, dir, nil, args...)
		}
		var output string
		err := accounts.do(ctx, func(auth transport.AuthMethod) error {
			operation := func() error {
				var err error
				output, err = runBootstrapGit(ctx, dir, auth, args...)
				return err
			}
			if command == "fetch" && bootstrapObjectCount(args) > 1 {
				// Split an interrupted object batch rather than downloading the
				// same large batch again. A single object still gets EOF retries.
				return operation()
			}
			return retryGitEOF(ctx, phase, operation)
		})
		return output, err
	}
}

func nativeBootstrapHistoryRunner(accounts *gitAccounts, run func(context.Context, string, transport.AuthMethod, ...string) (string, error)) bootstrapHistoryRunner {
	return func(ctx context.Context, dir string, depth int, args func(int) []string) (int, bool, error) {
		interrupted := false
		number := 0
		// Sync holds code.lock for this private, unpublished staging
		// repository. Recovery assumes nobody runs Git here outside Sync;
		// a Git lock file itself does not identify a live owner.
		path := filepath.Join(dir, ".git", "shallow.lock")
		var existing os.FileInfo
		attempt := nativeGitAttemptFor(ctx)
		if attempt.phase == "initial-seed" || attempt.phase == "initial-deepen" {
			existing = snapshotBootstrapShallowLock(path)
		}
		err := accounts.do(ctx, func(auth transport.AuthMethod) error {
			fetch := func() error {
				attempt.depth = depth
				invoke := func() error {
					number++
					attempt.number = number
					_, err := run(attempt.bind(ctx), dir, auth, args(depth)...)
					return err
				}
				err := invoke()
				if ctx.Err() == nil && existing != nil && errors.Is(err, errBootstrapShallowLock) &&
					unchangedBootstrapShallowLock(existing, snapshotBootstrapShallowLock(path)) && ctx.Err() == nil {
					existing = nil // Never remove another lock during this batch.
					if removeErr := os.Remove(path); removeErr != nil {
						return fmt.Errorf("could not remove initial clone staging shallow.lock: %w", err)
					}
					ui.Printf("Git initial clone: removed leftover shallow.lock; retrying at depth %d", depth)
					if ctx.Err() != nil {
						return ctx.Err()
					}
					err = invoke()
				}
				if retryableGitEOF(err) {
					depth = max(1, depth/2)
					interrupted = true
				}
				return err
			}
			err := retryGitEOF(ctx, "initial clone batch", fetch)
			// The usual retry budget can expire before halving reaches 1.
			// Give the seed one final minimum-depth attempt, not a new retry loop.
			if attempt.phase == "initial-seed" && attempt.depth > 1 && retryableGitEOF(err) {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				depth = 1
				ui.Printf("Git initial clone: seed EOF retries exhausted; trying depth 1")
				err = fetch()
				if ctx.Err() != nil {
					return ctx.Err()
				}
			}
			return err
		})
		return depth, interrupted, err
	}
}

func batchedClone(ctx context.Context, target, remoteURL string, batch int, run bootstrapRunner, fetchHistory bootstrapHistoryRunner) error {
	stage := target + bootstrapSuffix
	if err := os.MkdirAll(stage, 0700); err != nil {
		return err
	}
	if info, err := os.Lstat(stage); err != nil {
		return err
	} else if !info.IsDir() {
		return errors.New("batched clone staging path is not a directory")
	}
	fs := newManagedWorktreeFS(stage)
	store := newGitStorage(stage)
	repo, err := git.Open(store, fs)
	if errors.Is(err, git.ErrRepositoryNotExists) {
		repo, err = git.Init(store, fs)
	}
	if err != nil {
		return fmt.Errorf("open batched clone staging repository: %w", err)
	}
	origin, err := repo.Remote("origin")
	if errors.Is(err, git.ErrRemoteNotFound) {
		origin, err = repo.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{remoteURL}})
	}
	if err != nil {
		return err
	}
	if !slices.Equal(origin.Config().URLs, []string{remoteURL}) {
		return errors.New("batched clone staging repository belongs to another origin")
	}

	depth := batch
	seedMarker := filepath.Join(stage, ".git", bootstrapSeed)
	seedDepth, err := os.ReadFile(seedMarker)
	if os.IsNotExist(err) {
		attempt := nativeGitAttempt{phase: "initial-discovery"}
		advertised, err := run(attempt.bind(ctx), stage, "ls-remote", "--symref", "--", remoteURL, "HEAD")
		if err != nil {
			return fmt.Errorf("discover default branch for batched clone: %w", err)
		}
		var branch plumbing.ReferenceName
		for _, line := range strings.Split(advertised, "\n") {
			if name, ok := strings.CutPrefix(line, "ref: "); ok {
				if dest, ok := strings.CutSuffix(strings.TrimSpace(name), "\tHEAD"); ok {
					branch = plumbing.ReferenceName(dest)
					break
				}
			}
		}
		if !branch.IsBranch() || branch.Validate() != nil {
			return errors.New("remote HEAD does not identify a branch for batched clone")
		}
		if err := repo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, branch)); err != nil {
			return err
		}
		attempt = nativeGitAttempt{phase: "initial-seed"}
		depth, _, err = fetchHistory(attempt.bind(ctx), stage, depth, func(depth int) []string {
			ui.Printf("Git initial clone: fetching commit/tree seed (depth %d)", depth)
			return []string{"fetch", "--no-tags", "--no-recurse-submodules", "--filter=blob:none", "--depth=" + strconv.Itoa(depth), "--", remoteURL,
				"+refs/heads/*:refs/remotes/origin/*", "+refs/tags/*:refs/tags/*"}
		})
		if err != nil {
			return fmt.Errorf("fetch initial clone seed: %w", err)
		}
		if _, err := repo.Reference(plumbing.ReferenceName(originRefPrefix+branch.Short()), false); err != nil {
			return fmt.Errorf("find staged default branch: %w", err)
		}
		if err := os.WriteFile(seedMarker, []byte(strconv.Itoa(depth)), 0600); err != nil {
			return err
		}
		ui.Printf("Git initial clone: seed saved")
	} else if err != nil {
		return err
	} else {
		// Older checkpoints only record that the seed finished, not its depth.
		if saved, err := strconv.Atoi(string(seedDepth)); err == nil && saved > 0 {
			depth = min(depth, saved)
		}
		ui.Printf("Git initial clone: resuming saved batches")
	}

	// Freeze the source tips at the first successful fetch. Fetching the same
	// object IDs keeps each later batch attached to that snapshot, even if a
	// branch advances. Never overwrite staged refs with newer or divergent tips.
	shallowPath := filepath.Join(stage, ".git", "shallow")
	previous, err := shallowBoundaries(shallowPath)
	if err != nil {
		return err
	}
	refsPath := filepath.Join(stage, ".git", bootstrapRefs)
	targets := 0
	if len(previous) != 0 {
		targets, err = writeBootstrapRefs(ctx, run, stage, refsPath, remoteURL)
		if err != nil {
			return err
		}
	}
	for successes := 0; len(previous) != 0; {
		attempt := nativeGitAttempt{phase: "initial-deepen", shallowBoundaries: len(previous), targets: targets}
		usedDepth, interrupted, err := fetchHistory(attempt.bind(ctx), stage, depth, func(depth int) []string {
			ui.Printf("Git initial clone: fetching next %d commits per history", depth)
			return []string{"-c", "include.path=" + refsPath,
				"fetch", "--no-tags", "--no-recurse-submodules", "--filter=blob:none", "--deepen=" + strconv.Itoa(depth), "--", bootstrapRemote}
		})
		if err != nil {
			return fmt.Errorf("deepen initial clone (previous batches retained): %w", err)
		}
		next, err := shallowBoundaries(shallowPath)
		if err != nil {
			return err
		}
		if slices.Equal(previous, next) {
			return errors.New("git server did not advance shallow boundaries; initial clone is still incomplete")
		}
		previous = next
		ui.Printf("Git initial clone: batch saved (%d shallow boundaries remain)", len(next))
		depth = usedDepth
		if interrupted {
			successes = 0
		}
		if len(next) != 0 && depth < batch {
			successes++
			if successes == bootstrapHistoryGrowthAfter {
				depth += min(depth, batch-depth)
				successes = 0
				ui.Printf("Git initial clone: consecutive history batches saved; increasing depth to %d", depth)
			}
		}
	}
	if err := os.Remove(refsPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := hydrateBootstrapObjects(ctx, stage, remoteURL, run); err != nil {
		return err
	}
	if err := finishBootstrapPartialClone(stage, remoteURL); err != nil {
		return err
	}
	if _, err := run(ctx, stage, "fsck", "--connectivity-only", "--no-dangling"); err != nil {
		return fmt.Errorf("verify initial clone history: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Reopen after the native writes; go-git can cache pack indexes.
	repo, err = git.Open(newGitStorage(stage), fs)
	if err != nil {
		return err
	}
	head, err := repo.Reference(plumbing.HEAD, false)
	if err != nil {
		return err
	}
	branch := head.Target()
	if head.Type() != plumbing.SymbolicReference || !branch.IsBranch() {
		return errors.New("batched clone staging HEAD is not a branch")
	}
	ref, err := repo.Reference(plumbing.ReferenceName(originRefPrefix+branch.Short()), true)
	if err != nil {
		return err
	}
	if err := recordBranchSync(repo); err != nil {
		return err
	}
	if err := updateBootstrapHead(repo, branch, ref.Hash()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		return errors.New("refusing to replace an existing code cache with a batched clone")
	}
	if err := os.Rename(stage, target); err != nil {
		return fmt.Errorf("promote completed initial clone: %w", err)
	}
	ui.Printf("Git initial clone: verified complete history")
	return nil
}

// A transient config file carries the exact wants rather than argv, so
// repositories with many refs do not hit the OS command-line length limit.
func writeBootstrapRefs(ctx context.Context, run bootstrapRunner, stage, path, remoteURL string) (int, error) {
	tips, err := run(ctx, stage, "for-each-ref", "--format=%(objectname)", originRefPrefix, "refs/tags")
	if err != nil {
		return 0, err
	}
	want := strings.Fields(tips)
	if len(want) == 0 {
		return 0, errors.New("batched clone has no saved source refs")
	}
	slices.Sort(want)
	want = slices.Compact(want)
	cfg := configformat.New()
	cfg.AddOption("remote", bootstrapRemote, "url", remoteURL)
	for _, tip := range want {
		cfg.AddOption("remote", bootstrapRemote, "fetch", tip)
	}
	var data bytes.Buffer
	if err := configformat.NewEncoder(&data).Encode(cfg); err != nil {
		return 0, err
	}
	return len(want), os.WriteFile(path, data.Bytes(), 0600)
}

func updateBootstrapHead(repo *git.Repository, branch plumbing.ReferenceName, tip plumbing.Hash) error {
	if _, err := updateArchivedBranch(repo, branch.Short(), tip); err != nil {
		return err
	}
	worktree, err := repo.Worktree()
	if err != nil {
		return err
	}
	if err := checkoutManagedWorktree(repo, worktree, &git.CheckoutOptions{Branch: branch, Force: true}); err != nil {
		return err
	}
	return restoreManagedWorktree(repo, worktree)
}

func shallowBoundaries(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	boundaries := strings.Fields(string(b))
	slices.Sort(boundaries)
	return boundaries, nil
}

func runBootstrapGit(ctx context.Context, dir string, auth transport.AuthMethod, args ...string) (string, error) {
	command := bootstrapCommand(args)
	network := command == "fetch" || command == "ls-remote"
	opts := []string{"-c", "credential.helper=", "-c", "gc.auto=0", "-c", "http.lowSpeedLimit=1",
		"-c", "http.lowSpeedTime=" + strconv.Itoa(int(gitNetworkIdleTimeout/time.Second))}
	// Do not inherit env-based Git settings such as object directories,
	// URL rewrites, trace settings, injected helpers, or credential headers.
	cmd := exec.CommandContext(ctx, "git", append(opts, args...)...)
	cmd.Dir = dir
	cmd.WaitDelay = 2 * time.Second
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(strings.ToUpper(name), "GIT_") && name != "LC_ALL" {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_NO_LAZY_FETCH=1", "LC_ALL=C")
	var diagnosticSecrets []string
	if auth != nil {
		credentials, ok := auth.(*githubGitAuth)
		if !ok {
			return "", errors.New("unsupported authentication for batched clone")
		}
		token := base64.StdEncoding.EncodeToString([]byte(credentials.Username + ":" + credentials.Password))
		// The token is not in argv, the URL, or any repository file. Scope the
		// header to GitHub HTTPS and disallow forwarding it on any redirect.
		cmd.Env = append(cmd.Env, "GIT_CONFIG_PARAMETERS='http.https://github.com/.extraHeader=Authorization: Basic "+token+"' 'http.followRedirects=false'")
		diagnosticSecrets = []string{token, credentials.Password}
	}
	var stderr bootstrapErrorTail
	cmd.Stderr = &stderr
	started := time.Now()
	out, err := cmd.Output()
	if err != nil && network {
		logNativeGitFailure(ctx, command, time.Since(started), cmd.ProcessState.ExitCode(), string(stderr), diagnosticSecrets...)
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err == nil {
		return string(out), nil
	}
	if phase := nativeGitAttemptFor(ctx).phase; command == "fetch" &&
		(phase == "initial-seed" || phase == "initial-deepen") &&
		cmd.ProcessState.ExitCode() == 128 && bootstrapShallowLockCollision(dir, string(stderr)) {
		return "", fmt.Errorf("%w: %w", errBootstrapShallowLock, err)
	}
	msg := strings.ToLower(string(stderr))
	switch {
	case strings.Contains(msg, "early eof"), strings.Contains(msg, "unexpected eof"),
		strings.Contains(msg, "transfer closed with outstanding read data"):
		return "", io.ErrUnexpectedEOF
	case strings.Contains(msg, "repository not found"), strings.Contains(msg, "returned error: 404"):
		return "", transport.ErrRepositoryNotFound
	case strings.Contains(msg, "authentication failed"), strings.Contains(msg, "returned error: 401"):
		return "", transport.ErrAuthenticationRequired
	case strings.Contains(msg, "returned error: 403"):
		return "", transport.ErrAuthorizationFailed
	case strings.Contains(msg, "request for unadvertised object"), strings.Contains(msg, "not our ref"):
		return "", errors.New("remote no longer serves a pinned Git object")
	default:
		if network || auth != nil {
			// Even anonymous requests can expose repository or proxy URLs.
			return "", fmt.Errorf("native git %s failed: %w", command, err)
		}
		return "", fmt.Errorf("native git %s failed: %w: %s", command, err, strings.TrimSpace(string(stderr)))
	}
}

func bootstrapCommand(args []string) string {
	for len(args) >= 3 && args[0] == "-c" {
		args = args[2:]
	}
	return args[0]
}

type bootstrapErrorTail []byte

func (tail *bootstrapErrorTail) Write(p []byte) (int, error) {
	const limit = 8192
	if len(p) >= limit {
		*tail = append((*tail)[:0], p[len(p)-limit:]...)
	} else {
		from := max(0, len(*tail)+len(p)-limit)
		*tail = append((*tail)[:copy(*tail, (*tail)[from:])], p...)
	}
	return len(p), nil
}
