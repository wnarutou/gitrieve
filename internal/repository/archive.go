package repository

import (
	"context"
	"fmt"
	"io/fs"
	"runtime"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/wnarutou/gitrieve/internal/archive"
)

func createManagedArchive(ctx context.Context, repo *git.Repository, source, target string) (*archive.File, error) {
	if runtime.GOOS != "windows" {
		return archive.Create(ctx, source, target)
	}
	// Windows cannot expose Unix execute bits for the checked-out scripts.
	// Preserve the index's executable modes in the portable tar instead.
	idx, err := repo.Storer.Index()
	if err != nil {
		return nil, fmt.Errorf("read executable modes for archive: %w", err)
	}
	permissions := make(map[string]fs.FileMode)
	for _, entry := range idx.Entries {
		if entry.Mode == filemode.Executable {
			permissions[entry.Name] = 0o755
		}
	}
	return archive.CreateWithPermissions(ctx, source, target, permissions)
}
