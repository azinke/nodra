package settings

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/azinke/nodra/internal/configpath"
	"github.com/azinke/nodra/pkg/artifact"
	gitlabfrontend "github.com/azinke/nodra/pkg/frontend/gitlab"
	"github.com/azinke/nodra/pkg/pages"
	"github.com/azinke/nodra/pkg/storage"
)

// ValidFormat reports whether the CLI supports the requested output format.
func ValidFormat(value string) bool {
	return slices.Contains(SettingChoices("format"), value)
}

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
	// Pages deploys the sites of succeeded GitLab Pages jobs locally.
	Pages bool `json:"pages"`
	// NoGitContext disables deriving GitLab commit variables from local Git.
	NoGitContext bool `json:"-"`
	// ScratchRoot holds isolated workspaces; empty means StorageRoot/workspaces.
	ScratchRoot string `json:"scratch_root,omitempty"`
	// Artifact limits bound what one job attempt publishes; sizes are bytes.
	ArtifactMaxFiles         int   `json:"artifact_max_files"`
	ArtifactMaxFileSize      int64 `json:"artifact_max_file_size"`
	ArtifactMaxTotalSize     int64 `json:"artifact_max_total_size"`
	GitLabMaxInputs          int   `json:"-"`
	GitLabMaxExtendsDepth    int   `json:"-"`
	GitLabMaxSourceFiles     int   `json:"-"`
	GitLabAllowDuplicateKeys bool  `json:"-"`
	// GitLabURL is the home GitLab instance; its host is a trusted source.
	GitLabURL string `json:"-"`
	// SourceHosts trusts additional GitLab configuration source hosts.
	SourceHosts      []string          `json:"-"`
	ArtifactSource   string            `json:"artifact_source,omitempty"`
	ArtifactURL      string            `json:"artifact_url,omitempty"`
	ArtifactTokenEnv string            `json:"artifact_token_env,omitempty"`
	ArtifactTokenRef string            `json:"artifact_token_ref,omitempty"`
	ArtifactHosts    []string          `json:"artifact_hosts,omitempty"`
	PagesMaxSiteSize int64             `json:"pages_max_site_size"`
	CacheMaxSize     int64             `json:"cache_max_size"`
	GracePeriod      time.Duration     `json:"grace_period"`
	Environment      map[string]string `json:"environment"`
	EnvironmentMerge bool              `json:"environment_merge,omitempty"`
	SecretProvider   string            `json:"secret_provider"`
	SecretEnv        map[string]string `json:"secret_env"`
	SecretGrants     map[string]string `json:"secret_grants"`
	CommandDefaults  map[string]any    `json:"commands,omitempty"`

	Credentials map[string]HostCredentials `json:"credentials,omitempty"`
}

// MarshalJSON renders durations using the same human-readable syntax as YAML.
func (s Settings) MarshalJSON() ([]byte, error) {
	type plain Settings
	type gitLabSettings struct {
		AllowDuplicateKeys bool     `json:"allow_duplicate_keys"`
		MaxInputs          int      `json:"max_inputs"`
		MaxExtendsDepth    int      `json:"max_extends_depth"`
		MaxSourceFiles     int      `json:"max_source_files"`
		NoGitContext       bool     `json:"no_git_context"`
		SourceHosts        []string `json:"source_hosts,omitempty"`
		URL                string   `json:"url"`
	}
	return json.Marshal(struct {
		plain
		GracePeriod string         `json:"grace_period"`
		GitLab      gitLabSettings `json:"gitlab"`
	}{plain: plain(s), GracePeriod: s.GracePeriod.String(), GitLab: gitLabSettings{
		AllowDuplicateKeys: s.GitLabAllowDuplicateKeys, MaxInputs: s.GitLabMaxInputs, MaxExtendsDepth: s.GitLabMaxExtendsDepth, MaxSourceFiles: s.GitLabMaxSourceFiles,
		NoGitContext: s.NoGitContext, SourceHosts: s.SourceHosts, URL: s.GitLabURL,
	}})
}

