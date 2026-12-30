package server_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wnarutou/gitrieve/internal/config"
	"github.com/wnarutou/gitrieve/internal/db"
	server "github.com/wnarutou/gitrieve/internal/server"
)

const editorRoute = "/api/config/settings"

func TestSettingsEditorPersistsBulkAndGlobalChanges(t *testing.T) {
	loadTempConfig(t, "")
	require.NoError(t, os.WriteFile(config.Path, []byte(`
repository:
  - {name: ordinary, url: github.com/team/project, type: repo, depth: 1, downloadWiki: true, storage: [old]}
  - {name: personal, url: github.com/person, type: user, depth: 2, downloadWiki: false, storage: [old]}
  - {name: team, type: org, orgName: team, depth: 3, downloadWiki: true, storage: [old]}
storage:
  - {name: old, path: './old', type: file}
githubToken: private-global-token
githubAccounts: [{name: alice, token: private-pool-token}]
server: {authEnabled: true, authToken: private-server-token, custom: keep-me}
extension: {passThrough: preserved}
`), 0o600))
	config.Init()
	testDB, err := db.Initialize(":memory:")
	require.NoError(t, err)
	defer testDB.Close()
	refresher := &recordingScheduleRefresher{}
	original := config.GetIns()
	s := server.NewConfigTestServer(original, testDB, refresher)

	code, response := getJSON(t, s, http.MethodGet, editorRoute, "")
	require.Equal(t, http.StatusOK, code)
	require.NotContains(t, response, "repository")
	data := response["data"].(map[string]any)
	require.Equal(t, float64(3), data["repositoryCount"])
	require.Equal(t, true, data["githubTokenSet"])
	require.Equal(t, true, data["authTokenSet"])
	settings := data["settings"].(map[string]any)
	require.NotContains(t, settings, "repository")
	encoded, err := json.Marshal(response)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "private-")

	before, err := os.ReadFile(config.Path)
	require.NoError(t, err)
	code, response = getJSON(t, s, http.MethodPost, editorRoute+"/preview", `{
		"repositories":{"downloadWiki":false,"depth":3},
		"settings":{"githubToken":"private-preview-token","server":{"port":"8087"}}
	}`)
	require.Equal(t, http.StatusOK, code, "%v", response)
	preview := response["data"].(map[string]any)
	require.Equal(t, float64(0), preview["revision"])
	entries := preview["repositories"].([]any)
	require.Len(t, entries, 3)
	for i, name := range []string{"ordinary", "personal", "team"} {
		require.Equal(t, name, entries[i].(map[string]any)["name"])
	}
	require.Equal(t, []any{map[string]any{"field": "depth", "existing": float64(2), "imported": float64(3)}},
		entries[1].(map[string]any)["changes"])
	require.Equal(t, []any{map[string]any{"field": "downloadWiki", "existing": true, "imported": false}},
		entries[2].(map[string]any)["changes"])
	require.NotEmpty(t, preview["warnings"])
	encoded, err = json.Marshal(response)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "private-")
	afterPreview, err := os.ReadFile(config.Path)
	require.NoError(t, err)
	require.Equal(t, before, afterPreview)
	require.Equal(t, original, s.Cfg())
	require.Empty(t, refresher.configs)

	code, response = getJSON(t, s, http.MethodPost, editorRoute+"/preview", `{"repositories":{"storage":["old"]}}`)
	require.Equal(t, http.StatusOK, code, "%v", response)
	unchanged := response["data"].(map[string]any)
	for _, field := range []string{"repositories", "globals", "server", "warnings"} {
		require.Empty(t, unchanged[field], field)
	}

	code, response = getJSON(t, s, http.MethodPatch, editorRoute, `{
		"revision":0,
		"repositories":{"cron":"@daily","storage":["new"],"allBranches":true,"depth":0,"useCache":true,
			"cloneBatchSize":20,"downloadReleases":true,"downloadDiscussion":true,"downloadIssues":true},
		"settings":{"storage":[{"Name":"new","Type":"file","Path":"./new"}],"githubToken":"",
			"githubAccounts":[{"name":"alice","token":""},{"name":"bob","token":"private-new-token"}],
			"retryBaseDelay":"750ms","githubScheduleJitter":"0s","releaseNumLimit":-1,"cocurrencyNum":7,
			"server":{"host":"127.0.0.1","port":"8087","dbPath":"new.db","logRetentionMonths":4}}
	}`)
	require.Equal(t, http.StatusOK, code, "%v", response)
	staleCode, staleResponse := getJSON(t, s, http.MethodPatch, editorRoute, `{"revision":0,"repositories":{"depth":3}}`)
	require.Equal(t, http.StatusConflict, staleCode, "%v", staleResponse)
	data = response["data"].(map[string]any)
	require.Equal(t, float64(3), data["repositoriesUpdated"])
	require.NotEmpty(t, data["warnings"])
	require.Len(t, refresher.configs, 1)
	published := s.Cfg()
	require.Equal(t, published, refresher.configs[0])
	require.Equal(t, published, config.GetIns())
	for i, repo := range published.Repository {
		require.Equal(t, original.Repository[i].Key(), repo.Key())
		require.Equal(t, original.Repository[i].Type, repo.Type)
		require.Equal(t, original.Repository[i].Name, repo.Name)
		require.Equal(t, original.Repository[i].DownloadWiki, repo.DownloadWiki)
		require.Equal(t, "@daily", repo.Cron)
		require.Equal(t, []string{"new"}, repo.Storage)
		require.True(t, repo.AllBranches && repo.UseCache && repo.DownloadIssues && repo.DownloadDiscussion && repo.DownloadReleases)
		require.Zero(t, repo.Depth)
		require.Equal(t, 20, repo.CloneBatchSize)
	}
	require.Empty(t, published.GitHubToken)
	require.Equal(t, "private-pool-token", published.GitHubAccounts[0].Token)
	require.Equal(t, "private-new-token", published.GitHubAccounts[1].Token)
	require.Equal(t, 750*time.Millisecond, published.RetryBaseDelay)
	require.Zero(t, published.GitHubScheduleJitter)
	require.Equal(t, uint(7), published.ConcurrencyNum)
	require.Equal(t, -1, published.ReleaseNumLimit)
	require.Equal(t, config.ServerSection{Host: "127.0.0.1", Port: "8087", AuthEnabled: true,
		AuthToken: "private-server-token", DbPath: "new.db", LogRetentionMonths: 4}, config.GetServerSection())

	code, response = getJSON(t, s, http.MethodPost, "/api/config/reload", "")
	require.Equal(t, http.StatusOK, code, "%v", response)
	require.Equal(t, published, s.Cfg())
	require.Equal(t, "keep-me", config.GetViper().GetString("server.custom"))
	require.Equal(t, "preserved", config.GetViper().GetString("extension.passThrough"))

	code, response = getJSON(t, s, http.MethodPatch, editorRoute, `{
		"repositories":{"cron":"","storage":[],"allBranches":false,"cloneBatchSize":0,"useCache":false,
			"downloadReleases":false,"downloadWiki":false,"downloadDiscussion":false,"downloadIssues":false},
		"settings":{"storage":[],"githubAccounts":[],"server":{"authEnabled":false,"authToken":""}}
	}`)
	require.Equal(t, http.StatusOK, code, "%v", response)
	code, response = getJSON(t, s, http.MethodPost, "/api/config/reload", "")
	require.Equal(t, http.StatusOK, code, "%v", response)
	require.Empty(t, s.Cfg().Storage)
	require.Empty(t, s.Cfg().GitHubAccounts)
	require.Empty(t, config.GetServerSection().AuthToken)
	require.False(t, config.GetServerSection().AuthEnabled)
	for _, repo := range s.Cfg().Repository {
		require.Empty(t, repo.Storage)
		require.Empty(t, repo.Cron)
		require.False(t, repo.AllBranches || repo.UseCache || repo.DownloadWiki || repo.DownloadIssues || repo.DownloadReleases || repo.DownloadDiscussion)
		require.Zero(t, repo.CloneBatchSize)
	}
}

