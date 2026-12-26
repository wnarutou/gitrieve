package repository

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/wnarutou/gitrieve/internal/ui"
)

const (
	fetchStageSuffix = "-fetch"
	fetchStageRef    = "refs/gitrieve/fetch/"
)

// The stage is a sibling, not a child, of the cache: archives must not contain
// partial objects or a Git alternates file pointing at another directory.
type resumableFetch struct {
	cacheDir string
	run      bootstrapRunner
}

func (f *resumableFetch) pending() (bool, error) {
	if f == nil {
		return false, nil
	}
	info, err := os.Lstat(f.cacheDir + fetchStageSuffix)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, errors.New("resumable fetch staging path is not a directory")
	}
	return true, nil
}

func (f *resumableFetch) canSwitch(repo *git.Repository, branches []plumbing.ReferenceName, tips map[plumbing.ReferenceName]plumbing.Hash) (bool, error) {
	if f == nil {
		return false, nil
	}
	shallow, err := repo.Storer.Shallow()
	if err != nil {
		return false, err
	}
	// If there are no new objects, EOF may just be a failure to open the
	// fetch session. Retrying that session ordinarily costs no pack download.
	for _, branch := range branches {
		var err error
		if len(shallow) == 0 {
			err = repo.Storer.HasEncodedObject(tips[branch])
			if err != nil && !errors.Is(err, plumbing.ErrObjectNotFound) {
				return false, err
			}
		}
		if err != nil || len(shallow) != 0 {
			if _, err := exec.LookPath("git"); err != nil {
				ui.Printf("Git code fetch: resumable batches require native Git on PATH; keeping ordinary retries")
				return false, nil
			}
			return true, nil
		}
	}
	return false, nil
}

func (f *resumableFetch) fetch(ctx context.Context, repo *git.Repository, remoteURL string, branches []plumbing.ReferenceName, tips map[plumbing.ReferenceName]plumbing.Hash) error {
	if _, err := exec.LookPath("git"); err != nil {
		return fmt.Errorf("resuming fetch requires native Git on PATH: %w", err)
	}
	stage, err := f.openStage(ctx, remoteURL)
	if err != nil {
		return err
	}
	dir := f.cacheDir + fetchStageSuffix
	// Keep every completed pack in the stage, but traverse only the current
	// advertised tips. If upstream advances between jobs, verified objects
	// shared with its new history are still reused.
	wanted := make(map[plumbing.ReferenceName]bool, len(branches))
	var missing []string
	for _, branch := range branches {
		oid := tips[branch]
		if oid.IsZero() {
			return fmt.Errorf("missing advertised tip for %s", branch)
		}
		name := plumbing.ReferenceName(fetchStageRef + oid.String())
		if wanted[name] {
			continue
		}
		wanted[name] = true
		ref, err := stage.Reference(name, false)
		switch {
		case errors.Is(err, plumbing.ErrReferenceNotFound):
			missing = append(missing, "+"+oid.String()+":"+name.String())
		case err != nil:
			return err
		case ref.Type() != plumbing.HashReference || ref.Hash() != oid:
			return errors.New("resumable fetch staging ref does not match its saved object ID")
		}
	}
	var stale []plumbing.ReferenceName
	refs, err := stage.References()
	if err != nil {
		return err
	}
	if err := refs.ForEach(func(ref *plumbing.Reference) error {
		if strings.HasPrefix(ref.Name().String(), fetchStageRef) && !wanted[ref.Name()] {
			stale = append(stale, ref.Name())
		}
		return nil
	}); err != nil {
		return err
	}
	for _, name := range stale {
		if err := stage.Storer.RemoveReference(name); err != nil {
			return err
		}
	}

	seed := []string{"-c", "protocol.version=2", "fetch", "--no-tags", "--no-recurse-submodules", "--filter=blob:none"}
	shallow, err := repo.Storer.Shallow()
	if err != nil {
		return err
	}
	if len(shallow) == 0 {
		head, err := repo.Head()
		if err != nil {
			return err
		}
		// The alternate makes the cached HEAD available to the negotiator.
		// Do not advertise a shallow cache as if it had complete ancestry.
		seed = append(seed, "--negotiation-tip="+head.Hash().String())
	}
	seed = append(seed, "--", remoteURL)
	for limit := bootstrapInitialObjectBatch; len(missing) > 0; {
		size := min(limit, len(missing))
		ui.Printf("Git resumable fetch: fetching commit/tree data for %d tip(s)", size)
		args := append(slices.Clone(seed), missing[:size]...)
		attempt := nativeGitAttempt{phase: "resumable-seed", batch: size}
		if _, err := f.run(attempt.bind(ctx), dir, args...); err != nil {
			if retryableGitEOF(err) && size > 1 {
				limit = size / 2
				continue
			}
			return fmt.Errorf("fetch commit/tree data: %w", err)
		}
		missing = missing[size:]
	}
	if err := hydrateGitObjects(ctx, dir, remoteURL, "resumable fetch", "resumable-objects", f.run); err != nil {
		return err
	}
	if err := finishBootstrapPartialClone(dir, remoteURL); err != nil {
		return err
	}
	if _, err := f.run(ctx, dir, "rev-list", "--quiet", "--objects", "--all", "--missing=error"); err != nil {
		return fmt.Errorf("verify resumable fetch connectivity: %w", err)
	}
	if err := importFetchObjects(ctx, repo, dir, f.run); err != nil {
		return fmt.Errorf("import verified fetch objects: %w", err)
	}
	for _, branch := range branches {
		if _, err := repo.CommitObject(tips[branch]); err != nil {
			return fmt.Errorf("read verified tip for %s: %w", branch, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := recordBranchSync(repo); err != nil {
		return err
	}
	for _, branch := range branches {
		name := plumbing.ReferenceName(originRefPrefix + branch.Short())
		if err := repo.Storer.SetReference(plumbing.NewHashReference(name, tips[branch])); err != nil {
			return err
		}
	}
	// Only remove our verified stage, after the new tips are durable in the
	// cache. The existing pending marker covers later checkout/archive errors.
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove completed resumable fetch stage: %w", err)
	}
	ui.Printf("Git resumable fetch: verified objects and updated tracking refs")
	return nil
}

func (f *resumableFetch) openStage(ctx context.Context, remoteURL string) (*git.Repository, error) {
	dir := f.cacheDir + fetchStageSuffix
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if _, err := f.pending(); err != nil {
		return nil, err
	}
	gitPath := filepath.Join(dir, ".git")
	info, err := os.Lstat(gitPath)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err == nil && !info.IsDir() {
		return nil, errors.New("resumable fetch staging .git is not a directory")
	}
	stage, err := git.PlainOpen(dir)
	if errors.Is(err, git.ErrRepositoryNotExists) {
		if _, err := f.run(ctx, dir, "init", "--template="); err != nil {
			return nil, err
		}
		stage, err = git.PlainOpen(dir)
	}
	if err != nil {
		return nil, err
	}
	origin, err := stage.Remote("origin")
	if errors.Is(err, git.ErrRemoteNotFound) {
		origin, err = stage.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{remoteURL}})
	}
	if err != nil {
		return nil, err
	}
	if !slices.Equal(origin.Config().URLs, []string{remoteURL}) {
		return nil, errors.New("resumable fetch staging repository belongs to another origin")
	}
	return stage, f.writeAlternate(gitPath)
}

