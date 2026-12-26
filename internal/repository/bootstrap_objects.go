package repository

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/wnarutou/gitrieve/internal/ui"
)

const (
	bootstrapInitialObjectBatch = 64
	// Bound retry work and the number of object IDs passed on the command line.
	bootstrapMaxObjectBatch    = 256
	bootstrapObjectGrowthAfter = 3
	// This deliberately unmatched ref glob gives Git an empty negotiation tip
	// set, including on versions that don't support the noop negotiator. If we
	// advertise our commits as haves, servers can assume their blobs are also
	// local and exclude the very objects we're explicitly requesting.
	bootstrapNoHaves = "--negotiation-tip=refs/gitrieve/bootstrap-no-haves/*"
)

func bootstrapObjectCount(args []string) int {
	for _, arg := range args {
		if strings.HasPrefix(arg, "--depth=") || strings.HasPrefix(arg, "--deepen=") {
			return 0
		}
	}
	if sep := slices.Index(args, "--"); sep >= 0 {
		return max(0, len(args)-sep-2)
	}
	return 0
}

func missingBootstrapObjects(ctx context.Context, stage string, run bootstrapRunner) ([]string, error) {
	// Unlike a checkout or cat-file, this traversal reports missing objects
	// without asking Git's promisor remote to fetch them implicitly.
	out, err := run(ctx, stage, "rev-list", "--objects", "--all", "--no-object-names", "--missing=print")
	if err != nil {
		return nil, fmt.Errorf("list missing Git objects: %w", err)
	}
	var missing []string
	for len(out) > 0 {
		var line string
		line, out, _ = strings.Cut(out, "\n")
		if oid, ok := strings.CutPrefix(strings.TrimSpace(line), "?"); ok {
			if !plumbing.IsHash(oid) {
				return nil, errors.New("invalid object ID in missing Git objects")
			}
			missing = append(missing, oid)
		}
	}
	slices.Sort(missing)
	return slices.Compact(missing), nil
}

func hydrateBootstrapObjects(ctx context.Context, stage, remoteURL string, run bootstrapRunner) error {
	return hydrateGitObjects(ctx, stage, remoteURL, "initial clone", "initial-objects", run)
}

func hydrateGitObjects(ctx context.Context, stage, remoteURL, phase, diagnosticPhase string, run bootstrapRunner) error {
	missing, err := missingBootstrapObjects(ctx, stage, run)
	if err != nil || len(missing) == 0 {
		return err
	}
	ui.Printf("Git %s: %d missing objects; fetching in adaptive batches (starting at %d, max %d)", phase, len(missing), bootstrapInitialObjectBatch, bootstrapMaxObjectBatch)
	for completed, limit, successes := 0, bootstrapInitialObjectBatch, 0; completed < len(missing); {
		size := min(limit, len(missing)-completed)
		attempt := nativeGitAttempt{phase: diagnosticPhase, batch: size}
		if size == 1 {
			// missingBootstrapObjects has already validated each object ID.
			attempt.oidPrefix = missing[completed][:12]
		}
		args := append([]string{"-c", "protocol.version=2", "fetch", bootstrapNoHaves, "--no-tags", "--no-recurse-submodules", "--filter=blob:none", "--", remoteURL}, missing[completed:completed+size]...)
		if _, err := run(attempt.bind(ctx), stage, args...); err != nil {
			if retryableGitEOF(err) && size > 1 {
				limit = size / 2
				successes = 0
				ui.Printf("Git %s: interrupted object batch; reducing batch size to %d", phase, limit)
				continue
			}
			return fmt.Errorf("fetch %s objects (previous batches retained): %w", phase, err)
		}
		completed += size
		ui.Printf("Git %s: object batch saved (%d/%d missing objects fetched this run)", phase, completed, len(missing))
		if limit == bootstrapMaxObjectBatch || len(missing)-completed <= limit {
			continue
		}
		successes++
		if successes == bootstrapObjectGrowthAfter {
			limit = min(limit*2, bootstrapMaxObjectBatch)
			successes = 0
			ui.Printf("Git %s: consecutive object batches saved; increasing batch size to %d", phase, limit)
		}
	}
	remaining, err := missingBootstrapObjects(ctx, stage, run)
	if err != nil {
		return err
	}
	if len(remaining) != 0 {
		return fmt.Errorf("%s is still incomplete: %d reachable objects missing", phase, len(remaining))
	}
	return nil
}

func finishBootstrapPartialClone(stage, remoteURL string) error {
	// Git can register the fetch URL or the temporary remote as a promisor and
	// tolerate missing objects during fsck. Rebuild only this owned staging
	// config, then clear promisor pack markers before strict offline fsck.
	cfg := config.NewConfig()
	cfg.Remotes["origin"] = &config.RemoteConfig{
		Name: "origin", URLs: []string{remoteURL},
		Fetch: []config.RefSpec{config.RefSpec(fmt.Sprintf(config.DefaultFetchRefSpec, "origin"))},
	}
	if err := newGitStorage(stage).SetConfig(cfg); err != nil {
		return fmt.Errorf("clear initial clone partial configuration: %w", err)
	}
	markers, err := filepath.Glob(filepath.Join(stage, ".git", "objects", "pack", "*.promisor"))
	if err != nil {
		return err
	}
	for _, marker := range markers {
		if err := os.Remove(marker); err != nil {
			return fmt.Errorf("clear initial clone promisor marker: %w", err)
		}
	}
	return nil
}