// Effective includes the origin of each effective field.
type Effective struct {
	Settings           Settings          `json:"settings"`
	Sources            map[string]string `json:"sources"`
	Files              map[string]string `json:"files,omitempty"`
	ConfiguredFrontend string            `json:"-"` // Explicit selection from user or project settings, before overrides.
	// UserGitLabURL is gitlab.url from user configuration, before project overrides.
	UserGitLabURL              string `json:"-"`
	mergedUserEnvironment      map[string]bool
	mergedUserEnvironmentWhole bool
}

// EnvironmentSources returns the winning layer for each literal variable.
func (e Effective) EnvironmentSources() map[string]string {
	sources := make(map[string]string, len(e.Settings.Environment))
	for name := range e.Settings.Environment {
		switch {
		case e.Sources["environment."+name] != "":
			sources[name] = e.Sources["environment."+name]
		case e.mergedUserEnvironment[name]:
			sources[name] = "user"
		default:
			sources[name] = e.Sources["environment"]
		}
	}
	return sources
}

// UserSettingResult describes whether a user setting supplies the effective
// field or a merged environment entry.
// Map values are deliberately not returned: they can contain sensitive data.
func (e Effective) UserSettingResult(key string) (bool, any, bool) {
	key = canonicalKey(key)
	field, name, entry := mapEntryKey(key)
	if entry {
		key = field
	}
	isEffective := e.Sources[key] == "user"
	if entry && field == "environment" && e.mergedUserEnvironment != nil {
		isEffective = e.mergedUserEnvironment[name]
	} else if !entry && key == "environment" && e.mergedUserEnvironment != nil {
		isEffective = e.mergedUserEnvironmentWhole
	}
	s := e.Settings
	if path, ok := strings.CutPrefix(key, CommandPrefix); ok {
		value, present := s.CommandDefaults[path]
		return isEffective, value, present
	}
	var value any
	switch key {
	case "workspace":
		value = s.Workspace
	case "frontend":
		value = s.Frontend
	case "file":
		value = s.File
	case "backend":
		value = s.Backend
	case "concurrency":
		value = s.Concurrency
	case "offline":
		value = s.Offline
	case "format":
		value = s.Format
	case "quiet":
		value = s.Quiet
	case "no_color":
		value = s.NoColor
	case "non_interactive":
		value = s.NonInteractive
	case "storage_root":
		value = s.StorageRoot
	case "isolation":
		value = s.Isolation
	case "workspace_seed":
		value = s.WorkspaceSeed
	case "keep_failed_workspaces":
		value = s.KeepFailedWorkspaces
	case "pages":
		value = s.Pages
	case "gitlab.no_git_context":
		value = s.NoGitContext
	case "scratch_root":
		value = s.ScratchRoot
	case "artifact_max_files":
		value = s.ArtifactMaxFiles
	case "artifact_max_file_size":
		value = s.ArtifactMaxFileSize
	case "artifact_max_total_size":
		value = s.ArtifactMaxTotalSize
	case "gitlab.max_inputs":
		value = s.GitLabMaxInputs
	case "gitlab.max_extends_depth":
		value = s.GitLabMaxExtendsDepth
	case "gitlab.max_source_files":
		value = s.GitLabMaxSourceFiles
	case "gitlab.allow_duplicate_keys":
		value = s.GitLabAllowDuplicateKeys
	case "gitlab.url":
		value = s.GitLabURL
	case "gitlab.source_hosts":
		value = s.SourceHosts
	case "artifact_source":
		value = s.ArtifactSource
	case "artifact_url":
		value = s.ArtifactURL
	case "artifact_token_env":
		value = s.ArtifactTokenEnv
	case "artifact_token_ref":
		value = s.ArtifactTokenRef
	case "artifact_hosts":
		value = s.ArtifactHosts
	case "credentials":
		value = s.Credentials
	case "pages_max_site_size":
		value = s.PagesMaxSiteSize
	case "cache_max_size":
		value = s.CacheMaxSize
	case "grace_period":
		value = s.GracePeriod.String()
	case "secret_provider":
		value = s.SecretProvider
	default:
		return isEffective, nil, false
	}
	return isEffective, value, true
}

