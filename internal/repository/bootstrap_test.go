package repository

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/stretchr/testify/require"
)

func TestBootstrapShallowLockCollision(t *testing.T) {
	dir := t.TempDir()
	diagnostic := func(path string) string {
		return "fatal: Unable to create '" + path + "': File exists.\r\n"
	}
	require.True(t, bootstrapShallowLockCollision(dir, diagnostic(filepath.ToSlash(filepath.Join(dir, ".git", "shallow.lock")))))
	require.True(t, bootstrapShallowLockCollision(dir, diagnostic(".git/shallow.lock")))
	require.False(t, bootstrapShallowLockCollision(dir, diagnostic(".git/index.lock")))
	require.False(t, bootstrapShallowLockCollision(dir, diagnostic(filepath.Join(t.TempDir(), ".git", "shallow.lock"))))
	require.False(t, bootstrapShallowLockCollision(dir, "remote: "+diagnostic(".git/shallow.lock")))
	require.False(t, bootstrapShallowLockCollision(dir, "fatal: Unable to create '.git/shallow.lock': Permission denied."))
}

func TestNativeBootstrapHistoryRunnerPreservesUnverifiedLock(t *testing.T) {
	for _, name := range []string{"created during fetch", "replaced during fetch", "canceled", "unrelated error", "directory", "retry collides again"} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "code-bootstrap")
			gitDir := filepath.Join(dir, ".git")
			require.NoError(t, os.MkdirAll(gitDir, 0700))
			path := filepath.Join(gitDir, "shallow.lock")
			writeLock := func() { require.NoError(t, os.WriteFile(path, nil, 0600)) }
			switch name {
			case "created during fetch":
			case "directory":
				require.NoError(t, os.Mkdir(path, 0700))
			default:
				writeLock()
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			otherErr := errors.New("other Git error")
			run := nativeBootstrapHistoryRunner(&gitAccounts{tokens: []string{""}},
				func(context.Context, string, transport.AuthMethod, ...string) (string, error) {
					calls++
					switch name {
					case "created during fetch":
						writeLock()
					case "replaced during fetch":
						require.NoError(t, os.Rename(path, path+".old"))
						writeLock()
					case "canceled":
						cancel()
					case "unrelated error":
						return "", otherErr
					case "retry collides again":
						if calls == 2 {
							require.NoFileExists(t, path)
							writeLock()
						}
					}
					return "", errBootstrapShallowLock
				})
			attempt := nativeGitAttempt{phase: "initial-deepen"}
			_, interrupted, err := run(attempt.bind(ctx), dir, 50, func(int) []string {
				return []string{"fetch", "--deepen=50"}
			})
			require.False(t, interrupted)
			switch name {
			case "canceled":
				require.ErrorIs(t, err, context.Canceled)
			case "unrelated error":
				require.ErrorIs(t, err, otherErr)
			default:
				require.ErrorIs(t, err, errBootstrapShallowLock)
			}
			if name == "directory" {
				require.DirExists(t, path)
			} else {
				require.FileExists(t, path)
			}
			if name == "retry collides again" {
				require.Equal(t, 2, calls)
			} else {
				require.Equal(t, 1, calls)
			}
		})
	}
}

