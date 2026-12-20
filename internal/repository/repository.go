package repository

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/google/uuid"
	"github.com/wnarutou/gitrieve/internal/cache"
	internalconfig "github.com/wnarutou/gitrieve/internal/config"
	"github.com/wnarutou/gitrieve/internal/lock"
	"github.com/wnarutou/gitrieve/internal/maintenance"
	"github.com/wnarutou/gitrieve/internal/scm"
	"github.com/wnarutou/gitrieve/internal/scm/github"
	"github.com/wnarutou/gitrieve/internal/storage"
	"github.com/wnarutou/gitrieve/internal/typedef"
	"github.com/wnarutou/gitrieve/internal/ui"
)

// repoLister 抽象 GitHub 客户端，测试时替换 newGithubClient 即可 mock。
type repoLister interface {
	GetRepos(name, accountType string) ([]string, error)
}

type contextualRepoLister interface {
	GetReposContext(context.Context, string, string) ([]string, error)
}

// newGithubClient 是可替换的包级 seam：生产用真客户端，测试注入 fake。
var newGithubClient = func() (repoLister, error) { return github.New() }
var newGithubClientWithContext = func(ctx context.Context) (contextualRepoLister, error) { return github.NewWithContext(ctx) }

func shouldLogCloneError(isWiki bool, err error) bool {
	return !isWiki || !(errors.Is(err, transport.ErrAuthenticationRequired) ||
		errors.Is(err, transport.ErrRepositoryNotFound) ||
		errors.Is(err, transport.ErrEmptyRemoteRepository))
}

func GetRepositories(name string) []typedef.Repository {
	repositories := make([]typedef.Repository, 0)
	if name != "" {
		// find repo in config
		for _, repository := range internalconfig.GetIns().Repository {
			if repository.Name == name || repository.Matches(name) {
				repositories = addRepo(repository, repositories)
			}
		}
		return repositories
	}
	for _, repository := range internalconfig.GetIns().Repository {
		repositories = addRepo(repository, repositories)
	}
	return repositories
}

func addRepo(repo typedef.Repository, ret []typedef.Repository) []typedef.Repository {
	return addRepoWithClient(repo, ret, newGithubClient)
}

func addRepoWithClient(repo typedef.Repository, ret []typedef.Repository, newClient func() (repoLister, error)) []typedef.Repository {
	switch repo.GetType() {
	case typedef.TypeRepo:
		ret = append(ret, repo)
	case typedef.TypeUser, typedef.TypeOrg:
		// get repos
		client, err := newClient()
		if err != nil {
			ui.Errorf("Error creating github client, %s", err)
			return ret
		}
		repos, err := client.GetRepos(repo.OrgName, repo.Type)
		if err != nil {
			ui.Errorf("Error getting user repos, %s", err)
			return ret
		}
		ret = appendConcreteRepositories(ret, repo, repos)
	default:
		ui.Errorf("Invalid repository type %s", repo.Type)
	}
	return ret
}

func appendConcreteRepositories(ret []typedef.Repository, configured typedef.Repository, repositories []string) []typedef.Repository {
	for _, repository := range repositories {
		ret = append(ret, typedef.Repository{
			Name:               path.Base(repository),
			URL:                repository,
			Cron:               configured.Cron,
			Storage:            configured.Storage,
			UseCache:           configured.UseCache,
			Type:               typedef.TypeRepo,
			AllBranches:        configured.AllBranches,
			Depth:              configured.Depth,
			CloneBatchSize:     configured.CloneBatchSize,
			DownloadReleases:   configured.DownloadReleases,
			DownloadIssues:     configured.DownloadIssues,
			DownloadWiki:       configured.DownloadWiki,
			DownloadDiscussion: configured.DownloadDiscussion,
		})
	}
	return ret
}