// Options controls discovery and explicitly supplied overrides. Override keys are
// YAML field names; their CLI hyphenated spellings are also accepted.
type Options struct {
	Dir                   string
	UserConfig            string
	ProjectConfig         string
	ExplicitConfig        bool
	UserOnly              bool
	SkipCommandDefaults   bool
	SkipWorkflowDiscovery bool // Leave workflow file selection to the caller.
	LookupEnv             func(string) (string, bool)
	Overrides             map[string]string
	Frontends             map[string]bool     // Registered frontend names; nil permits custom names.
	CommandFlags          map[string]string   // Canonical command setting keys and their flag types.
	CommandChoices        map[string][]string // Allowed values for enumerated command settings.
	ValidateCommandValue  func(key string, value any) error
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
	{"storage_root", "NOD_STORAGE_ROOT"},
	{"isolation", "NOD_ISOLATION"},
	{"workspace_seed", "NOD_WORKSPACE_SEED"},
	{"keep_failed_workspaces", "NOD_KEEP_FAILED_WORKSPACES"},
	{"pages", "NOD_PAGES"},
	{"gitlab.no_git_context", "NOD_NO_GIT_CONTEXT"},
	{"scratch_root", "NOD_SCRATCH_ROOT"},
	{"artifact_max_files", "NOD_ARTIFACT_MAX_FILES"},
	{"artifact_max_file_size", "NOD_ARTIFACT_MAX_FILE_SIZE"},
	{"artifact_max_total_size", "NOD_ARTIFACT_MAX_TOTAL_SIZE"},
	{"gitlab.max_inputs", "NOD_GITLAB_MAX_INPUTS"},
	{"gitlab.max_extends_depth", "NOD_GITLAB_MAX_EXTENDS_DEPTH"},
	{"gitlab.max_source_files", "NOD_GITLAB_MAX_SOURCE_FILES"},
	{"gitlab.allow_duplicate_keys", "NOD_GITLAB_ALLOW_DUPLICATE_KEYS"},
	{"gitlab.url", "NOD_GITLAB_URL"},
	{"gitlab.source_hosts", "NOD_SOURCE_HOSTS"},
	{"artifact_source", "NOD_ARTIFACT_SOURCE"},
	{"artifact_url", "NOD_ARTIFACT_URL"},
	{"artifact_token_env", "NOD_ARTIFACT_TOKEN_ENV"},
	{"artifact_token_ref", "NOD_ARTIFACT_TOKEN_REF"},
	{"artifact_hosts", "NOD_ARTIFACT_HOSTS"},
	{"credentials", "NOD_CREDENTIALS"},
	{"pages_max_site_size", "NOD_PAGES_MAX_SITE_SIZE"},
	{"cache_max_size", "NOD_CACHE_MAX_SIZE"},
	{"grace_period", "NOD_GRACE_PERIOD"},
	{"secret_provider", "NOD_SECRET_PROVIDER"},
}

// SupportedKeys returns the shared keys that may be saved in user settings.
func SupportedKeys() []string {
	keys := []string{"environment", "secret_env", "secret_grants"}
	for _, field := range fields {
		keys = append(keys, field.key)
	}
	slices.Sort(keys)
	return keys
}

// SettingChoices returns the named values for an enumerated shared setting.
func SettingChoices(key string) []string {
	switch canonicalKey(key) {
	case "keep_failed_workspaces", "no_color", "gitlab.no_git_context", "gitlab.allow_duplicate_keys", "non_interactive", "offline", "pages", "quiet":
		return []string{"true", "false"}
	case "artifact_source":
		return []string{"gitlab", "none"}
	case "format":
		return []string{"text", "json", "jsonl"}
	case "frontend":
		return []string{"json", "gitlab"}
	case "isolation":
		return []string{"isolated", "shared"}
	case "secret_provider":
		return []string{"keyring", "env"}
	case "workspace_seed":
		return []string{"copy", "git", "empty"}
	}
	return nil
}