func TestNativeBootstrapHistoryRunnerAdaptsDepth(t *testing.T) {
	for _, tt := range []struct {
		name        string
		option      string
		depth       int
		failure     error
		wantErr     error
		wantDepth   int
		interrupted bool
		flags       []string
	}{
		{"seed succeeds on last ordinary retry", "--depth=", 50, io.ErrUnexpectedEOF, nil, 6, true,
			[]string{"--depth=50", "--depth=25", "--depth=12", "--depth=6"}},
		{"seed succeeds at fallback depth", "--depth=", 50, io.ErrUnexpectedEOF, nil, 1, true,
			[]string{"--depth=50", "--depth=25", "--depth=12", "--depth=6", "--depth=1"}},
		{"seed fallback EOF stops", "--depth=", 50, io.ErrUnexpectedEOF, io.ErrUnexpectedEOF, 1, true,
			[]string{"--depth=50", "--depth=25", "--depth=12", "--depth=6", "--depth=1"}},
		{"seed last ordinary retry fails without EOF", "--depth=", 50, io.ErrUnexpectedEOF, transport.ErrAuthorizationFailed, 6, true,
			[]string{"--depth=50", "--depth=25", "--depth=12", "--depth=6"}},
		{"minimum depth and exhaustion", "--depth=", 2, io.EOF, io.EOF, 1, true,
			[]string{"--depth=2", "--depth=1", "--depth=1", "--depth=1"}},
		{"auth error", "--depth=", 50, transport.ErrAuthenticationRequired, transport.ErrAuthenticationRequired, 50, false,
			[]string{"--depth=50"}},
		{"deepening recovers", "--deepen=", 50, io.ErrUnexpectedEOF, nil, 25, true,
			[]string{"--deepen=50", "--deepen=25"}},
		{"deepening keeps its retry budget", "--deepen=", 50, io.ErrUnexpectedEOF, io.ErrUnexpectedEOF, 6, true,
			[]string{"--deepen=50", "--deepen=25", "--deepen=12", "--deepen=6"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var flags []string
			run := nativeBootstrapHistoryRunner(&gitAccounts{tokens: []string{""}},
				func(ctx context.Context, _ string, _ transport.AuthMethod, args ...string) (string, error) {
					flags = append(flags, args[1])
					attempt := nativeGitAttemptFor(ctx)
					require.Equal(t, len(flags), attempt.number)
					require.Equal(t, args[1], tt.option+strconv.Itoa(attempt.depth))
					if len(flags) == len(tt.flags) {
						return "", tt.wantErr
					}
					return "", tt.failure
				})
			attempt := nativeGitAttempt{phase: "initial-seed"}
			if tt.option == "--deepen=" {
				attempt.phase = "initial-deepen"
			}
			depth, interrupted, err := run(attempt.bind(context.Background()), t.TempDir(), tt.depth, func(depth int) []string {
				return []string{"fetch", tt.option + strconv.Itoa(depth)}
			})
			require.ErrorIs(t, err, tt.wantErr)
			require.Equal(t, tt.flags, flags)
			require.Equal(t, tt.interrupted, interrupted)
			if err == nil {
				require.Equal(t, tt.wantDepth, depth)
			}
		})
	}
}

