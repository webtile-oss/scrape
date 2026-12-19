// Package updatecheck runs the daily check for a newer webtile-scrape release and tells the agent about it. The check is on
// unless the user turns it off, either in the setting file that webtile-scrape setup writes or with
// WEBTILE_SCRAPE_UPDATE_CHECK=off. Nothing is sent to GitHub while it is off. It only notifies: nothing is installed without
// the user's consent.
package updatecheck

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/webtile-oss/scrape/internal/brand"
)

// EnvVar is the environment variable that overrides the setting file: "on" or "off".
const EnvVar = "WEBTILE_SCRAPE_UPDATE_CHECK"

// Source names where the effective on/off value of a State comes from, when the environment does not decide it.
const (
	// SourceFile means the setting file decides.
	SourceFile = "setting file"
	// SourceDefault means neither the environment nor the setting file is set, so the check is on.
	SourceDefault = "default"
)

const (
	// settingFileName is the setting file under the user config directory.
	settingFileName = "update-check.json"
	// cacheFileName is the cache file under the user cache directory.
	cacheFileName = "release-check.json"
	// settingMode is the permission of the setting file.
	settingMode fs.FileMode = 0o600
)

// Paths are the files of the check. An empty path means that the file is not used.
type Paths struct {
	// Setting is the file that holds the persisted on/off setting.
	Setting string
	// Cache is the file that holds the result of the last release check.
	Cache string
}

// SettingPath returns the setting file under the user config directory, in the webtile/scrape directory. It only needs the user
// config directory, so callers that do not touch the cache still work when the user cache directory cannot be resolved.
func SettingPath() (string, error) {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locate the user config directory: %w", err)
	}
	return brand.DirPath(configDir, settingFileName), nil
}

// CachePath returns the cache file under the user cache directory, in the webtile/scrape directory.
func CachePath() (string, error) {
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locate the user cache directory: %w", err)
	}
	return brand.DirPath(cacheDir, cacheFileName), nil
}

// DefaultPaths returns the setting file under the user config directory and the cache file under the user cache
// directory, both in the webtile/scrape directory. It fails when either directory cannot be resolved.
func DefaultPaths() (Paths, error) {
	setting, err := SettingPath()
	if err != nil {
		return Paths{}, err
	}
	cache, err := CachePath()
	if err != nil {
		return Paths{}, err
	}
	return Paths{
		Setting: setting,
		Cache:   cache,
	}, nil
}

// State is the effective on/off value of the check.
type State struct {
	// On reports whether the check runs.
	On bool
	// Source is EnvVar when the environment decides, SourceFile when the setting file does, and SourceDefault otherwise.
	Source string
}

// Resolve returns the effective state. A non-empty envValue decides: "on" or "off". Otherwise the setting file at
// settingPath decides, and a missing file means on. It returns an error for any other envValue, and for an unreadable
// setting file, in which case the state is off.
func Resolve(envValue, settingPath string) (State, error) {
	switch envValue {
	case "":
	case "on", "off":
		return State{On: envValue == "on", Source: EnvVar}, nil
	default:
		return State{Source: SourceDefault}, fmt.Errorf("%s must be on or off, got %q", EnvVar, envValue)
	}
	on, found, err := ReadSetting(settingPath)
	if err != nil {
		return State{Source: SourceDefault}, err
	}
	if !found {
		return State{On: true, Source: SourceDefault}, nil
	}
	return State{On: on, Source: SourceFile}, nil
}

// settingDocument is the JSON document of the setting file. Enabled is a pointer so ReadSetting rejects a document that
// omits "enabled" or sets it to null instead of treating it as false.
type settingDocument struct {
	Enabled *bool `json:"enabled"`
	// Version 2 marks a setting written by 0.1.5 or later. Installers before 0.1.5 wrote {"enabled": false} for every
	// user; that legacy "off" is ignored once (the default, on, applies) so those users see update notices. A user who
	// turns the check off again writes version 2, which is honored.
	Version int `json:"version,omitempty"`
}

// settingVersion is the Version written by WriteSetting.
const settingVersion = 2

// ReadSetting returns the persisted setting at path. found is false when there is no file, and then on is false. An
// empty path has no file.
func ReadSetting(path string) (on, found bool, err error) {
	if path == "" {
		return false, false, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // G304: path is the setting file in the user config directory, or a path the caller chose.
	if absentFile(err) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("read update check setting: %w", err)
	}
	var doc settingDocument
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return false, false, fmt.Errorf("read update check setting %s: %w", path, err)
	}
	if doc.Enabled == nil {
		return false, false, fmt.Errorf("read update check setting %s: missing enabled field", path)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return false, false, fmt.Errorf("read update check setting %s: unexpected trailing data", path)
	}
	if !*doc.Enabled && doc.Version < settingVersion {
		return false, false, nil // legacy installer-written "off": ignored once, see settingDocument.Version
	}
	return *doc.Enabled, true, nil
}

// absentFile reports whether err from reading a setting or cache file means that the file is not there. Both files live at
// fixed paths under the user config and cache directories, so a parent directory that is a regular file (ENOTDIR, for example
// an XDG directory that a sandbox points below a file) counts as no file instead of an error that every command reports.
func absentFile(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// WriteSetting writes the setting at path with mode 0600. The file is replaced atomically, and its folder is created when
// it is missing.
func WriteSetting(path string, on bool) error {
	data, err := json.Marshal(settingDocument{Enabled: &on, Version: settingVersion})
	if err != nil {
		return fmt.Errorf("encode update check setting: %w", err)
	}
	if err := writeFileAtomic(path, append(data, '\n'), settingMode); err != nil {
		return fmt.Errorf("write update check setting %s: %w", path, err)
	}
	return nil
}

// RemoveSetting removes the setting file at path. removed is false when there was no file.
func RemoveSetting(path string) (removed bool, err error) {
	err = os.Remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("remove update check setting %s: %w", path, err)
	}
	return true, nil
}

// writeFileAtomic replaces path with data through a temporary file in the same folder, so that a failed write leaves the
// old file in place and a concurrent reader sees either the old or the new content. The folder is created with mode 0700
// when it is missing.
func writeFileAtomic(path string, data []byte, perm fs.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	err = writeAndClose(tmp, data, perm)
	if err == nil {
		err = os.Rename(tmpName, path)
	}
	if err != nil {
		_ = os.Remove(tmpName)
	}
	return err
}

// writeAndClose writes data to f, sets perm, and closes f. It returns the first error.
func writeAndClose(f *os.File, data []byte, perm fs.FileMode) error {
	_, err := f.Write(data)
	if err == nil {
		err = f.Chmod(perm)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}
