package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/wnarutou/gitrieve/internal/config"
	"github.com/wnarutou/gitrieve/internal/db"
	"github.com/wnarutou/gitrieve/internal/typedef"
)

func BenchmarkListPagesLargeHistory(b *testing.B) {
	d, err := db.Initialize(filepath.Join(b.TempDir(), "history.db"))
	require.NoError(b, err)
	b.Cleanup(func() { _ = d.Close() })
	// 6,000 configured repositories, plus old keys whose executions are still
	// retained in Jobs. The fixture is fixed for before/after measurements.
	const executions = 600_000
	_, err = d.Exec(`WITH RECURSIVE seq(n) AS (VALUES(0) UNION ALL SELECT n+1 FROM seq WHERE n+1<?)
		INSERT INTO executions(id, job_name, repo_key, start_time, status)
		SELECT printf('run-%06d',n), printf('repository-%05d',n%18000),
			printf('host/org/repository-%05d',n%18000), datetime('2026-01-01',printf('+%d seconds',n)),
			CASE WHEN n>=594000 AND n%10=0 THEN 'running' WHEN n%100=0 THEN 'failed' ELSE 'completed' END
		FROM seq`, executions)
	require.NoError(b, err)
	cfg := &config.Config{}
	for i := range 6000 {
		name := fmt.Sprintf("repository-%05d", i)
		cfg.Repository = append(cfg.Repository, typedef.Repository{Name: name, URL: "host/org/" + name, Cron: "0 * * * *"})
	}
	a := NewAPI(cfg, d, nil)
	b.Cleanup(func() { _ = a.Close() })
	router := gin.New()
	router.GET("/api/jobs", a.GetJobs)
	router.GET("/api/repositories", a.GetRepositories)

	for _, tc := range []struct{ name, path string }{
		{"Jobs", "/api/jobs"},
		{"JobsRunning", "/api/jobs?status=running"},
		{"Repositories", "/api/repositories"},
		{"RepositoriesSearch", "/api/repositories?search=repository-00000"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				response := httptest.NewRecorder()
				router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, tc.path, nil))
				if response.Code != http.StatusOK {
					b.Fatalf("GET %s: %d %s", tc.path, response.Code, response.Body.String())
				}
			}
		})
	}
}