func (f *resumableFetch) writeAlternate(gitPath string) error {
	objects, err := filepath.Abs(filepath.Join(f.cacheDir, ".git", "objects"))
	if err != nil {
		return err
	}
	objects = filepath.ToSlash(objects)
	if strings.ContainsAny(objects, "\r\n") {
		return errors.New("cache path cannot be represented in a Git alternates file")
	}
	return os.WriteFile(filepath.Join(gitPath, "objects", "info", "alternates"), []byte(objects+"\n"), 0600)
}

func importFetchObjects(ctx context.Context, repo *git.Repository, dir string, run bootstrapRunner) (resultErr error) {
	store, ok := repo.Storer.(interface {
		ObjectPacks() ([]plumbing.Hash, error)
	})
	if !ok {
		return errors.New("resumable fetch requires on-disk pack storage")
	}
	exportDir, err := os.MkdirTemp(dir, "verified-")
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, os.RemoveAll(exportDir)) }()
	// Export only objects reachable from the verified tips and not borrowed
	// from the cache's alternate. Do not copy stale, potentially incomplete
	// packs left over from an upstream rewrite into the official object DB.
	out, err := run(ctx, dir, "pack-objects", "--all", "--local", "--non-empty", filepath.Join(exportDir, "pack"))
	if err != nil {
		return err
	}
	hash := strings.TrimSpace(out)
	if hash == "" {
		return nil
	}
	if !plumbing.IsHash(hash) {
		return errors.New("native Git returned an invalid verified pack ID")
	}
	existing, err := store.ObjectPacks()
	if err != nil || slices.Contains(existing, plumbing.NewHash(hash)) {
		return err
	}
	pack, err := os.Open(filepath.Join(exportDir, "pack-"+hash+".pack"))
	if err != nil {
		return err
	}
	err = packfile.UpdateObjectStorage(repo.Storer, fetchPackReader{ctx, pack})
	return errors.Join(err, pack.Close())
}

type fetchPackReader struct {
	ctx context.Context
	io.Reader
}

func (r fetchPackReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}