func TestBatchedCloneResumesLastSuccessfulBatch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("native Git is required for batched clone")
	}
	ctx := context.Background()
	source := t.TempDir()
	localGit := func(dir string, args ...string) string {
		t.Helper()
		out, err := runBootstrapGit(ctx, dir, nil, args...)
		require.NoError(t, err)
		return strings.TrimSpace(out)
	}
	localGit(source, "init", "--initial-branch=main", "--template=")
	localGit(source, "config", "uploadpack.allowReachableSHA1InWant", "true")
	localGit(source, "config", "uploadpack.allowAnySHA1InWant", "true")
	localGit(source, "config", "uploadpack.allowFilter", "true")
	for i := 0; i < 140; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(source, fmt.Sprintf("object-%d", i)), []byte(fmt.Sprintf("unique content %d", i)), 0600))
	}
	localGit(source, "add", ".")
	const commitCount = 14
	for i := 1; i <= commitCount; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(source, "file"), []byte(fmt.Sprint(i)), 0600))
		localGit(source, "add", "file")
		localGit(source, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", fmt.Sprint(i))
		if i == 2 {
			localGit(source, "-c", "user.name=Test", "-c", "user.email=test@example.com", "tag", "-am", "old", "old")
		}
		if i == 6 {
			localGit(source, "branch", "other")
		}
	}
	sourcePath := filepath.ToSlash(source)
	if !strings.HasPrefix(sourcePath, "/") {
		sourcePath = "/" + sourcePath
	}
	remote := (&url.URL{Scheme: "file", Path: sourcePath}).String()
	target := filepath.Join(t.TempDir(), "code")
	stage := target + bootstrapSuffix
	const batch = 3
	var depths, deepenings []string
	fail := true
	failObjects := false
	var objectBatches [][]string
	checkpoint := []byte(nil)
	fetchHistory := nativeBootstrapHistoryRunner(&gitAccounts{tokens: []string{""}},
		func(ctx context.Context, dir string, auth transport.AuthMethod, args ...string) (string, error) {
			attempt := nativeGitAttemptFor(ctx)
			for _, arg := range args {
				if strings.HasPrefix(arg, "--depth=") {
					require.Equal(t, "initial-seed", attempt.phase)
					require.Equal(t, arg, "--depth="+strconv.Itoa(attempt.depth))
					depths = append(depths, arg)
					if len(depths) == 1 {
						return "", io.ErrUnexpectedEOF
					}
				}
				if strings.HasPrefix(arg, "--deepen=") {
					boundaries, err := shallowBoundaries(filepath.Join(stage, ".git", "shallow"))
					require.NoError(t, err)
					require.Equal(t, "initial-deepen", attempt.phase)
					require.Equal(t, arg, "--deepen="+strconv.Itoa(attempt.depth))
					require.Equal(t, len(boundaries), attempt.shallowBoundaries)
					require.Equal(t, 3, attempt.targets) // Two branches and one annotated tag.
					deepenings = append(deepenings, arg)
					if fail {
						switch len(deepenings) {
						case 2, 7: // Interrupt a streak at depth 1, then interrupt the first depth-3 attempt.
							return "", io.ErrUnexpectedEOF
						case 10:
							var err error
							checkpoint, err = os.ReadFile(filepath.Join(stage, ".git", "shallow"))
							require.NoError(t, err)
							return "", transport.ErrAuthorizationFailed
						}
					} else if len(deepenings) == 11 || len(deepenings) == 12 {
						data, err := os.ReadFile(filepath.Join(stage, ".git", "shallow"))
						require.NoError(t, err)
						require.Equal(t, checkpoint, data)
						if len(deepenings) == 12 {
							require.NoFileExists(t, filepath.Join(stage, ".git", "shallow.lock"))
							require.Equal(t, 2, attempt.number)
						}
					}
				}
			}
			return runBootstrapGit(ctx, dir, auth, args...)
		})
	run := func(ctx context.Context, dir string, args ...string) (string, error) {
		if bootstrapCommand(args) == "fetch" {
			require.Contains(t, args, bootstrapNoHaves)
			require.Contains(t, args, "protocol.version=2")
			// Explicit missing-object wants follow the URL after "--".
			for i, arg := range args {
				if arg == "--" && len(args) > i+2 {
					objectBatches = append(objectBatches, append([]string(nil), args[i+2:]...))
					break
				}
			}
			if failObjects && len(objectBatches) >= 2 {
				return "", io.ErrUnexpectedEOF
			}
		}
		return runBootstrapGit(ctx, dir, nil, args...)
	}
	err := batchedClone(ctx, target, remote, batch, run, fetchHistory)
	require.ErrorIs(t, err, transport.ErrAuthorizationFailed)
	require.NoDirExists(t, target, "a shallow checkpoint must not become the real code cache")
	require.Equal(t, []string{"--depth=3", "--depth=1"}, depths)
	require.Equal(t, []string{"--deepen=1", "--deepen=1", "--deepen=1", "--deepen=1",
		"--deepen=2", "--deepen=2", "--deepen=3", "--deepen=1", "--deepen=1", "--deepen=2"}, deepenings)
	firstRunAttempts := len(deepenings)
	seed, err := os.ReadFile(filepath.Join(stage, ".git", "shallow"))
	require.NoError(t, err)
	require.NotEmpty(t, seed)
	missing := localGit(stage, "rev-list", "--objects", "--all", "--missing=print")
	require.Contains(t, missing, "\n?", "the metadata fetch must not download all blobs")

	// A normal upstream advance must not change the pinned snapshot being
	// deepened. The usual branch sync will fetch the new tip after promotion.
	require.NoError(t, os.WriteFile(filepath.Join(source, "file"), []byte("new tip"), 0600))
	localGit(source, "add", "file")
	localGit(source, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "new tip")

	fail = false
	failObjects = true
	// A killed Git process can leave its uncommitted lock behind.
	require.NoError(t, os.WriteFile(filepath.Join(stage, ".git", "shallow.lock"), seed, 0600))
	otherLock := filepath.Join(stage, ".git", "index.lock")
	require.NoError(t, os.WriteFile(otherLock, []byte("unrelated"), 0600))
	require.ErrorIs(t, batchedClone(ctx, target, remote, batch, run, fetchHistory), io.ErrUnexpectedEOF)
	require.Equal(t, []string{"--deepen=1", "--deepen=1"}, deepenings[firstRunAttempts:firstRunAttempts+2])
	require.FileExists(t, otherLock)
	require.NoError(t, os.Remove(otherLock))
	require.NoDirExists(t, target, "complete history alone must not publish a cache with missing files")
	require.Greater(t, len(deepenings), firstRunAttempts)
	require.Equal(t, "--deepen=1", deepenings[firstRunAttempts], "restart at the saved seed depth")
	require.Greater(t, len(objectBatches), 2)
	require.Len(t, objectBatches[len(objectBatches)-1], 1, "an interrupted group is reduced down to one object")
	attempted := len(objectBatches)
	failObjects = false
	require.NoError(t, batchedClone(ctx, target, remote, batch, run, fetchHistory))
	require.Greater(t, len(objectBatches), attempted)
	require.Equal(t, objectBatches[1], objectBatches[attempted], "restart must skip the completed object batch")
	require.Equal(t, []string{"--depth=3", "--depth=1"}, depths, "a restarted sync must not repeat the shallow seed fetch")
	require.NoDirExists(t, stage)
	require.Equal(t, "false", localGit(target, "rev-parse", "--is-shallow-repository"))
	require.Equal(t, strconv.Itoa(commitCount), localGit(target, "rev-list", "--count", "HEAD"))
	require.Equal(t, "6", localGit(target, "rev-list", "--count", "refs/remotes/origin/other"))
	require.Equal(t, "2", localGit(target, "rev-list", "--count", "refs/tags/old"))
	require.Equal(t, strconv.Itoa(commitCount), localGit(target, "show", "HEAD:file"))
	require.Equal(t, "unique content 139", localGit(target, "show", "HEAD:object-139"))
	require.Equal(t, "+refs/heads/*:refs/remotes/origin/*", localGit(target, "config", "--get", "remote.origin.fetch"))
	markers, err := filepath.Glob(filepath.Join(target, ".git", "objects", "pack", "*.promisor"))
	require.NoError(t, err)
	require.Empty(t, markers, "the published repository must not rely on a remote for any objects")
	require.FileExists(t, filepath.Join(target, ".git", pendingSyncFile))
}

