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
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	"github.com/stretchr/testify/require"
)

func TestSyncFallsBackToBatchedFetchOnEOF(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("native Git is required for batched fetch")
	}
	t.Run("truncated pack", func(t *testing.T) { testSyncFallsBackToBatchedFetchOnEOF(t, nil) })
	t.Run("wrapped HTTP EOF", func(t *testing.T) {
		testSyncFallsBackToBatchedFetchOnEOF(t, plumbing.NewUnexpectedError(&url.Error{
			Op: "Post", URL: "https://example.test/repo/git-upload-pack", Err: io.EOF,
		}))
	})
}

func testSyncFallsBackToBatchedFetchOnEOF(t *testing.T, fetchFailure error) {
	t.Helper()
	ctx := context.Background()
	f := newRefFixture(t, "other", true)
	enableFetchFiltering(t, f.remoteDir)
	tip := commitRefFile(t, f.remote, f.remoteDir, "new archive contents")
	original := client.Protocols["file"]
	network := &eofTestTransport{Transport: original, fail: func(call int) error {
		switch call {
		case 1:
			return nil
		case 2:
			return fetchFailure
		default:
			return io.ErrUnexpectedEOF
		}
	}}
	if fetchFailure == nil {
		network.truncatePackCall = 2
	}
	client.InstallProtocol("file", network)
	t.Cleanup(func() { client.InstallProtocol("file", original) })

	require.NoError(t, Sync(ctx, f.options, false, nil))
	require.Equal(t, 2, network.calls, "first EOF switches away from the ordinary fetch")
	cached, err := git.PlainOpen(f.localDir)
	require.NoError(t, err)
	requireRefHash(t, cached, "refs/heads/main", tip)
	requireRefHash(t, cached, "refs/remotes/origin/other", f.old)
	requireArchived(t, cached, "refs/remotes/origin/main", f.base)
	contents, err := os.ReadFile(filepath.Join(f.localDir, "content.txt"))
	require.NoError(t, err)
	require.Equal(t, "new archive contents", string(contents))
	require.NoDirExists(t, f.localDir+fetchStageSuffix)
	_, err = os.Stat(filepath.Join(f.localDir, ".git", pendingSyncFile))
	require.True(t, errors.Is(err, os.ErrNotExist))
}

func TestResumableFetchSkipsSavedObjectsAfterRestart(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("native Git is required for batched fetch")
	}
	t.Run("upstream advanced", func(t *testing.T) { testResumableFetchRestart(t, false) })
	t.Run("upstream rewrote staged history", func(t *testing.T) { testResumableFetchRestart(t, true) })
}

