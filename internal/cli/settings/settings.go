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
	"unicode"
)

// Settings contains only non-secret settings supported by schema version 1.
type Settings struct {
	Version        int    `json:"version"`
	Workspace      string `json:"workspace"`
	Frontend       string `json:"frontend"`
	File           string `json:"file"`
	Backend        string `json:"backend"`
	Concurrency    int    `json:"concurrency"`
	Offline        bool   `json:"offline"`
	Format         string `json:"format"`
	Quiet          bool   `json:"quiet"`
	NoColor        bool   `json:"no_color"`
	NonInteractive bool   `json:"non_interactive"`
	StorageRoot    string `json:"storage_root"`
	// Isolation is "isolated" (a private workspace per job attempt) or
	// "shared" (all jobs run directly in Workspace).
	Isolation            string `json:"isolation"`
	WorkspaceSeed        string `json:"workspace_seed"`
	KeepFailedWorkspaces bool   `json:"keep_failed_workspaces"`
	// ScratchRoot holds isolated workspaces; empty means StorageRoot/workspaces.
	ScratchRoot    string            `json:"scratch_root,omitempty"`
	GracePeriod    time.Duration     `json:"grace_period"`
	Environment    map[string]string `json:"environment"`
	SecretProvider string            `json:"secret_provider"`
	SecretEnv      map[string]string `json:"secret_env"`
	SecretGrants   map[string]string `json:"secret_grants"`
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
	{"isolation", "NOD_ISOLATION"},
	{"workspace_seed", "NOD_WORKSPACE_SEED"},
	{"keep_failed_workspaces", "NOD_KEEP_FAILED_WORKSPACES"},
	{"scratch_root", "NOD_SCRATCH_ROOT"},
	{"grace_period", "NOD_GRACE_PERIOD"},
	{"secret_provider", "NOD_SECRET_PROVIDER"},
}

func canonicalKey(key string) string {
	if field, name, ok := strings.Cut(key, "."); ok {
		field = strings.ReplaceAll(field, "-", "_")
		switch field {
		case "environment", "secret_env", "secret_grants":
			return field + "." + name
		}
	}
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
			Isolation: "isolated", WorkspaceSeed: "copy",
			Environment: make(map[string]string), SecretProvider: "keyring",
			SecretEnv: make(map[string]string), SecretGrants: make(map[string]string),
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
	if err := validateEffectiveEnvNames(effective.Settings); err != nil {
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
	if strings.TrimSpace(value) == "" && !strings.HasPrefix(key, "environment.") {
		return invalidf("value must not be empty")
	}
	if strings.HasPrefix(key, "environment.") {
		name := strings.TrimPrefix(key, "environment.")
		if err := validateEnvName(name); err != nil {
			return err
		}
		if strings.ContainsRune(value, 0) {
			return invalidf("environment values must not contain NUL")
		}
		if s.Environment == nil {
			s.Environment = make(map[string]string)
		}
		if hasCaseFoldCollision(s.Environment, name) {
			return invalidf("environment names must not collide ignoring case")
		}
		s.Environment[name] = value
		return nil
	}
	if strings.HasPrefix(key, "secret_env.") {
		ref := strings.TrimPrefix(key, "secret_env.")
		if err := validateRef(ref); err != nil {
			return invalidf("secret_env key must be SCOPE/NAME")
		}
		if err := validateEnvName(value); err != nil {
			return invalidf("secret_env values must be environment variable names")
		}
		if s.SecretEnv == nil {
			s.SecretEnv = make(map[string]string)
		}
		if hasValueCaseFoldCollision(s.SecretEnv, value, ref) {
			return invalidf("secret_env environment names must not collide ignoring case")
		}
		s.SecretEnv[ref] = value
		return nil
	}
	if strings.HasPrefix(key, "secret_grants.") {
		binding := strings.TrimPrefix(key, "secret_grants.")
		if err := validateGrantKey(binding); err != nil {
			return invalidf("secret_grants key must be JOB/BINDING")
		}
		if err := validateRef(value); err != nil {
			return invalidf("secret_grants values must be SCOPE/NAME")
		}
		if s.SecretGrants == nil {
			s.SecretGrants = make(map[string]string)
		}
		s.SecretGrants[binding] = value
		return nil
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
	case "scratch_root":
		s.ScratchRoot = resolvePath(value, dir)
	case "isolation":
		if value != "isolated" && value != "shared" {
			return invalidf("isolation must be isolated or shared")
		}
		s.Isolation = value
	case "workspace_seed":
		if value != "copy" && value != "git" && value != "empty" {
			return invalidf("workspace_seed must be copy, git or empty")
		}
		s.WorkspaceSeed = value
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
	case "secret_provider":
		if value != "env" && value != "keyring" {
			return invalidf("secret_provider must be env or keyring")
		}
		s.SecretProvider = value
	case "environment":
		values, err := parseStringMappingJSON(key, value)
		if err != nil {
			return err
		}
		if err := validateEnvironment(values); err != nil {
			return err
		}
		s.Environment = values
	case "secret_env":
		values, err := parseStringMappingJSON(key, value)
		if err != nil {
			return err
		}
		if err := validateSecretEnv(values); err != nil {
			return err
		}
		s.SecretEnv = values
	case "secret_grants":
		values, err := parseStringMappingJSON(key, value)
		if err != nil {
			return err
		}
		if err := validateSecretGrants(values); err != nil {
			return err
		}
		s.SecretGrants = values
	case "offline", "quiet", "no_color", "non_interactive", "keep_failed_workspaces":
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
		case "keep_failed_workspaces":
			s.KeepFailedWorkspaces = b
		}
	default:
		return invalidf("unknown setting %q", key)
	}
	return nil
}