func checkFrontend(value string, frontends map[string]bool) error {
	if frontends != nil && !frontends[value] {
		return invalidf("frontend %q is not configured (choose %s)", value,
			strings.Join(slices.Sorted(maps.Keys(frontends)), ", "))
	}
	return nil
}

func checkBackend(value string) error {
	executor, name, qualified := strings.Cut(value, "/")
	if value == "local" || qualified && (executor == "shell" || executor == "oci") &&
		name != "" && strings.TrimSpace(name) == name && !strings.ContainsAny(name, "\x00\r\n\t") {
		return nil
	}
	return invalidf("backend must be local, shell/NAME, or oci/NAME; see 'nod runners list' for profile names")
}

func canonicalKey(key string) string {
	if path, ok := strings.CutPrefix(key, CommandPrefix); ok {
		return CommandPrefix + strings.ReplaceAll(path, "_", "-")
	}
	if field, name, ok := strings.Cut(key, "."); ok {
		field = strings.ReplaceAll(field, "-", "_")
		switch field {
		case "environment", "secret_env", "secret_grants":
			return field + "." + name
		}
	}
	return strings.ReplaceAll(key, "-", "_")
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
	return defaultSettingsPath(resolvePath(filepath.Join(root, "nod", "config.yaml"), dir))
}

func defaultSettingsPath(path string) (string, error) {
	path, err := configpath.DefaultYAML(path)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return path, nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect configuration %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if _, err := os.Stat(path); err != nil {
			if os.IsNotExist(err) {
				return "", invalidf("configuration %s is a dangling symlink", path)
			}
			return "", fmt.Errorf("inspect configuration %s: %w", path, err)
		}
	}
	return path, nil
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

// RunnerStateRoot is independent of a command's storage-root override so
// separate invocations using the same user state directory coordinate.
func RunnerStateRoot(lookup func(string) (string, bool)) (string, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	root, err := defaultStorage(lookup)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "runner-pools"), nil
}

// Load discovers and validates user/project files, then applies environment and
// flag overrides. A present empty value is always an error, not an unset value.
// On failure it returns accumulated settings for diagnostic rendering only,
// including a valid format override from the environment or flags. Fields from
// malformed configuration documents are never applied.
func Load(opts Options) (Effective, error) {
	return load(opts, nil)
}

type candidateUserConfig struct {
	values  map[string]string
	project func() (map[string]string, error)
}

