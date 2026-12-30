package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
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
	return replaceConfigFileWithRename(path, content, os.Rename)
}

func replaceConfigFileWithRename(path string, content []byte, rename func(string, string) error) error {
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
	if err := rename(file.Name(), path); !errors.Is(err, syscall.EBUSY) {
		return err
	}

	// A Docker single-file bind mount pins the inode, so rename cannot
	// replace it. Keep the inode and restore the original bytes on failure.
	// Unlike rename, this fallback cannot be atomic across a process crash.
	return rewriteMountedConfig(path, content)
}

func rewriteMountedConfig(path string, content []byte) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("cannot rewrite a mounted configuration that is not a regular file")
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return fmt.Errorf("mounted configuration changed while opening it")
	}
	original, err := io.ReadAll(file)
	if err != nil {
		return err
	}
	return rewriteConfigContents(file, original, content)
}

type configFileWriter interface {
	WriteAt([]byte, int64) (int, error)
	Truncate(int64) error
	Sync() error
}

func rewriteConfigContents(file configFileWriter, original, content []byte) error {
	write := func(data []byte) (int, error) {
		n, err := file.WriteAt(data, 0)
		if err != nil {
			return n, err
		}
		if err := file.Truncate(int64(len(data))); err != nil {
			return n, err
		}
		return n, file.Sync()
	}
	if n, err := write(content); err != nil {
		if n > 0 || len(content) == 0 {
			if _, rollbackErr := write(original); rollbackErr != nil {
				return errors.Join(err, fmt.Errorf("恢复原配置失败，请检查磁盘上的配置文件: %w", rollbackErr))
			}
		}
		return err
	}
	return nil
}