func TestHydrateBootstrapObjectsAdaptsBatchSize(t *testing.T) {
	const objectCount = 1841
	objects := make([]string, objectCount)
	var listing strings.Builder
	for i := range objects {
		objects[i] = fmt.Sprintf("%040x", i+1)
		fmt.Fprintln(&listing, "?"+objects[i])
	}

	var batches []int
	saved := 0
	run := func(_ context.Context, _ string, args ...string) (string, error) {
		switch bootstrapCommand(args) {
		case "rev-list":
			if len(batches) == 0 {
				return listing.String(), nil
			}
			require.Equal(t, objectCount, saved, "must have saved every object before verification")
			return "", nil
		case "fetch":
			sep := slices.Index(args, "--")
			require.NotEqual(t, -1, sep)
			wants := args[sep+2:]
			require.NotEmpty(t, wants)
			end := saved + len(wants)
			require.LessOrEqual(t, end, objectCount)
			require.Equal(t, objects[saved:end], wants, "retry only objects not yet saved")
			batches = append(batches, len(wants))
			if len(batches) == 3 {
				return "", io.ErrUnexpectedEOF
			}
			saved = end
			return "", nil
		default:
			t.Fatalf("unexpected Git command: %v", args)
			return "", nil
		}
	}

	require.NoError(t, hydrateBootstrapObjects(context.Background(), t.TempDir(), "https://example.com/repo", run))
	require.Equal(t, []int{
		64, 64, 64, // The third batch is interrupted, resetting the success streak.
		32, 32, 32,
		64, 64, 64,
		128, 128, 128,
		256, 256, 256, 256, // Stay at the cap after three successes.
		17,
	}, batches)
}