// load accepts a candidate user configuration for use before publishing it.
func load(opts Options, candidate *candidateUserConfig) (Effective, error) {
	dir, err := invocationDir(opts.Dir)
	if err != nil {
		return Effective{}, err
	}
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	storageRoot, err := defaultStorage(lookup)
	if err != nil {
		return Effective{}, err
	}
	limits := artifact.DefaultLimits()
	effective := Effective{
		Settings: Settings{
			Version: 1, Workspace: dir, Frontend: "json",
			File: filepath.Join(dir, "nod.workflow.json"), Backend: "local",
			Format: "text", StorageRoot: storageRoot, GracePeriod: 2 * time.Second,
			Isolation: "isolated", WorkspaceSeed: "copy",
			ArtifactMaxFiles: limits.Files, ArtifactMaxFileSize: limits.FileBytes, ArtifactMaxTotalSize: limits.TotalBytes,
			GitLabMaxInputs: 512, GitLabMaxExtendsDepth: gitlabfrontend.DefaultMaxExtendsDepth, GitLabMaxSourceFiles: gitlabfrontend.DefaultMaxSourceFiles,
			PagesMaxSiteSize: pages.MaxSiteBytes, CacheMaxSize: storage.MaxCacheBytes, GitLabURL: "https://gitlab.com",
			Environment: make(map[string]string), SecretProvider: "keyring",
			SecretEnv: make(map[string]string), SecretGrants: make(map[string]string),
		},
		Sources: map[string]string{"version": "default"},
		Files:   make(map[string]string),
	}
	for _, field := range fields {
		effective.Sources[field.key] = "default"
	}
	fail := func(err error) (Effective, error) {
		if !opts.UserOnly {
			if format, ok := lookup("NOD_FORMAT"); ok && ValidFormat(format) {
				effective.Settings.Format = format
				effective.Sources["format"] = "env"
			}
		}
		if format, ok := opts.Overrides["format"]; ok && ValidFormat(format) {
			effective.Settings.Format = format
			effective.Sources["format"] = "flag"
		}
		return effective, err
	}
	if err := validateScope(opts); err != nil {
		return fail(err)
	}
	userPath, err := userConfigPath(opts.UserConfig, dir)
	if err != nil {
		return fail(err)
	}
	var user map[string]string
	if candidate != nil {
		user = maps.Clone(candidate.values)
	} else {
		document, err := readConfigDocument(userPath, false)
		if err != nil {
			return fail(err)
		}
		if document != nil {
			user, err = configLayerValues(document, false, opts.SkipCommandDefaults)
			if err != nil {
				return fail(fmt.Errorf("configuration %s: %w", userPath, err))
			}
		}
	}
	effective.Files["user"] = userPath
	for key, value := range user {
		if path, ok := strings.CutPrefix(key, CommandPrefix); ok {
			parsed, err := opts.parseCommandValue(key, value, true)
			if err != nil {
				return fail(fmt.Errorf("configuration %s: %w", userPath, err))
			}
			if effective.Settings.CommandDefaults == nil {
				effective.Settings.CommandDefaults = make(map[string]any)
			}
			effective.Settings.CommandDefaults[path] = parsed
			effective.Sources[key] = "user"
			delete(user, key)
		}
	}
	if err := apply(&effective, user, filepath.Dir(userPath), "user"); err != nil {
		return fail(err)
	}
	if effective.Sources["gitlab.url"] == "user" {
		effective.UserGitLabURL = effective.Settings.GitLabURL
	}
	env := make(map[string]string)
	if !opts.UserOnly {
		for _, field := range fields {
			if value, ok := lookup(field.env); ok {
				env[field.key] = value
			}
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
	projectPath := ""
	var project map[string]string
	if !opts.UserOnly {
		projectPath, project, err = loadProject(opts, dir, effective.Settings.Workspace, userPath, env, flags, candidate)
		if err != nil {
			return fail(err)
		}
		effective.Files["project"] = projectPath
	}
	mergeEnvironment := project["environment_merge"] == "true"
	if _, set := project["environment_merge"]; set {
		effective.Sources["environment_merge"] = "project"
	}
	effective.Settings.EnvironmentMerge = mergeEnvironment
	delete(project, "environment_merge")
	if mergeEnvironment {
		var projectEnvironment map[string]string
		if encoded, ok := project["environment"]; ok {
			projectEnvironment, err = parseStringMappingJSON("environment", encoded)
			if err != nil {
				return fail(err)
			}
		}
		merged := maps.Clone(effective.Settings.Environment)
		effective.mergedUserEnvironment = make(map[string]bool, len(merged))
		effective.mergedUserEnvironmentWhole = effective.Sources["environment"] == "user" && len(projectEnvironment) == 0
		for name := range merged {
			effective.mergedUserEnvironment[name] = true
		}
		for name, value := range projectEnvironment {
			merged[name] = value
			delete(effective.mergedUserEnvironment, name)
		}
		if err := validateEnvironment(merged); err != nil {
			return fail(fmt.Errorf("project setting environment: %w", err))
		}
		if _, ok := project["environment"]; ok {
			combined, err := json.Marshal(merged)
			if err != nil {
				return fail(err)
			}
			project["environment"] = string(combined)
		}
		if _, ok := flags["environment"]; ok {
			clear(effective.mergedUserEnvironment)
			effective.mergedUserEnvironmentWhole = false
		}
		for key := range flags {
			if field, name, ok := mapEntryKey(key); ok && field == "environment" {
				delete(effective.mergedUserEnvironment, name)
				effective.mergedUserEnvironmentWhole = false
			}
		}
	}
	if err := apply(&effective, project, filepath.Dir(projectPath), "project"); err != nil {
		return fail(err)
	}
	if effective.Sources["frontend"] != "default" {
		effective.ConfiguredFrontend = effective.Settings.Frontend
	}
	if err := apply(&effective, env, dir, "env"); err != nil {
		return fail(err)
	}
	if err := apply(&effective, flags, dir, "flag"); err != nil {
		return fail(err)
	}
	if !opts.UserOnly && !opts.SkipWorkflowDiscovery {
		if err := effective.DiscoverWorkflow(effective.Settings.Workspace); err != nil {
			return fail(err)
		}
	} else if effective.Sources["file"] == "default" {
		effective.Settings.File = defaultWorkflowPath(effective.Settings.Workspace, effective.Settings.Frontend)
	}
	if err := checkFrontend(effective.Settings.Frontend, opts.Frontends); err != nil {
		return fail(err)
	}
	if opts.Frontends != nil {
		if err := checkBackend(effective.Settings.Backend); err != nil {
			switch source := effective.Sources["backend"]; source {
			case "user", "project":
				err = fmt.Errorf("%s configuration %s: %w", source, effective.Files[source], err)
			case "env":
				err = fmt.Errorf("NOD_BACKEND: %w", err)
			case "flag":
				err = fmt.Errorf("--backend: %w", err)
			}
			return fail(err)
		}
	}
	if err := validateStorage(effective.Settings.StorageRoot); err != nil {
		return fail(err)
	}
	if err := validateEffectiveEnvNames(effective.Settings); err != nil {
		return fail(err)
	}
	return effective, nil
}

func validateScope(opts Options) error {
	if opts.UserOnly && opts.ExplicitConfig {
		return invalidf("--user cannot be combined with --config")
	}
	return nil
}

func loadProject(opts Options, dir, workspace, userPath string, env, flags map[string]string, candidate *candidateUserConfig) (string, map[string]string, error) {
	// Only workspace selection is needed to find the project file. Other values
	// are validated and applied once all of the layers are available.
	for _, layer := range []struct {
		values map[string]string
		source string
	}{{env, "env"}, {flags, "flag"}} {
		if value, present := layer.values["workspace"]; present {
			var selection Settings
			if err := assign(&selection, "workspace", value, dir); err != nil {
				return "", nil, fmt.Errorf("%s setting workspace: %w", layer.source, err)
			}
			workspace = selection.Workspace
		}
	}
	path := opts.ProjectConfig
	if opts.ExplicitConfig && path == "" {
		return "", nil, invalidf("explicit project configuration path is empty")
	}
	if path == "" {
		var err error
		path, err = defaultSettingsPath(filepath.Join(workspace, ".nod.yaml"))
		if err != nil {
			return "", nil, err
		}
	} else {
		path = resolvePath(path, dir)
	}
	if candidate != nil {
		usesCandidate, err := projectUsesPublishedUserPath(path, userPath)
		if err != nil {
			return "", nil, fmt.Errorf("resolve project configuration path: %w", err)
		}
		if usesCandidate {
			values, err := candidate.project()
			if err != nil {
				return path, nil, fmt.Errorf("configuration %s: %w", path, err)
			}
			return path, values, nil
		}
	}
	values, _, err := readConfig(path, opts.ExplicitConfig, true)
	return path, values, err
}

// Atomic replacement changes the user path itself, not other hard links or a
// symlink used as the user path. Resolve the parent and project path accordingly.
func projectUsesPublishedUserPath(projectPath, userPath string) (bool, error) {
	resolveParent := func(path string) (string, error) {
		parent, err := filepath.EvalSymlinks(filepath.Dir(path))
		if err != nil {
			return "", err
		}
		return filepath.Join(parent, filepath.Base(path)), nil
	}
	target, err := resolveParent(userPath)
	if err != nil {
		return false, err
	}
	for range 255 {
		projectPath, err = resolveParent(projectPath)
		if err != nil {
			if os.IsNotExist(err) {
				return false, nil
			}
			return false, err
		}
		if projectPath == target {
			return true, nil
		}
		same, err := sameConfigEntry(projectPath, target)
		if err != nil {
			return false, err
		}
		if same {
			return true, nil
		}
		info, err := os.Lstat(projectPath)
		if err != nil {
			if os.IsNotExist(err) {
				return false, nil
			}
			return false, err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return false, nil
		}
		link, err := os.Readlink(projectPath)
		if err != nil {
			return false, err
		}
		if filepath.IsAbs(link) {
			projectPath = link
		} else {
			projectPath = filepath.Join(filepath.Dir(projectPath), link)
		}
	}
	return false, fmt.Errorf("too many symbolic links")
}

// Case aliases identify the same directory entry, unlike distinct hard links.
func sameConfigEntry(projectPath, userPath string) (bool, error) {
	projectName, userName := filepath.Base(projectPath), filepath.Base(userPath)
	projectDir, err := os.Stat(filepath.Dir(projectPath))
	if err != nil {
		return false, err
	}
	userDir, err := os.Stat(filepath.Dir(userPath))
	if err != nil {
		return false, err
	}
	if !os.SameFile(projectDir, userDir) {
		return false, nil
	}
	if projectName == userName {
		return true, nil
	}
	projectInfo, err := os.Lstat(projectPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	userInfo, err := os.Lstat(userPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if !os.SameFile(projectInfo, userInfo) {
		return false, nil
	}
	entries, err := os.ReadDir(filepath.Dir(userPath))
	if err != nil {
		return false, err
	}
	var projectExists, userExists bool
	for _, entry := range entries {
		projectExists = projectExists || entry.Name() == projectName
		userExists = userExists || entry.Name() == userName
	}
	if projectExists && userExists {
		return false, nil
	}
	if strings.EqualFold(projectName, userName) {
		return true, nil
	}
	return false, fmt.Errorf("cannot safely distinguish project configuration %q from user configuration %q; use the exact path", projectPath, userPath)
}

func apply(effective *Effective, values map[string]string, dir, source string) error {
	for _, key := range slices.Sorted(maps.Keys(values)) {
		value := values[key]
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
	case "storage_root":
		s.StorageRoot = resolvePath(value, dir)
	case "scratch_root":
		s.ScratchRoot = resolvePath(value, dir)
	case "isolation":
		if !slices.Contains(SettingChoices(key), value) {
			return invalidf("isolation must be isolated or shared")
		}
		s.Isolation = value
	case "workspace_seed":
		if !slices.Contains(SettingChoices(key), value) {
			return invalidf("workspace_seed must be copy, git or empty")
		}
		s.WorkspaceSeed = value
	case "frontend":
		s.Frontend = value
	case "backend":
		s.Backend = value
	case "format":
		if !ValidFormat(value) {
			return invalidf("unsupported format %q (expected text, json, or jsonl)", value)
		}
		s.Format = value
	case "concurrency":
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 {
			return invalidf("concurrency must be a nonnegative integer")
		}
		s.Concurrency = n
	case "artifact_max_files":
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > artifact.MaxFiles {
			return invalidf("artifact_max_files must be an integer between 1 and %d", artifact.MaxFiles)
		}
		s.ArtifactMaxFiles = n
	case "gitlab.max_inputs":
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 {
			return invalidf("gitlab.max_inputs must be a positive integer")
		}
		s.GitLabMaxInputs = n
	case "gitlab.max_source_files":
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 {
			return invalidf("gitlab.max_source_files must be a positive integer")
		}
		s.GitLabMaxSourceFiles = n
	case "gitlab.max_extends_depth":
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 {
			return invalidf("gitlab.max_extends_depth must be a positive integer")
		}
		s.GitLabMaxExtendsDepth = n
	case "artifact_max_file_size", "artifact_max_total_size":
		ceiling := int64(artifact.MaxFileBytes)
		if key == "artifact_max_total_size" {
			ceiling = artifact.MaxTotalBytes
		}
		size, err := parseByteSize(value)
		if err != nil || size > ceiling {
			return invalidf("%s must be a positive size of at most %s, in bytes or with a KiB, MiB or GiB suffix", key, formatByteSize(ceiling))
		}
		if key == "artifact_max_file_size" {
			s.ArtifactMaxFileSize = size
		} else {
			s.ArtifactMaxTotalSize = size
		}
	case "gitlab.url", "gitlab.source_hosts", "artifact_source", "artifact_url", "artifact_token_env", "artifact_token_ref", "artifact_hosts":
		return assignArtifactSource(s, key, value)
	case "credentials":
		return assignCredentials(s, value)
	case "pages_max_site_size":
		size, err := parseByteSize(value)
		if err != nil || size > pages.MaxSiteBytesCeiling {
			return invalidf("%s must be a positive size of at most %s, in bytes or with a KiB, MiB or GiB suffix", key, formatByteSize(pages.MaxSiteBytesCeiling))
		}
		s.PagesMaxSiteSize = size
	case "cache_max_size":
		size, err := parseByteSize(value)
		if err != nil || size > storage.MaxCacheBytesCeiling {
			return invalidf("%s must be a positive size of at most %s, in bytes or with a KiB, MiB or GiB suffix", key, formatByteSize(storage.MaxCacheBytesCeiling))
		}
		s.CacheMaxSize = size
	case "grace_period":
		duration, err := time.ParseDuration(value)
		if err != nil || duration <= 0 {
			return invalidf("grace_period must be a positive duration")
		}
		s.GracePeriod = duration
	case "secret_provider":
		if !slices.Contains(SettingChoices(key), value) {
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
	case "offline", "quiet", "no_color", "non_interactive", "keep_failed_workspaces", "gitlab.no_git_context", "gitlab.allow_duplicate_keys", "pages":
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
		case "pages":
			s.Pages = b
		case "gitlab.no_git_context":
			s.NoGitContext = b
		case "gitlab.allow_duplicate_keys":
			s.GitLabAllowDuplicateKeys = b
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
		return invalidf("storage_root must be an absolute path other than the filesystem root")
	}
	info, err := os.Stat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("inspect storage_root: %w", err)
	}
	if !info.IsDir() {
		return invalidf("storage_root must be a directory")
	}
	return nil
}

// parseByteSize parses positive whole bytes with an optional B, KiB, MiB, GiB
// or TiB suffix.
func parseByteSize(value string) (int64, error) {
	multiplier := int64(1)
	for _, unit := range []struct {
		suffix string
		size   int64
	}{{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"TiB", 1 << 40}, {"B", 1}} {
		if strings.HasSuffix(value, unit.suffix) {
			value = strings.TrimSuffix(value, unit.suffix)
			multiplier = unit.size
			break
		}
	}
	if value == "" || strings.Trim(value, "0123456789") != "" {
		return 0, errors.New("invalid size")
	}
	number, err := strconv.ParseInt(value, 10, 64)
	if err != nil || number <= 0 || number > math.MaxInt64/multiplier {
		return 0, errors.New("size out of range")
	}
	return number * multiplier, nil
}

func formatByteSize(size int64) string {
	for _, unit := range []struct {
		suffix string
		size   int64
	}{{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}} {
		if size%unit.size == 0 {
			return strconv.FormatInt(size/unit.size, 10) + unit.suffix
		}
	}
	return strconv.FormatInt(size, 10) + "B"
}
