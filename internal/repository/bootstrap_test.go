package repository

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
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
