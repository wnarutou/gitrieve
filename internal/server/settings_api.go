package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/wnarutou/gitrieve/internal/config"
	"github.com/wnarutou/gitrieve/internal/typedef"
)

type repositorySettingsPatch struct {
	Cron               *string   `json:"cron"`
	Storage            *[]string `json:"storage"`
	UseCache           *bool     `json:"useCache"`
	AllBranches        *bool     `json:"allBranches"`
	Depth              *int      `json:"depth"`
	CloneBatchSize     *int      `json:"cloneBatchSize"`
	DownloadReleases   *bool     `json:"downloadReleases"`
	DownloadIssues     *bool     `json:"downloadIssues"`
	DownloadWiki       *bool     `json:"downloadWiki"`
	DownloadDiscussion *bool     `json:"downloadDiscussion"`
}

func applySetting[T any](target *T, value *T) {
	if value != nil {
		*target = *value
	}
}

func (p repositorySettingsPatch) apply(repo *typedef.Repository) {
	applySetting(&repo.Cron, p.Cron)
	applySetting(&repo.Storage, p.Storage)
	applySetting(&repo.UseCache, p.UseCache)
	applySetting(&repo.AllBranches, p.AllBranches)
	applySetting(&repo.Depth, p.Depth)
	applySetting(&repo.CloneBatchSize, p.CloneBatchSize)
	applySetting(&repo.DownloadReleases, p.DownloadReleases)
	applySetting(&repo.DownloadIssues, p.DownloadIssues)
	applySetting(&repo.DownloadWiki, p.DownloadWiki)
	applySetting(&repo.DownloadDiscussion, p.DownloadDiscussion)
}

type settingsPatch struct {
	Settings     json.RawMessage         `json:"settings"`
	Repositories repositorySettingsPatch `json:"repositories"`
	Revision     *uint64                 `json:"revision"`
}

type settingsEntryChange struct {
	Index   int           `json:"index"`
	Name    string        `json:"name"`
	Type    string        `json:"type"`
	Changes []FieldChange `json:"changes"`
}

type settingsPreview struct {
	Revision     uint64                `json:"revision"`
	Repositories []settingsEntryChange `json:"repositories"`
	Storages     StorageDiff           `json:"storages"`
	Globals      []FieldChange         `json:"globals"`
	Server       []FieldChange         `json:"server"`
	Warnings     []string              `json:"warnings"`
}

func decodeSettingsJSON(r io.Reader, target any) bool {
	decoder := json.NewDecoder(r)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return false
	}
	return decoder.Decode(new(any)) == io.EOF
}

// GetSettings supplies the editor with current values but never returns credentials.
func (a *API) GetSettings(c *gin.Context) {
	a.configMu.RLock()
	defer a.configMu.RUnlock()
	doc := config.NewExportDocument(config.Clone(a.config), config.GetServerSection())
	githubTokenSet, authTokenSet := doc.GitHubToken != "", doc.Server.AuthToken != ""
	doc.GitHubToken, doc.Server.AuthToken = "", ""
	for i := range doc.GitHubAccounts {
		doc.GitHubAccounts[i].Token = ""
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, Response{Code: 200, Data: gin.H{
		"settings": doc, "repositoryCount": len(doc.Repository),
		"githubTokenSet": githubTokenSet, "authTokenSet": authTokenSet,
	}})
}

// SaveSettings overlays only fields supplied by the editor. The settings object
// cannot edit repository identities; the separate patch applies to every entry.
func (a *API) SaveSettings(c *gin.Context) {
	a.editSettings(c, false)
}

// PreviewSettings validates the same patch as SaveSettings without publishing
// or writing anything. The revision guards the subsequent confirmation.
func (a *API) PreviewSettings(c *gin.Context) {
	a.editSettings(c, true)
}