func validateEnvironment(values map[string]string) error {
	seen := make(map[string]string, len(values))
	for name, value := range values {
		if err := validateEnvName(name); err != nil {
			return err
		}
		if strings.ContainsRune(value, 0) {
			return invalidf("environment values must not contain NUL")
		}
		folded := strings.ToUpper(name)
		if _, ok := seen[folded]; ok {
			return invalidf("environment names must not collide ignoring case")
		}
		seen[folded] = name
	}
	return nil
}

func validateSecretEnv(values map[string]string) error {
	seen := make(map[string]string, len(values))
	for ref, name := range values {
		if err := validateRef(ref); err != nil {
			return invalidf("secret_env keys must be SCOPE/NAME")
		}
		if err := validateEnvName(name); err != nil {
			return invalidf("secret_env values must be environment variable names")
		}
		folded := strings.ToUpper(name)
		if _, ok := seen[folded]; ok {
			return invalidf("secret_env environment names must not collide ignoring case")
		}
		seen[folded] = ref
	}
	return nil
}

func validateSecretGrants(values map[string]string) error {
	for binding, ref := range values {
		if err := validateGrantKey(binding); err != nil {
			return invalidf("secret_grants keys must be JOB/BINDING")
		}
		if err := validateRef(ref); err != nil {
			return invalidf("secret_grants values must be SCOPE/NAME")
		}
	}
	return nil
}

func validateGrantKey(value string) error {
	parts := strings.Split(value, "/")
	if len(parts) != 2 || validateIdentifier(parts[0]) != nil || validateIdentifier(parts[1]) != nil {
		return invalidf("invalid grant key")
	}
	return nil
}

func validateRef(value string) error {
	parts := strings.Split(value, "/")
	if len(parts) != 2 || validateIdentifier(parts[0]) != nil || validateIdentifier(parts[1]) != nil {
		return invalidf("invalid secret reference")
	}
	return nil
}

func validateIdentifier(value string) error {
	if value == "" {
		return invalidf("identifier must not be empty")
	}
	for _, r := range value {
		if r == '/' || r == '=' || unicode.IsControl(r) {
			return invalidf("invalid identifier")
		}
	}
	return nil
}

func validateEnvName(name string) error {
	if name == "" || !((name[0] >= 'A' && name[0] <= 'Z') ||
		(name[0] >= 'a' && name[0] <= 'z') || name[0] == '_') {
		return invalidf("environment variable name is not portable")
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') || c == '_') {
			return invalidf("environment variable name is not portable")
		}
	}
	return nil
}

func hasCaseFoldCollision(values map[string]string, name string) bool {
	for current := range values {
		if current != name && strings.EqualFold(current, name) {
			return true
		}
	}
	return false
}

func hasValueCaseFoldCollision(values map[string]string, name, key string) bool {
	for current, value := range values {
		if current != key && strings.EqualFold(value, name) {
			return true
		}
	}
	return false
}

func validateEffectiveEnvNames(s Settings) error {
	names := make(map[string]bool)
	for name := range s.Environment {
		names[strings.ToUpper(name)] = true
	}
	for _, name := range s.SecretEnv {
		folded := strings.ToUpper(name)
		if names[folded] {
			return invalidf("environment variable names must not collide ignoring case")
		}
		names[folded] = true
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
