package settings

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Settings contains only non-secret settings supported by schema version 1.
type Settings struct {
	Version        int           `json:"version"`
	Workspace      string        `json:"workspace"`
	Frontend       string        `json:"frontend"`
	File           string        `json:"file"`
	Backend        string        `json:"backend"`
	Concurrency    int           `json:"concurrency"`
	Offline        bool          `json:"offline"`
	Format         string        `json:"format"`
	Quiet          bool          `json:"quiet"`
	NoColor        bool          `json:"no_color"`
	NonInteractive bool          `json:"non_interactive"`
	StorageRoot    string        `json:"storage_root"`
	GracePeriod    time.Duration `json:"grace_period"`
}

// MarshalJSON renders durations using the same human-readable syntax as YAML.
func (s Settings) MarshalJSON() ([]byte, error) {
	type plain Settings
	return json.Marshal(struct {
		plain
		GracePeriod string `json:"grace_period"`
	}{plain: plain(s), GracePeriod: s.GracePeriod.String()})
}

// Effective includes the origin of each effective field.
type Effective struct {
	Settings Settings          `json:"settings"`
	Sources  map[string]string `json:"sources"`
}

// Options controls discovery and explicitly supplied overrides. Override keys are
// YAML field names; their CLI hyphenated spellings are also accepted.
type Options struct {
	Dir            string
	UserConfig     string
	ProjectConfig  string
	ExplicitConfig bool
	LookupEnv      func(string) (string, bool)
	Overrides      map[string]string
}

// InvalidError identifies invalid settings rather than infrastructure failures.
type InvalidError struct {
	Err error
}

func (e *InvalidError) Error() string { return e.Err.Error() }
func (e *InvalidError) Unwrap() error { return e.Err }

// IsInvalid reports whether err is a settings diagnostic, including wrapped errors.
func IsInvalid(err error) bool {
	var invalid *InvalidError
	return errors.As(err, &invalid)
}

func invalidf(format string, args ...any) error {
	return &InvalidError{Err: fmt.Errorf(format, args...)}
}

var fields = []struct{ key, env string }{
	{"workspace", "NOD_WORKSPACE"},
	{"frontend", "NOD_FRONTEND"},
	{"file", "NOD_FILE"},
	{"backend", "NOD_BACKEND"},
	{"concurrency", "NOD_CONCURRENCY"},
	{"offline", "NOD_OFFLINE"},
	{"format", "NOD_FORMAT"},
	{"quiet", "NOD_QUIET"},
	{"no_color", "NOD_NO_COLOR"},
	{"non_interactive", "NOD_NON_INTERACTIVE"},
	{"storage.root", "NOD_STORAGE_ROOT"},
	{"grace_period", "NOD_GRACE_PERIOD"},
}

func canonicalKey(key string) string {
	key = strings.ReplaceAll(key, "-", "_")
	if key == "storage_root" {
		return "storage.root"
	}
	return key
}

func invocationDir(dir string) (string, error) {
	if dir == "" {
		var err error
		dir, err = os.Getwd()
		if err != nil {
			return "", fmt.Errorf("get invocation directory: %w", err)
		}
	}
	return filepath.Abs(dir)
}

func resolvePath(value, dir string) string {
	if filepath.IsAbs(value) {
		return filepath.Clean(value)
	}
	return filepath.Join(dir, value)
}

func userConfigPath(path, dir string) (string, error) {
	if path != "" {
		return resolvePath(path, dir), nil
	}
	root, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("find user configuration directory: %w", err)
	}
	return resolvePath(filepath.Join(root, "nod", "config.yaml"), dir), nil
}

func defaultStorage(lookup func(string) (string, bool)) (string, error) {
	if runtime.GOOS == "windows" {
		root, err := os.UserConfigDir()
		if err != nil {
			return "", fmt.Errorf("find user state directory: %w", err)
		}
		return filepath.Join(root, "nod", "state"), nil
	}
	if runtime.GOOS != "darwin" {
		if root, ok := lookup("XDG_STATE_HOME"); ok && root != "" {
			if !filepath.IsAbs(root) {
				return "", invalidf("XDG_STATE_HOME must be absolute")
			}
			return filepath.Join(root, "nod"), nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find user home directory: %w", err)
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "nod"), nil
	}
	return filepath.Join(home, ".local", "state", "nod"), nil
}