func testResumableFetchRestart(t *testing.T, rewrite bool) {
	t.Helper()
	ctx := context.Background()
	f := newRefFixture(t, "other", true)
	enableFetchFiltering(t, f.remoteDir)
	w, err := f.remote.Worktree()
	require.NoError(t, err)
	var blobs []plumbing.Hash
	for i := 0; i < bootstrapInitialObjectBatch+6; i++ {
		name := fmt.Sprintf("new-%d.txt", i)
		require.NoError(t, os.WriteFile(filepath.Join(f.remoteDir, name), []byte(name), 0600))
		oid, err := w.Add(name)
		require.NoError(t, err)
		blobs = append(blobs, oid)
	}
	firstTip, err := w.Commit("lots of new objects", &git.CommitOptions{Author: &object.Signature{
		Name: "Test", Email: "test@example.test",
	}})
	require.NoError(t, err)

	original := client.Protocols["file"]
	network := &eofTestTransport{Transport: original, truncatePackCall: 2, fail: func(int) error { return nil }}
	client.InstallProtocol("file", network)
	t.Cleanup(func() { client.InstallProtocol("file", original) })

	var batches [][]string
	interrupted := true
	run := func(ctx context.Context, dir string, args ...string) (string, error) {
		if bootstrapCommand(args) == "fetch" && slices.Contains(args, bootstrapNoHaves) {
			separator := slices.Index(args, "--")
			require.GreaterOrEqual(t, separator, 0)
			objects := args[separator+2:]
			attempt := nativeGitAttemptFor(ctx)
			require.Equal(t, "resumable-objects", attempt.phase)
			require.Equal(t, len(objects), attempt.batch)
			if len(objects) == 1 {
				require.Equal(t, objects[0][:12], attempt.oidPrefix)
			} else {
				require.Empty(t, attempt.oidPrefix)
			}
			batches = append(batches, slices.Clone(objects))
			if interrupted && len(batches) > 1 {
				return "", io.ErrUnexpectedEOF
			}
		}
		return runBootstrapGit(ctx, dir, nil, args...)
	}
	sync := func() error {
		repo, err := git.Open(newGitStorage(f.localDir), newManagedWorktreeFS(f.localDir))
		require.NoError(t, err)
		_, err = syncBranches(ctx, repo, true, nil, newGitAccounts(ctx, "example.test"), "code",
			&resumableFetch{cacheDir: f.localDir, run: run})
		return err
	}
	require.ErrorIs(t, sync(), io.ErrUnexpectedEOF)
	require.Equal(t, 2, network.calls)
	requireRefHash(t, f.local, "refs/heads/main", f.base)
	requireRefHash(t, f.local, "refs/remotes/origin/main", f.base)
	require.Len(t, batches[0], bootstrapInitialObjectBatch)
	require.Len(t, batches[len(batches)-1], 1, "an interrupted batch is split down to one object")
	require.DirExists(t, f.localDir+fetchStageSuffix)
	require.NoFileExists(t, filepath.Join(f.localDir, "new-0.txt"))

	// Advance the upstream tip while offline. Even after a force-push, any
	// shared objects already hydrated in the stage should be reused.
	reused := "new-0.txt"
	if rewrite {
		require.NoError(t, w.Reset(&git.ResetOptions{Commit: f.base, Mode: git.HardReset}))
		i := slices.IndexFunc(blobs, func(oid plumbing.Hash) bool { return slices.Contains(batches[0], oid.String()) })
		require.GreaterOrEqual(t, i, 0)
		reused = fmt.Sprintf("new-%d.txt", i)
		require.NoError(t, os.WriteFile(filepath.Join(f.remoteDir, reused), []byte(reused), 0600))
		_, err := w.Add(reused)
		require.NoError(t, err)
	}
	tip := commitRefFile(t, f.remote, f.remoteDir, "upstream advanced during interruption")
	interrupted = false
	attempted := len(batches)
	require.NoError(t, sync())
	require.Equal(t, 3, network.calls, "restart discovers refs but skips the ordinary fetch")
	require.Greater(t, len(batches), attempted)
	for _, batch := range batches[attempted:] {
		for _, oid := range batch {
			require.NotContains(t, batches[0], oid, "completed objects must not be fetched again")
		}
	}
	require.NoDirExists(t, f.localDir+fetchStageSuffix)
	cached, err := git.PlainOpen(f.localDir)
	require.NoError(t, err)
	requireRefHash(t, cached, "refs/heads/main", tip)
	_, err = cached.CommitObject(firstTip)
	if rewrite {
		require.ErrorIs(t, err, plumbing.ErrObjectNotFound, "incomplete abandoned history must not be imported")
	} else {
		require.NoError(t, err)
	}
	contents, err := os.ReadFile(filepath.Join(f.localDir, reused))
	require.NoError(t, err)
	require.Equal(t, reused, string(contents))
	_, err = runBootstrapGit(ctx, f.localDir, nil, "fsck", "--full", "--no-dangling")
	require.NoError(t, err)
}

func enableFetchFiltering(t *testing.T, dir string) {
	t.Helper()
	for _, key := range []string{"uploadpack.allowFilter", "uploadpack.allowReachableSHA1InWant"} {
		_, err := runBootstrapGit(context.Background(), dir, nil, "config", key, "true")
		require.NoError(t, err)
	}
}
