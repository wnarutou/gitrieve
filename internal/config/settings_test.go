package config

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReplaceConfigFileFallsBackForBusyMount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("old: a longer value\n"), 0o600))
	original, err := os.Stat(path)
	require.NoError(t, err)
	busy := func(from, to string) error {
		staged, err := os.ReadFile(from)
		require.NoError(t, err)
		require.Equal(t, "new: true\n", string(staged))
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: syscall.EBUSY}
	}
	require.NoError(t, replaceConfigFileWithRename(path, []byte("new: true\n"), busy))
	result, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(original, result))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "new: true\n", string(got))
	temps, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".gitrieve-config-*"))
	require.NoError(t, err)
	require.Empty(t, temps)

	err = replaceConfigFileWithRename(path, []byte("unwritten"), func(_, _ string) error { return os.ErrPermission })
	require.ErrorIs(t, err, os.ErrPermission)
	got, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "new: true\n", string(got))
}

type failFirstConfigSync struct {
	*os.File
	calls int
}

func (f *failFirstConfigSync) Sync() error {
	f.calls++
	if f.calls == 1 {
		return errors.New("simulated sync failure")
	}
	return f.File.Sync()
}

func TestRewriteConfigRestoresContentsOnSyncError(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "config-")
	require.NoError(t, err)
	defer file.Close()
	original := []byte("original: longer value\n")
	_, err = file.Write(original)
	require.NoError(t, err)
	writer := &failFirstConfigSync{File: file}
	require.ErrorContains(t, rewriteConfigContents(writer, original, []byte("new: 1\n")), "simulated sync failure")
	got, err := os.ReadFile(file.Name())
	require.NoError(t, err)
	require.Equal(t, original, got)
	require.Equal(t, 2, writer.calls)
}
