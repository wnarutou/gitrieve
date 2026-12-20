package repository

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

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
	for i := 1; i <= 8; i++ {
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
	var depths, deepenings int
	fail := true
	failObjects := false
	var objectBatches [][]string
	checkpoint := []byte(nil)
	run := func(ctx context.Context, dir string, args ...string) (string, error) {
		depthFetch := false
		for _, arg := range args {
			if strings.HasPrefix(arg, "--depth=") {
				depths++
				depthFetch = true
			}
			if strings.HasPrefix(arg, "--deepen=") {
				deepenings++
				depthFetch = true
				if fail && deepenings == 2 {
					var err error
					checkpoint, err = os.ReadFile(filepath.Join(stage, ".git", "shallow"))
					require.NoError(t, err)
					return "", io.ErrUnexpectedEOF
				}
				if !fail && deepenings == 3 {
					data, err := os.ReadFile(filepath.Join(stage, ".git", "shallow"))
					require.NoError(t, err)
					require.Equal(t, checkpoint, data)
				}
			}
		}
		if bootstrapCommand(args) == "fetch" && !depthFetch {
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
	err := batchedClone(ctx, target, remote, 1, run)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.NoDirExists(t, target, "a shallow checkpoint must not become the real code cache")
	require.Equal(t, 1, depths)
	require.Equal(t, 2, deepenings)
	seed, err := os.ReadFile(filepath.Join(stage, ".git", "shallow"))
	require.NoError(t, err)
	require.NotEmpty(t, seed)
	missing := localGit(stage, "rev-list", "--objects", "--all", "--missing=print")
	require.Contains(t, missing, "\n?", "the metadata fetch must not download all blobs")

	// A normal upstream advance must not change the pinned snapshot being
	// deepened. The usual branch sync will fetch the new tip after promotion.
	require.NoError(t, os.WriteFile(filepath.Join(source, "file"), []byte("9"), 0600))
	localGit(source, "add", "file")
	localGit(source, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "9")

	fail = false
	failObjects = true
	require.ErrorIs(t, batchedClone(ctx, target, remote, 1, run), io.ErrUnexpectedEOF)
	require.NoDirExists(t, target, "complete history alone must not publish a cache with missing files")
	require.Greater(t, len(objectBatches), 2)
	require.Len(t, objectBatches[len(objectBatches)-1], 1, "an interrupted group is reduced down to one object")
	attempted := len(objectBatches)
	failObjects = false
	require.NoError(t, batchedClone(ctx, target, remote, 1, run))
	require.Greater(t, len(objectBatches), attempted)
	require.Equal(t, objectBatches[1], objectBatches[attempted], "restart must skip the completed object batch")
	require.Equal(t, 1, depths, "a restarted sync must not repeat the shallow seed fetch")
	require.NoDirExists(t, stage)
	require.Equal(t, "false", localGit(target, "rev-parse", "--is-shallow-repository"))
	require.Equal(t, "8", localGit(target, "rev-list", "--count", "HEAD"))
	require.Equal(t, "6", localGit(target, "rev-list", "--count", "refs/remotes/origin/other"))
	require.Equal(t, "2", localGit(target, "rev-list", "--count", "refs/tags/old"))
	require.Equal(t, "8", localGit(target, "show", "HEAD:file"))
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
