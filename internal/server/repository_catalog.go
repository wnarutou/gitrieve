package server

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/wnarutou/gitrieve/internal/config"
	"github.com/wnarutou/gitrieve/internal/db"
	"github.com/wnarutou/gitrieve/internal/typedef"
)

// Compiled once per API configuration publication. Never cache facts or time-
// dependent health here. Both views preserve original order for exact ties.
type repositoryCatalog struct {
	entries                      []repositoryCatalogEntry
	attentionOrder               []int
	groupKeys                    map[string]bool
	jobURLs                      map[string]string
	overdueGrace, stuckThreshold time.Duration
}

type repositoryCatalogEntry struct {
	repo                     typedef.Repository
	key, lowerName, lowerURL string
	group                    bool
	schedule                 cron.Schedule
	scheduleErr              error
}

func newRepositoryCatalog(cfg *config.Config) *repositoryCatalog {
	c := &repositoryCatalog{groupKeys: make(map[string]bool), jobURLs: make(map[string]string), overdueGrace: config.DefaultSyncOverdueGrace, stuckThreshold: config.DefaultSyncStuckThreshold}
	if cfg == nil {
		return c
	}
	if cfg.SyncOverdueGrace > 0 {
		c.overdueGrace = cfg.SyncOverdueGrace
	}
	if cfg.SyncStuckThreshold > 0 {
		c.stuckThreshold = cfg.SyncStuckThreshold
	}
	for _, repo := range cfg.Repository {
		key := repo.Key()
		if _, ok := c.jobURLs[key]; key != "" && !ok {
			c.jobURLs[key] = repo.URL
		}
		repo.URL = repo.EffectiveURL()
		schedule, scheduleErr := parseRepositorySchedule(repo.Cron)
		group := repo.GetType() == typedef.TypeOrg || repo.GetType() == typedef.TypeUser
		if group && key != "" {
			c.groupKeys[key] = true
		}
		c.attentionOrder = append(c.attentionOrder, len(c.entries))
		c.entries = append(c.entries, repositoryCatalogEntry{repo: repo, key: key, lowerName: strings.ToLower(repo.Name), lowerURL: strings.ToLower(repo.URL), group: group, schedule: schedule, scheduleErr: scheduleErr})
	}
	sort.SliceStable(c.attentionOrder, func(i, j int) bool {
		left, right := c.entries[c.attentionOrder[i]], c.entries[c.attentionOrder[j]]
		if left.lowerName != right.lowerName {
			return left.lowerName < right.lowerName
		}
		return left.key < right.key
	})
	return c
}

func (a *API) repositoryCatalogSnapshot() *repositoryCatalog {
	a.configMu.RLock()
	defer a.configMu.RUnlock()
	return a.catalog
}

func (e repositoryCatalogEntry) matches(needle string) bool {
	return needle == "" || strings.Contains(e.lowerName, needle) || strings.Contains(e.lowerURL, needle)
}

func (c *repositoryCatalog) runScope(needle string) db.RepositoryRunScope {
	var scope db.RepositoryRunScope
	for _, e := range c.entries {
		if e.key == "" || !e.matches(needle) {
			continue
		}
		if e.group {
			scope.Groups = append(scope.Groups, e.key)
		} else {
			scope.Keys = append(scope.Keys, e.key)
		}
	}
	return scope
}

func (c *repositoryCatalog) match(stats map[string]db.RepositoryRunStats, needle string, now time.Time, attentionOrder bool) []RepositoryOverview {
	groups := make(map[string]db.RepositoryRunStats, len(c.groupKeys))
	if len(c.groupKeys) > 0 {
		for key, member := range stats {
			for i := 0; i < len(key); i++ {
				if key[i] == '/' && c.groupKeys[key[:i]] {
					prefix := key[:i]
					aggregate, found := groups[prefix]
					mergeRepositoryMember(&aggregate, member, found)
					groups[prefix] = aggregate
				}
			}
		}
	}
	capacity := len(c.entries)
	if needle != "" {
		capacity = min(capacity, len(stats)+20)
	}
	matched := make([]RepositoryOverview, 0, capacity)
	for i := range c.entries {
		if attentionOrder {
			i = c.attentionOrder[i]
		}
		e := c.entries[i]
		if !e.matches(needle) {
			continue
		}
		source := stats
		if e.group {
			source = groups
		}
		data, ok := source[e.key]
		matched = append(matched, repositoryOverviewAt(e.repo, data, ok, e.schedule, e.scheduleErr, now, c.overdueGrace, c.stuckThreshold))
	}
	return matched
}

func repositoryPageStart(total, page, limit int) int {
	if page > 1+total/limit {
		return total
	}
	return (page - 1) * limit
}

func attentionPage(in []RepositoryOverview, direction string, page, limit int) []RepositoryOverview {
	var buckets [8][]int
	for i, repo := range in {
		r := attentionRank(repo)
		buckets[r] = append(buckets[r], i)
	}
	start := repositoryPageStart(len(in), page, limit)
	out := make([]RepositoryOverview, 0, min(len(in)-start, limit))
	for i := range buckets {
		rank := i
		if direction == "desc" {
			rank = len(buckets) - 1 - i
		}
		bucket := buckets[rank]
		if start >= len(bucket) {
			start -= len(bucket)
			continue
		}
		for _, j := range bucket[start:] {
			out = append(out, in[j])
			if len(out) == limit {
				return out
			}
		}
		start = 0
	}
	return out
}

func hydrateProjectedRepositoryPage(ctx context.Context, reader *db.RepositoryRunReader, page []RepositoryOverview) error {
	ids := make([]string, 0, len(page))
	for _, repo := range page {
		if repo.LastAttemptTime != nil {
			ids = append(ids, repo.LatestExecutionID)
		}
	}
	messages, err := reader.LatestErrors(ctx, ids)
	if err != nil {
		return err
	}
	for i := range page {
		if page[i].LastAttemptTime != nil {
			page[i].LastErrorMessage = messages[page[i].LatestExecutionID]
		}
	}
	return nil
}