func (a *API) editSettings(c *gin.Context, previewOnly bool) {
	var patch settingsPatch
	if !decodeSettingsJSON(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20), &patch) {
		c.JSON(http.StatusBadRequest, Response{Code: 400, Message: "配置请求格式错误或包含未知字段"})
		return
	}

	a.configMu.Lock()
	defer a.configMu.Unlock()
	if patch.Revision != nil && *patch.Revision != a.configRevision {
		c.JSON(http.StatusConflict, Response{Code: 409, Message: "配置在预览后已变更，请重新预览并确认。"})
		return
	}
	current := a.config
	server := config.GetServerSection()
	doc := config.NewExportDocument(config.Clone(current), server)
	if len(patch.Settings) > 0 && !decodeSettingsJSON(strings.NewReader(string(patch.Settings)), &doc) {
		c.JSON(http.StatusBadRequest, Response{Code: 400, Message: "全局或 Server 配置格式错误，请检查字段（时间间隔示例：200ms、5s、30m）"})
		return
	}

	// A blank token for an existing account keeps that account's credential.
	// An empty account list clears the pool; new accounts require a token.
	tokens := make(map[string]string, len(current.GitHubAccounts))
	for _, account := range current.GitHubAccounts {
		tokens[strings.TrimSpace(account.Name)] = account.Token
	}
	for i, account := range doc.GitHubAccounts {
		if account.Token == "" {
			doc.GitHubAccounts[i].Token = tokens[strings.TrimSpace(account.Name)]
		}
	}

	var repositoryChanges []settingsEntryChange
	for i := range doc.Repository {
		repo := &doc.Repository[i]
		before := *repo
		patch.Repositories.apply(repo)
		if stringSetEq(before.Storage, repo.Storage) && stringSetEq(repo.Storage, before.Storage) {
			repo.Storage = before.Storage
		}
		if changes := repoFieldChanges(before, *repo); len(changes) > 0 {
			repositoryChanges = append(repositoryChanges, settingsEntryChange{
				Index: i + 1, Name: repo.Name, Type: repo.GetType(), Changes: changes,
			})
		}
	}

	if errs := validateSettings(doc); len(errs) > 0 {
		c.JSON(http.StatusBadRequest, Response{Code: 400, Message: "配置校验失败", Data: ImportErrorData{Errors: errs}})
		return
	}
	next := doc.RuntimeConfig()
	warnings := buildWarnings(diffServer(server, doc.Server))
	if previewOnly {
		effective := config.NewExportDocument(next, doc.Server)
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, Response{Code: 200, Data: settingsPreview{
			Revision: a.configRevision, Repositories: repositoryChanges,
			Storages: diffStorages(current.Storage, next.Storage),
			Globals:  diffGlobals(current, &effective), Server: diffServer(server, doc.Server),
			Warnings: warnings,
		}})
		return
	}
	published, err := config.PersistAndPublishSettings(next, doc.Server, a.installPublishedConfig)
	if err != nil {
		c.JSON(http.StatusInternalServerError, Response{Code: 500, Message: "配置未保存，运行配置未更改: " + err.Error()})
		return
	}
	if warning := a.refreshSchedules(published); warning != "" {
		warnings = append(warnings, warning)
	}
	c.JSON(http.StatusOK, Response{Code: 200, Data: gin.H{"repositoriesUpdated": len(repositoryChanges), "warnings": warnings}})
}

func validateSettings(doc config.ExportConfig) []string {
	// Repository identity is not editable here. Do not reject a legacy file
	// solely because two pre-existing entries share an identity.
	repositories := doc.Repository
	doc.Repository = nil
	errs := config.ValidateImport(&doc)
	storages := make(map[string]bool, len(doc.Storage))
	for _, st := range doc.Storage {
		storages[st.Name] = true
		if strings.TrimSpace(st.Name) == "" || strings.TrimSpace(st.Path) == "" {
			errs = append(errs, fmt.Sprintf("存储 %q：名称和路径不能为空", st.Name))
		}
	}
	for _, repo := range repositories {
		if _, err := parseRepositorySchedule(repo.Cron); err != nil {
			errs = append(errs, fmt.Sprintf("仓库 %q：Cron 无效 (%s)", repo.Name, err))
		}
		if repo.Depth < 0 {
			errs = append(errs, fmt.Sprintf("仓库 %q：克隆深度不能为负数", repo.Name))
		}
		if err := repo.ValidateCloneBatchSize(); err != nil {
			errs = append(errs, fmt.Sprintf("仓库 %q：%s", repo.Name, err))
		}
		seen := make(map[string]bool, len(repo.Storage))
		for _, name := range repo.Storage {
			if !storages[name] || seen[name] {
				errs = append(errs, fmt.Sprintf("仓库 %q：存储 %q 不存在或被重复选择", repo.Name, name))
			}
			seen[name] = true
		}
	}
	if port, err := strconv.Atoi(doc.Server.Port); err != nil || port < 1 || port > 65535 {
		errs = append(errs, "Server 端口必须在 1–65535 之间")
	}
	if strings.TrimSpace(doc.Server.Host) == "" || strings.TrimSpace(doc.Server.DbPath) == "" {
		errs = append(errs, "Server 监听地址和数据库路径不能为空")
	}
	if doc.Server.LogRetentionMonths < 1 {
		errs = append(errs, "Server 日志保留月数必须大于 0")
	}
	if doc.Server.AuthEnabled && strings.TrimSpace(doc.Server.AuthToken) == "" {
		errs = append(errs, "启用 Server 认证时必须设置令牌")
	}
	return errs
}
