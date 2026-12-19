package repository

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/stretchr/testify/require"
	"github.com/wnarutou/gitrieve/internal/typedef"
)

func TestSyncArchivesTrackedExecutableWithUnixMode(t *testing.T) {
	f := newRefFixture(t, "feature", true)
	const script = "script.sh"
	const body = "#!/bin/sh\nexit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(f.remoteDir, script), []byte(body), 0o644))
	worktree, err := f.remote.Worktree()
	require.NoError(t, err)
	_, err = worktree.Add(script)
	require.NoError(t, err)
	idx, err := f.remote.Storer.Index()
	require.NoError(t, err)
	entry, err := idx.Entry(script)
	require.NoError(t, err)
	entry.Mode = filemode.Executable
	require.NoError(t, f.remote.Storer.SetIndex(idx))
	tip, err := worktree.Commit("script with tracked executable bit", &git.CommitOptions{Author: testSignature()})
	require.NoError(t, err)

	store := t.TempDir()
	storages := []typedef.MultiStorage{{Storage: typedef.Storage{Type: "file", Path: store}}}
	require.NoError(t, Sync(context.Background(), f.options, false, storages))
	requireRefHash(t, f.local, "refs/heads/main", tip)
	localIndex, err := f.local.Storer.Index()
	require.NoError(t, err)
	localEntry, err := localIndex.Entry(script)
	require.NoError(t, err)
	require.Equal(t, filemode.Executable, localEntry.Mode)

	file, err := os.Open(filepath.Join(store, "example.test", "owner", "repo", "repo.tar.gz"))
	require.NoError(t, err)
	defer file.Close()
	uncompressed, err := gzip.NewReader(file)
	require.NoError(t, err)
	defer uncompressed.Close()
	reader := tar.NewReader(uncompressed)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			t.Fatal("tracked script missing from archive")
		}
		require.NoError(t, err)
		if header.Name == "repo/"+script {
			require.Equal(t, int64(0o755), header.Mode&0o777)
			content, err := io.ReadAll(reader)
			require.NoError(t, err)
			require.Equal(t, body, string(content))
			return
		}
	}
}

func TestSyncPublishesCompleteArchiveToEveryStorage(t *testing.T) {
	f := newRefFixture(t, "feature", true)
	commitRefFile(t, f.remote, f.remoteDir, "latest main")
	first, second := t.TempDir(), t.TempDir()
	storages := []typedef.MultiStorage{
		{Storage: typedef.Storage{Type: "file", Path: first}},
		{Storage: typedef.Storage{Type: "file", Path: second}},
	}
	require.NoError(t, Sync(context.Background(), f.options, false, storages))
	name := filepath.Join("example.test", "owner", "repo", "repo.tar.gz")
	left, err := os.ReadFile(filepath.Join(first, name))
	require.NoError(t, err)
	right, err := os.ReadFile(filepath.Join(second, name))
	require.NoError(t, err)
	require.NotEmpty(t, left)
	require.Equal(t, left, right, "each destination must receive the entire archive from offset zero")
	leftovers, err := filepath.Glob(filepath.Join(filepath.Dir(f.localDir), ".gitrieve-archive-*"))
	require.NoError(t, err)
	require.Empty(t, leftovers)
}