// Sync archives a repository's code (or wiki when iswiki is set). ctx bounds
// every go-git network operation. Caller cancellation and maintenance interrupt
// network work; the HTTP transport detects idle reads without a total timeout.
func Sync(ctx context.Context, repo typedef.Repository, iswiki bool, storages []typedef.MultiStorage) (resultErr error) {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if maintenance.Requested(ctx) {
		return maintenance.ErrRequested
	}
	if !iswiki {
		if err := repo.ValidateCloneBatchSize(); err != nil {
			return err
		}
	}
	// Only an interruption caused by the soft signal is a maintenance stop.
	// Real Git, archive and storage failures keep their original errors.
	defer func() {
		if ctx.Err() == nil && maintenance.Requested(ctx) && errors.Is(resultErr, context.Canceled) {
			resultErr = maintenance.ErrRequested
		}
	}()
	networkCtx, interrupt := maintenance.InterruptContext(ctx)
	defer interrupt()
	useCache := repo.UseCache
	depth := repo.Depth
	allBranches := repo.AllBranches
	// A prior interruption may have updated local refs before publication.
	// Republish successful cached syncs even without new upstream changes so
	// those updates (and failed storage writes) cannot remain stranded.
	isUpdated := useCache
	// get current directory
	currentDir, _ := os.Getwd()

	var workingDir string
	if useCache {
		workingDir = path.Join(currentDir, ".gitrieve")
	} else {
		id := uuid.New().String()
		workingDir = path.Join(currentDir, ".gitrieve", id)
	}

	// create a working directory if not exist
	err := storage.CreateDirIfNotExist(workingDir)
	if err != nil {
		ui.Errorf("Error creating working directory, %s", err)
		return err
	}

	// get the repo name from the URL
	r, err := scm.NewRepository(repo.URL)
	if err != nil {
		return err
	}
	repoName := r.Name
	// check if repo name is valid
	if repoName == "." || repoName == "/" {
		ui.Errorf("Invalid repository name")
		return err
	}

	// Serialize concurrent syncs of the same repo+component across goroutines
	// and processes (daemon overlap, executor re-trigger, parallel CLI runs).
	// go-git has no internal locking; two writers to the same .git corrupt the
	// object database. Keyed by (repo, component): code and wiki use different
	// keys so they stay parallel. Held across the whole sync so the
	// clone-failure RemoveAll can never delete a directory another sync is
	// actively using.
	component := "code"
	if iswiki {
		component = "wiki"
	}
	ui.Printf("Sync phase: waiting for %s lock", component)
	unlock, err := lock.Acquire(networkCtx, r, component, currentDir)
	if err != nil {
		return err
	}
	defer unlock()
	ui.Printf("Sync phase: %s lock acquired", component)
	var gitDir string
	var gitUrl string
	if iswiki {
		gitDir = path.Join(workingDir, r.Host, r.Owner, repoName, "wiki")
		gitUrl = repo.URL + ".wiki"
	} else {
		gitDir = path.Join(workingDir, r.Host, r.Owner, repoName, "code")
		gitUrl = repo.URL
	}
	if err := restoreCacheForSync(ctx, currentDir, r, repo, iswiki, storages); err != nil {
		return err
	}
	var exist bool
	// Both code and wiki clones store their local metadata in .git;
	// the .wiki suffix only belongs to the remote URL.
	if _, err := os.Stat(path.Join(gitDir, ".git")); err == nil {
		exist = true
	}
	var gitRepo *git.Repository
	// Keep caller cancellation and soft interruption across network operations.
	// Network idle detection lives in the HTTP transport, so active transfers
	// and local processing are not bounded by a fixed total timeout.
	syncCtx := networkCtx
	ui.Printf("Git network idle timeout: %s", gitNetworkIdleTimeout)
	if deadline, ok := syncCtx.Deadline(); ok {
		ui.Printf("Sync deadline: %s", deadline.UTC().Format(time.RFC3339))
	}

	// Route git's own progress (server-side "Enumerating/Counting/Compressing
	// objects" lines) into the log sink so a long clone/fetch streams live
	// status to the UI instead of leaving it silent until the sync completes.
	// One writer is shared across clone/fetch/pull so the throttle window is
	// continuous for the whole sync.
	progress := &progressWriter{}
	accounts := newGitAccounts(ctx, r.Host)

	// clone the repo if it does not exist, otherwise pull
	if !exist && !iswiki && repo.CloneBatchSize > 0 {
		isUpdated = true
		if err := bootstrapClone(syncCtx, gitDir, "https://"+gitUrl, repo.CloneBatchSize, accounts); err != nil {
			return fmt.Errorf("batched initial clone: %w", err)
		}
	} else if !exist {
		isUpdated = true
		ui.Printf("Sync phase: Git clone started")
		err = accounts.do(syncCtx, func(auth transport.AuthMethod) error {
			return retryGitEOF(syncCtx, component+" clone", func() error {
				store := newGitStorage(gitDir)
				_, cloneErr := git.CloneContext(syncCtx, store, newManagedWorktreeFS(gitDir), &git.CloneOptions{
					URL:      "https://" + gitUrl,
					Auth:     auth,
					Progress: progress,
					Depth:    depth,
				})
				cloneErr = store.operationError(cloneErr)
				if cloneErr != nil {
					// Only fresh failed clones are cleaned before an EOF retry or
					// account fallback, while still holding the repository lock.
					if cleanupErr := os.RemoveAll(gitDir); cleanupErr != nil {
						return errors.Join(cloneErr, fmt.Errorf("%w: %w", errCloneCleanup, cleanupErr))
					}
				}
				return cloneErr
			})
		})

		if err != nil {
			if shouldLogCloneError(iswiki, err) {
				ui.Errorf("Error cloning repository, %s", err)
			}
			return err
		}
	}

	// open local repo
	store := newGitStorage(gitDir)
	gitRepo, err = git.Open(store, newManagedWorktreeFS(gitDir))
	if err != nil {
		ui.Errorf("Error opening repository, %s", err)
		return err
	}
	remote, err := gitRepo.Remote("origin")
	if err != nil {
		ui.Errorf("Error get remote, %s", err)
		return err
	}
	accounts.restrictRemote(remote.Config().URLs)

	var batchFetch *resumableFetch
	if useCache && !iswiki {
		batchFetch = &resumableFetch{cacheDir: gitDir, run: nativeGitRunner(accounts, "resumable fetch batch")}
	}
	branchesUpdated, err := syncBranches(syncCtx, gitRepo, allBranches, progress, accounts, component, batchFetch)
	if err != nil {
		ui.Errorf("Error synchronizing branches, %s", err)
		return err
	}
	pending, err := pendingBranchSync(gitRepo)
	if err != nil {
		return err
	}
	isUpdated = isUpdated || branchesUpdated || pending

	if isUpdated {
		if maintenance.Requested(ctx) && ctx.Err() == nil {
			return maintenance.ErrRequested
		}
		if syncCtx.Err() != nil {
			// Cancelled after the network work — skip archiving/storing; the
			// fetched objects are already preserved in the local cache.
			return syncCtx.Err()
		}
		var targetDir string
		if iswiki {
			targetDir = r.Name + "_wiki"
		} else {
			targetDir = r.Name
		}

		// Archive the working tree directly from gitDir. Create takes an
		// absolute path and never changes the process cwd, so it is safe to
		// run from concurrent job goroutines.
		ui.Printf("Sync phase: archive creation started")
		packed, err := createManagedArchive(ctx, gitRepo, gitDir, targetDir)
		if err != nil {
			ui.Errorf("Error creating archive, %s", err)
			return err
		}
		defer func() { resultErr = errors.Join(resultErr, packed.Close()) }()

		// For codes, there is no need to save the history: the latest one is
		// the full version and already contains all the history, so it can be
		// replaced directly.
		base := targetDir + ".tar.gz"

		// handle storages
		for _, s := range storages {
			backend, err := storage.GetStorage(s)
			if err != nil {
				ui.Errorf("Error getting backend, %s", err)
				return err
			}
			ui.Printf("Sync phase: storage upload started (storage=%s type=%s)", s.Name, s.Type)
			err = storage.PutObjectReaderWithChecksum(
				ctx, backend, path.Join(s.Path, r.Host, r.Owner, r.Name, base), packed,
			)
			if err != nil {
				ui.Errorf("Error storing file, %s", err)
				return err
			}
			ui.Printf("File %s stored", path.Join(s.Path, r.Host, r.Owner, r.Name, base))
		}
	} else {
		ui.Printf("All is uptodate, no need to restore")
	}

	if syncCtx.Err() != nil {
		// Cancelled — stop before any remaining work (e.g. temp-dir cleanup).
		return syncCtx.Err()
	}
	// Read the signal directly: its network-context forwarding goroutine may
	// not have run yet when a request arrives during archive publication.
	if maintenance.Requested(ctx) {
		return maintenance.ErrRequested
	}

	if err := completeBranchSync(gitRepo); err != nil {
		return err
	}

	// cleanup
	if !useCache {
		err = os.RemoveAll(gitDir)
		if err != nil {
			ui.Errorf("Error cleaning up working directory, %s", err)
			return err
		}
	}
	return nil
}