func TestSettingsEditorRejectsInvalidOrUnwritableChanges(t *testing.T) {
	loadTempConfig(t, "")
	testDB, err := db.Initialize(":memory:")
	require.NoError(t, err)
	defer testDB.Close()
	refresher := &recordingScheduleRefresher{}
	original := config.GetIns()
	originalServer := config.GetServerSection()
	s := server.NewConfigTestServer(original, testDB, refresher)
	before, err := os.ReadFile(config.Path)
	require.NoError(t, err)

	for _, body := range []string{
		`{"settings":{"server":{"port":"0"}}}`,
		`{"repositories":{"cron":"not-valid"}}`,
		`{"repositories":{"cloneBatchSize":12,"useCache":false}}`,
		`{"repositories":{"storage":["missing"]}}`,
		`{"settings":{"server":{"authEnabled":true}}}`,
		`{"settings":{"githubAccounts":[{"name":"alice","token":{"private-bad-token":true}}]}}`,
	} {
		code, response := getJSON(t, s, http.MethodPatch, editorRoute, body)
		require.Equal(t, http.StatusBadRequest, code, "%s: %v", body, response)
		encoded, err := json.Marshal(response)
		require.NoError(t, err)
		require.NotContains(t, string(encoded), "private-bad-token")
	}
	after, err := os.ReadFile(config.Path)
	require.NoError(t, err)
	require.Equal(t, before, after)

	backup := config.Path + ".original"
	require.NoError(t, os.Rename(config.Path, backup))
	require.NoError(t, os.Mkdir(config.Path, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(config.Path, "occupied"), []byte("unchanged"), 0o600))
	code, _ := getJSON(t, s, http.MethodPatch, editorRoute, `{
		"repositories":{"cron":"@daily"},"settings":{"server":{"port":"8089"}}
	}`)
	require.Equal(t, http.StatusInternalServerError, code)
	require.Equal(t, original, config.GetIns())
	require.Equal(t, original, s.Cfg())
	require.Equal(t, originalServer, config.GetServerSection())
	require.Empty(t, refresher.configs)
	after, err = os.ReadFile(backup)
	require.NoError(t, err)
	require.Equal(t, before, after)
	temps, err := filepath.Glob(filepath.Join(filepath.Dir(config.Path), ".gitrieve-config-*"))
	require.NoError(t, err)
	require.Empty(t, temps)
}
