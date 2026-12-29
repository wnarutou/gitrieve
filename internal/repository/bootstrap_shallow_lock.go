package repository

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

var errBootstrapShallowLock = errors.New("initial clone staging shallow.lock already exists")

func bootstrapShallowLockCollision(dir, stderr string) bool {
	want, err := filepath.Abs(filepath.Join(dir, ".git", "shallow.lock"))
	if err != nil {
		return false
	}
	for _, line := range strings.Split(stderr, "\n") {
		path, ok := strings.CutPrefix(strings.TrimSuffix(line, "\r"), "fatal: Unable to create '")
		if !ok {
			continue
		}
		path, ok = strings.CutSuffix(path, "': File exists.")
		if !ok {
			continue
		}
		if filepath.Clean(path) == filepath.Join(".git", "shallow.lock") ||
			filepath.IsAbs(path) && filepath.Clean(path) == want {
			return true
		}
	}
	return false
}

func snapshotBootstrapShallowLock(path string) os.FileInfo {
	// Do not follow a redirected .git directory or lock file.
	parent, err := os.Lstat(filepath.Dir(path))
	if err != nil || !parent.IsDir() {
		return nil
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	// Windows loads the identity from the path lazily. Capture it now, not
	// when comparing against a potentially different file after the fetch.
	if !os.SameFile(info, info) {
		return nil
	}
	return info
}

func unchangedBootstrapShallowLock(before, after os.FileInfo) bool {
	return before != nil && after != nil && os.SameFile(before, after) &&
		before.Mode() == after.Mode() && before.Size() == after.Size() &&
		before.ModTime().Equal(after.ModTime())
}