// updateArchivedBranch retains local history without materializing a worktree.
// Only a new branch or a proven fast-forward may change a local reference.
func updateArchivedBranch(repo *git.Repository, name string, hash plumbing.Hash) (bool, error) {
	branch := plumbing.NewBranchReferenceName(name)
	local, err := repo.Reference(branch, false)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		if err := repo.CreateBranch(&config.Branch{Name: name, Remote: "origin", Merge: branch}); err != nil && !errors.Is(err, git.ErrBranchExists) {
			return false, err
		}
	} else if err != nil {
		return false, err
	} else {
		if local.Hash() == hash {
			return false, nil
		}
		old, err := repo.CommitObject(local.Hash())
		if err != nil {
			return false, err
		}
		next, err := repo.CommitObject(hash)
		if err != nil {
			return false, err
		}
		// Stop at shallow boundaries instead of reading deliberately absent
		// parents. Lack of proof of ancestry must never discard local history.
		shallow, err := repo.Storer.Shallow()
		if err != nil {
			return false, err
		}
		var ignore []plumbing.Hash
		for _, hash := range shallow {
			boundary, err := repo.CommitObject(hash)
			if err != nil {
				return false, err
			}
			ignore = append(ignore, boundary.ParentHashes...)
		}
		fastForward := false
		iter := object.NewCommitPreorderIter(next, nil, ignore)
		defer iter.Close()
		if err := iter.ForEach(func(commit *object.Commit) error {
			if commit.Hash == old.Hash {
				fastForward = true
				return storer.ErrStop
			}
			return nil
		}); err != nil {
			return false, err
		}
		if !fastForward {
			return false, git.ErrNonFastForwardUpdate
		}
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference(branch, hash)); err != nil {
		return false, err
	}
	return true, nil
}

