package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/viper"
	"gopkg.in/yaml.v3"
)

func (d DurationString) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

func (d *DurationString) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return fmt.Errorf("expected a duration string")
	}
	duration, err := time.ParseDuration(text)
	if err != nil {
		return fmt.Errorf("invalid duration")
	}
	*d = DurationString(duration)
	return nil
}

// RuntimeConfig applies the normal config defaults to the edited settings.
func (d ExportConfig) RuntimeConfig() *Config {
	cfg := &Config{
		Repository: d.Repository, Storage: d.Storage,
		GitHubToken: d.GitHubToken, GitHubAccounts: d.GitHubAccounts,
		GitHubAccountConcurrency:    d.GitHubAccountConcurrency,
		ConcurrencyNum:              d.ConcurrencyNum,
		ReleaseSizeLimit:            d.ReleaseSizeLimit,
		ReleaseNumLimit:             d.ReleaseNumLimit,
		RetryMaxCount:               d.RetryMaxCount,
		RetryBaseDelay:              time.Duration(d.RetryBaseDelay),
		SyncOverdueGrace:            time.Duration(d.SyncOverdueGrace),
		SyncStuckThreshold:          time.Duration(d.SyncStuckThreshold),
		GitHubAPIConcurrency:        d.GitHubAPIConcurrency,
		GitHubMinRequestInterval:    time.Duration(d.GitHubMinRequestInterval),
		GitHubLowRemainingThreshold: d.GitHubLowRemainingThreshold,
		GitHubScheduleJitter:        time.Duration(d.GitHubScheduleJitter),
	}
	seedDefaults(cfg)
	return cfg
}

// PersistAndPublishSettings stages both the server section and runtime settings
// without touching published state. Only after replacement succeeds do readers
// see the new configuration generation.
func PersistAndPublishSettings(cfg *Config, server ServerSection, install func(*Config)) (*Config, error) {
	stateMu.Lock()
	defer stateMu.Unlock()
	if vp == nil {
		return nil, fmt.Errorf("config not initialized")
	}
	path, err := filepath.EvalSymlinks(Path)
	if err != nil {
		return nil, err
	}
	staged := viper.New()
	if err := staged.MergeConfigMap(cloneViperSettings(vp.AllSettings())); err != nil {
		return nil, err
	}
	setSnapshotValues(staged, cfg)
	staged.Set("server.host", server.Host)
	staged.Set("server.port", server.Port)
	staged.Set("server.authEnabled", server.AuthEnabled)
	staged.Set("server.authToken", server.AuthToken)
	staged.Set("server.dbPath", server.DbPath)
	staged.Set("server.logRetentionMonths", server.LogRetentionMonths)
	content, err := yaml.Marshal(staged.AllSettings())
	if err != nil {
		return nil, fmt.Errorf("could not encode configuration")
	}
	nextViper := viper.New()
	nextViper.SetConfigFile(Path)
	if err := nextViper.ReadConfig(bytes.NewReader(content)); err != nil {
		return nil, fmt.Errorf("could not read staged configuration")
	}
	if err := replaceConfigFile(path, content); err != nil {
		return nil, err
	}
	return publishSnapshotLocked(cfg, nextViper, install), nil
}

func replaceConfigFile(path string, content []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".gitrieve-config-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(content)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