// Load discovers and validates user/project files, then applies environment and
// flag overrides. A present empty value is always an error, not an unset value.
// On failure it returns accumulated settings for diagnostic rendering only,
// including a valid format override from the environment or flags. Fields from
// malformed configuration documents are never applied.
func Load(opts Options) (Effective, error) {
	dir, err := invocationDir(opts.Dir)
	if err != nil {
		return Effective{}, err
	}
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	storage, err := defaultStorage(lookup)
	if err != nil {
		return Effective{}, err
	}
	effective := Effective{
		Settings: Settings{
			Version: 1, Workspace: dir, Frontend: "json",
			File: filepath.Join(dir, "nod.workflow.json"), Backend: "local",
			Format: "text", StorageRoot: storage, GracePeriod: 2 * time.Second,
		},
		Sources: map[string]string{"version": "default"},
	}
	for _, field := range fields {
		effective.Sources[field.key] = "default"
	}
	fail := func(err error) (Effective, error) {
		if format, ok := lookup("NOD_FORMAT"); ok && (format == "text" || format == "json") {
			effective.Settings.Format = format
			effective.Sources["format"] = "env"
		}
		if format, ok := opts.Overrides["format"]; ok && (format == "text" || format == "json") {
			effective.Settings.Format = format
			effective.Sources["format"] = "flag"
		}
		return effective, err
	}
	userPath, err := userConfigPath(opts.UserConfig, dir)
	if err != nil {
		return fail(err)
	}
	user, _, err := readConfig(userPath, false, false)
	if err != nil {
		return fail(err)
	}
	if err := apply(&effective, user, filepath.Dir(userPath), "user"); err != nil {
		return fail(err)
	}
	env := make(map[string]string)
	for _, field := range fields {
		if value, ok := lookup(field.env); ok {
			env[field.key] = value
		}
	}
	flags := make(map[string]string)
	for key, value := range opts.Overrides {
		key = canonicalKey(key)
		if _, exists := flags[key]; exists {
			return fail(invalidf("duplicate override %q", key))
		}
		flags[key] = value
	}
	selection := effective
	selection.Sources = make(map[string]string)
	if err := apply(&selection, env, dir, "env"); err != nil {
		return fail(err)
	}
	if err := apply(&selection, flags, dir, "flag"); err != nil {
		return fail(err)
	}
	projectPath := opts.ProjectConfig
	if opts.ExplicitConfig && projectPath == "" {
		return fail(invalidf("explicit project configuration path is empty"))
	}
	if projectPath == "" {
		projectPath = filepath.Join(selection.Settings.Workspace, ".nod.yaml")
	} else {
		projectPath = resolvePath(projectPath, dir)
	}
	project, _, err := readConfig(projectPath, opts.ExplicitConfig, true)
	if err != nil {
		return fail(err)
	}
	for _, layer := range []struct {
		values map[string]string
		dir    string
		source string
	}{{project, filepath.Dir(projectPath), "project"}, {env, dir, "env"}, {flags, dir, "flag"}} {
		if err := apply(&effective, layer.values, layer.dir, layer.source); err != nil {
			return fail(err)
		}
	}
	if effective.Sources["file"] == "default" {
		effective.Settings.File = filepath.Join(effective.Settings.Workspace, "nod.workflow.json")
	}
	if err := validateStorage(effective.Settings.StorageRoot); err != nil {
		return fail(err)
	}
	return effective, nil
}

func apply(effective *Effective, values map[string]string, dir, source string) error {
	for key, value := range values {
		if err := assign(&effective.Settings, key, value, dir); err != nil {
			return fmt.Errorf("%s setting %s: %w", source, key, err)
		}
		effective.Sources[key] = source
	}
	return nil
}

func assign(s *Settings, key, value, dir string) error {
	if strings.TrimSpace(value) == "" {
		return invalidf("value must not be empty")
	}
	switch key {
	case "version":
		if value != "1" {
			return invalidf("unsupported configuration version %q", value)
		}
		s.Version = 1
	case "workspace":
		s.Workspace = resolvePath(value, dir)
	case "file":
		s.File = resolvePath(value, dir)
	case "storage.root":
		s.StorageRoot = resolvePath(value, dir)
	case "frontend":
		s.Frontend = value
	case "backend":
		s.Backend = value
	case "format":
		if value != "text" && value != "json" {
			return invalidf("unsupported format %q (expected text or json)", value)
		}
		s.Format = value
	case "concurrency":
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 {
			return invalidf("concurrency must be a nonnegative integer")
		}
		s.Concurrency = n
	case "grace_period":
		duration, err := time.ParseDuration(value)
		if err != nil || duration <= 0 {
			return invalidf("grace_period must be a positive duration")
		}
		s.GracePeriod = duration
	case "offline", "quiet", "no_color", "non_interactive":
		b, err := strconv.ParseBool(value)
		if err != nil {
			return invalidf("%s must be a boolean", key)
		}
		switch key {
		case "offline":
			s.Offline = b
		case "quiet":
			s.Quiet = b
		case "no_color":
			s.NoColor = b
		case "non_interactive":
			s.NonInteractive = b
		}
	default:
		return invalidf("unknown setting %q", key)
	}
	return nil
}

func validateStorage(root string) error {
	if !filepath.IsAbs(root) || filepath.Dir(root) == root {
		return invalidf("storage.root must be an absolute path other than the filesystem root")
	}
	info, err := os.Stat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("inspect storage.root: %w", err)
	}
	if !info.IsDir() {
		return invalidf("storage.root must be a directory")
	}
	return nil
}