// restoreCacheForSync restores the local Git cache before any network access.
// A corrupt or unavailable backup is best-effort: the normal clone/fetch path
// still runs, but an existing valid cache is never overwritten.
func restoreCacheForSync(
	ctx context.Context,
	currentDir string,
	r *scm.Repository,
	repo typedef.Repository,
	iswiki bool,
	storages []typedef.MultiStorage,
) error {
	if !repo.UseCache {
		return nil
	}
	component := cache.ComponentCode
	if iswiki {
		component = cache.ComponentWiki
	}
	result, err := cache.RestoreComponent(ctx, currentDir, r, component, storages)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		ui.Errorf("Warning: failed to restore %s cache for %s: %s", component, repo.URL, err)
		return nil
	}
	if result.Status == cache.StatusRestored {
		ui.Printf("Restored %s cache for %s from storage %s", component, repo.URL, result.StorageName)
	}
	return nil
}

// Expand 返回一个配置条目实际对应的具体仓库列表。type=repo 原样返回自身；
// type=user/org 通过 GitHub API 展开为成员仓库（继承 cron/storage 等选项）；
// 非法类型返回空切片。CLI 与 executor 共用。
func Expand(repo typedef.Repository) []typedef.Repository {
	return addRepo(repo, nil)
}

// ExpandContext expands a user/org entry using the caller's frozen execution
// configuration (token, retry, and API coordination scope when present).
func ExpandContext(ctx context.Context, repo typedef.Repository) ([]typedef.Repository, error) {
	switch repo.GetType() {
	case typedef.TypeRepo:
		return []typedef.Repository{repo}, nil
	case typedef.TypeUser, typedef.TypeOrg:
		client, err := newGithubClientWithContext(ctx)
		if err != nil {
			return nil, err
		}
		repositories, err := client.GetReposContext(ctx, repo.OrgName, repo.Type)
		if err != nil {
			return nil, err
		}
		return appendConcreteRepositories(nil, repo, repositories), nil
	default:
		return nil, fmt.Errorf("invalid repository type %q", repo.Type)
	}
}
