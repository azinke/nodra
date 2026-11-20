package settings

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func environment(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}

func writeConfig(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func testOptions(t *testing.T) Options {
	t.Helper()
	dir := t.TempDir()
	return Options{Dir: dir, UserConfig: filepath.Join(dir, "user", "config.yaml"), LookupEnv: environment(nil)}
}

func TestLoadDefaultsAndNoStorageCreation(t *testing.T) {
	opts := testOptions(t)
	state := filepath.Join(opts.Dir, "state")
	opts.LookupEnv = environment(map[string]string{"XDG_STATE_HOME": state})
	got, err := Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	s := got.Settings
	if s.Version != 1 || s.Workspace != opts.Dir || s.Frontend != "json" ||
		s.File != filepath.Join(opts.Dir, "nod.workflow.json") || s.Backend != "local" ||
		s.Concurrency != 0 || s.Offline || s.Format != "text" || s.Quiet || s.NoColor ||
		s.NonInteractive || s.GracePeriod != 2*time.Second || s.SecretProvider != "keyring" ||
		len(s.Environment) != 0 || len(s.SecretEnv) != 0 || len(s.SecretGrants) != 0 {
		t.Fatalf("unexpected defaults: %+v", s)
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" && s.StorageRoot != filepath.Join(state, "nod") {
		t.Fatalf("storage root = %q", s.StorageRoot)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("loading created state directory: %v", err)
	}
	for key, source := range got.Sources {
		if source != "default" {
			t.Errorf("%s source = %q", key, source)
		}
	}
}

func TestLoadPrecedenceZeroFalseAndPathOrigins(t *testing.T) {
	opts := testOptions(t)
	writeConfig(t, opts.UserConfig, `version: 1
workspace: ../workspace
frontend: custom
file: user.workflow.json
backend: remote
concurrency: 2
offline: true
format: json
quiet: true
no_color: true
non_interactive: true
storage:
  root: state
grace_period: 3s
`)
	project := filepath.Join(opts.Dir, "workspace", ".nod.yaml")
	writeConfig(t, project, `version: 1
file: project.workflow.json
concurrency: 3
offline: true
quiet: true
grace_period: 4s
`)
	opts.LookupEnv = environment(map[string]string{
		"NOD_CONCURRENCY": "4", "NOD_OFFLINE": "true", "NOD_QUIET": "false", "NOD_GRACE_PERIOD": "5s",
	})
	opts.Overrides = map[string]string{"concurrency": "0", "offline": "false", "grace_period": "6s"}
	got, err := Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	if got.Settings.Concurrency != 0 || got.Settings.Offline || got.Settings.Quiet || got.Settings.GracePeriod != 6*time.Second {
		t.Fatalf("zero/false overrides lost: %+v", got.Settings)
	}
	if got.Settings.File != filepath.Join(filepath.Dir(project), "project.workflow.json") ||
		got.Settings.Workspace != filepath.Dir(project) ||
		got.Settings.StorageRoot != filepath.Join(filepath.Dir(opts.UserConfig), "state") {
		t.Fatalf("wrong path origins: %+v", got.Settings)
	}
	if got.Settings.Frontend != "custom" || got.Settings.Backend != "remote" {
		t.Fatalf("injectable bindings rejected: %+v", got.Settings)
	}
	for key, want := range map[string]string{
		"version": "project", "workspace": "user", "file": "project", "frontend": "user",
		"backend": "user", "concurrency": "flag", "offline": "flag", "quiet": "env",
		"no_color": "user", "non_interactive": "user", "storage.root": "user", "grace_period": "flag",
	} {
		if got.Sources[key] != want {
			t.Errorf("source %s = %q, want %q", key, got.Sources[key], want)
		}
	}
}

func TestWorkspaceSelectionAndInvocationPaths(t *testing.T) {
	for _, source := range []string{"user", "env", "flag"} {
		t.Run(source, func(t *testing.T) {
			opts := testOptions(t)
			writeConfig(t, opts.UserConfig, "version: 1\nworkspace: ../user-workspace\n")
			writeConfig(t, filepath.Join(opts.Dir, "user-workspace", ".nod.yaml"), "version: 1\nconcurrency: 1\n")
			writeConfig(t, filepath.Join(opts.Dir, "env-workspace", ".nod.yaml"), "version: 1\nconcurrency: 2\n")
			writeConfig(t, filepath.Join(opts.Dir, "flag-workspace", ".nod.yaml"), "version: 1\nconcurrency: 3\n")
			want := 1
			if source != "user" {
				opts.LookupEnv = environment(map[string]string{
					"NOD_WORKSPACE": "env-workspace", "NOD_FILE": "env.json", "NOD_STORAGE_ROOT": "env-state",
				})
				want = 2
			}
			if source == "flag" {
				opts.Overrides = map[string]string{"workspace": "flag-workspace", "file": "flag.json", "storage.root": "flag-state"}
				want = 3
			}
			got, err := Load(opts)
			if err != nil {
				t.Fatal(err)
			}
			if got.Settings.Concurrency != want {
				t.Fatalf("selected wrong project: %+v", got)
			}
			if source != "user" {
				if got.Settings.File != filepath.Join(opts.Dir, source+".json") ||
					got.Settings.StorageRoot != filepath.Join(opts.Dir, source+"-state") {
					t.Fatalf("%s paths not relative to invocation: %+v", source, got.Settings)
				}
			}
		})
	}
}

func TestDefaultWorkflowFileFollowsSelectedWorkspace(t *testing.T) {
	for _, source := range []string{"flag", "env", "user"} {
		t.Run(source, func(t *testing.T) {
			opts := testOptions(t)
			workspace := filepath.Join(opts.Dir, "selected")
			switch source {
			case "flag":
				opts.Overrides = map[string]string{"workspace": "selected"}
			case "env":
				opts.LookupEnv = environment(map[string]string{"NOD_WORKSPACE": "selected"})
			case "user":
				writeConfig(t, opts.UserConfig, "version: 1\nworkspace: ../selected\n")
			}
			got, err := Load(opts)
			if err != nil {
				t.Fatal(err)
			}
			if got.Settings.File != filepath.Join(workspace, "nod.workflow.json") || got.Sources["file"] != "default" {
				t.Fatalf("default file did not follow workspace: %+v", got)
			}
			opts.Overrides = map[string]string{"workspace": "selected", "file": "explicit.json"}
			got, err = Load(opts)
			if err != nil {
				t.Fatal(err)
			}
			if got.Settings.File != filepath.Join(opts.Dir, "explicit.json") {
				t.Fatalf("explicit file incorrectly followed workspace: %+v", got)
			}
		})
	}
}

func TestExplicitConfigAndIOClassification(t *testing.T) {
	opts := testOptions(t)
	opts.ExplicitConfig = true
	opts.ProjectConfig = "selected/settings.yaml"
	_, err := Load(opts)
	if !IsInvalid(err) {
		t.Fatalf("explicit missing config must be invalid: %v", err)
	}
	writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), "version: 1\nconcurrency: 1\n")
	writeConfig(t, filepath.Join(opts.Dir, opts.ProjectConfig), "version: 1\nfile: selected.json\nconcurrency: 7\n")
	got, err := Load(opts)
	if err != nil || got.Settings.Concurrency != 7 ||
		got.Settings.File != filepath.Join(opts.Dir, "selected", "selected.json") {
		t.Fatalf("explicit selection failed: %+v, %v", got, err)
	}
	opts.ProjectConfig = ""
	if _, err := Load(opts); !IsInvalid(err) {
		t.Fatalf("explicit empty path must be invalid: %v", err)
	}
	opts.ExplicitConfig = false
	opts.UserConfig = opts.Dir
	_, err = Load(opts)
	if err == nil || IsInvalid(err) {
		t.Fatalf("reading a directory must be infrastructure failure: %v", err)
	}
	if !IsInvalid(fmt.Errorf("wrapped: %w", &InvalidError{Err: errors.New("bad")})) || IsInvalid(nil) {
		t.Fatal("invalid error wrapping broken")
	}
}

func TestInvalidYAMLAndProjectTrust(t *testing.T) {
	cases := []string{
		"", "version: [", "[]", "null", "version: 2\n", "format: json\n",
		"version: 1\nunknown: value\n", "version: 1\nversion: 1\n",
		"version: 1\n---\nversion: 1\n", "version: '1'\n",
		"version: 1\nconcurrency: '2'\n", "version: 1\noffline: 'false'\n",
		"version: 1\nconcurrency: -1\n", "version: 1\nformat: yaml\n",
		"version: 1\ngrace_period: 0s\n", "version: 1\ngrace_period: 2\n",
		"version: 1\nfile: null\n", "version: 1\nworkspace: ''\n",
		"version: 1\nstorage: []\n", "version: 1\nstorage: {root: ''}\n",
		"version: 1\nstorage: {root: value, secret: value}\n",
		"version: 1\nstorage.root: value\n",
	}
	for i, text := range cases {
		t.Run(fmt.Sprintf("user-%d", i), func(t *testing.T) {
			opts := testOptions(t)
			writeConfig(t, opts.UserConfig, text)
			if _, err := Load(opts); !IsInvalid(err) {
				t.Fatalf("expected invalid configuration for %q, got %v", text, err)
			}
		})
	}
	for _, setting := range []string{
		"storage: {root: state}", "storage.root: state", "trust: true",
		"secrets: {}", "secret_provider: keyring", "secret_env: {}", "secret_grants: {}",
		"keyring_scope: project", "secret_variables: {}",
	} {
		t.Run(setting, func(t *testing.T) {
			opts := testOptions(t)
			writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), "version: 1\n"+setting+"\n")
			if _, err := Load(opts); !IsInvalid(err) {
				t.Fatalf("project setting %q accepted: %v", setting, err)
			}
		})
	}
}

func TestEnvironmentSettingsAndMapLayerReplacement(t *testing.T) {
	opts := testOptions(t)
	writeConfig(t, opts.UserConfig, `version: 1
environment:
  USER_ONLY: user
  SHARED: user
secret_provider: env
secret_env:
  release/TOKEN: TOKEN_FROM_ENV
secret_grants:
  deploy/package: release/TOKEN
`)
	writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), `version: 1
environment:
  SHARED: project
  PROJECT_ONLY: ""
`)
	opts.LookupEnv = environment(map[string]string{"NOD_SECRET_PROVIDER": "keyring"})
	opts.Overrides = map[string]string{
		"environment.SHARED":           "flag",
		"environment.FLAG_ONLY":        "flag-value",
		"secret_env.release/FLAG":      "FLAG_TOKEN",
		"secret_grants.deploy/flagged": "release/FLAG",
	}
	got, err := Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	if got.Settings.SecretProvider != "keyring" || got.Sources["secret_provider"] != "env" {
		t.Fatalf("secret provider override not applied: %+v", got)
	}
	want := map[string]string{"SHARED": "flag", "PROJECT_ONLY": "", "FLAG_ONLY": "flag-value"}
	if len(got.Settings.Environment) != len(want) {
		t.Fatalf("project map did not replace user map: %#v", got.Settings.Environment)
	}
	for key, value := range want {
		if got.Settings.Environment[key] != value {
			t.Errorf("environment[%q] = %q, want %q", key, got.Settings.Environment[key], value)
		}
	}
	if got.Settings.SecretEnv["release/TOKEN"] != "TOKEN_FROM_ENV" ||
		got.Settings.SecretGrants["deploy/package"] != "release/TOKEN" ||
		got.Settings.SecretEnv["release/FLAG"] != "FLAG_TOKEN" ||
		got.Settings.SecretGrants["deploy/flagged"] != "release/FLAG" {
		t.Fatalf("user secret mappings not loaded: %+v", got.Settings)
	}
}

func TestEnvironmentMappingValidation(t *testing.T) {
	for _, doc := range []string{
		"version: 1\nenvironment: null\n",
		"version: 1\nenvironment: {A: value, A: other}\n",
		"version: 1\nenvironment: {A: value, a: other}\n",
		"version: 1\nenvironment: {A-B: value}\n",
		"version: 1\nenvironment: {A: null}\n",
		"version: 1\nenvironment: {A: \"bad\\0value\"}\n",
		"version: 1\nsecret_env: {bad: TOKEN}\n",
		"version: 1\nsecret_env: {release/TOKEN: bad-name}\n",
		"version: 1\nsecret_env: {release/TOKEN: TOKEN, other/KEY: token}\n",
		"version: 1\nsecret_grants: {bad: release/TOKEN}\n",
		"version: 1\nsecret_grants: {deploy/package: bad/ref/too-many}\n",
		"version: 1\nsecret_provider: vault\n",
	} {
		opts := testOptions(t)
		writeConfig(t, opts.UserConfig, doc)
		if _, err := Load(opts); !IsInvalid(err) {
			t.Errorf("invalid mappings accepted (%q): %v", doc, err)
		}
	}
	for _, field := range []string{"secret_provider", "secret_env", "secret_grants"} {
		opts := testOptions(t)
		writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), "version: 1\n"+field+": {}\n")
		if _, err := Load(opts); !IsInvalid(err) {
			t.Errorf("project setting %s accepted: %v", field, err)
		}
	}
	opts := testOptions(t)
	writeConfig(t, opts.UserConfig, "version: 1\nenvironment: {TOKEN: literal}\nsecret_env: {release/TOKEN: TOKEN}\n")
	if _, err := Load(opts); !IsInvalid(err) {
		t.Fatalf("cross-map environment name collision accepted: %v", err)
	}
}

func TestEmptyEnvironmentAndOverrides(t *testing.T) {
	for _, field := range fields {
		t.Run(field.key, func(t *testing.T) {
			opts := testOptions(t)
			opts.LookupEnv = environment(map[string]string{field.env: ""})
			if _, err := Load(opts); !IsInvalid(err) {
				t.Fatalf("empty %s accepted: %v", field.env, err)
			}
			opts.LookupEnv = environment(nil)
			opts.Overrides = map[string]string{field.key: ""}
			if _, err := Load(opts); !IsInvalid(err) {
				t.Fatalf("empty override %s accepted: %v", field.key, err)
			}
		})
	}
	for key, value := range map[string]string{
		"concurrency": "-1", "offline": "maybe", "format": "yaml", "grace_period": "-1s", "unknown": "x",
	} {
		opts := testOptions(t)
		opts.Overrides = map[string]string{key: value}
		if _, err := Load(opts); !IsInvalid(err) {
			t.Errorf("invalid override %s=%s accepted: %v", key, value, err)
		}
	}
}

func TestStorageValidation(t *testing.T) {
	opts := testOptions(t)
	file := filepath.Join(opts.Dir, "file")
	writeConfig(t, file, "not a directory")
	for _, root := range []string{filepath.VolumeName(opts.Dir) + string(filepath.Separator), file} {
		opts.Overrides = map[string]string{"storage.root": root}
		if _, err := Load(opts); !IsInvalid(err) {
			t.Errorf("unsafe storage root %q accepted: %v", root, err)
		}
	}
	opts.Overrides = map[string]string{"storage.root": filepath.Join(opts.Dir, "missing")}
	if _, err := Load(opts); err != nil {
		t.Fatalf("missing storage root should not be created or rejected: %v", err)
	}
}

func TestDefaultUserConfigAndEmptyInvocationDirectory(t *testing.T) {
	opts := testOptions(t)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(opts.Dir, "xdg"))
	t.Setenv("HOME", opts.Dir)
	t.Setenv("APPDATA", filepath.Join(opts.Dir, "appdata"))
	root, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	writeConfig(t, filepath.Join(root, "nod", "config.yaml"), "version: 1\nquiet: true\n")
	opts.UserConfig = ""
	opts.Dir = ""
	got, err := Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if !got.Settings.Quiet || got.Settings.Workspace != cwd || got.Sources["quiet"] != "user" {
		t.Fatalf("default discovery/cwd failed: %+v", got)
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"grace_period":"2s"`) ||
		!strings.Contains(string(data), `"non_interactive":false`) {
		t.Fatalf("unexpected JSON: %s", data)
	}
}

func TestLoadFailureRetainsTrustedDiagnosticFormat(t *testing.T) {
	cases := []struct {
		name, user, project, envFormat, flagFormat, invalidOverride, want, source string
	}{
		{"malformed-project", "version: 1\nformat: json\n", "version: [", "", "", "", "json", "user"},
		{"unknown-project", "version: 1\nformat: json\n", "version: 1\ntrust: true\n", "", "", "", "json", "user"},
		{"untrusted-project-format", "version: 1\nformat: text\n", "version: 1\nformat: json\ntrust: true\n", "", "", "", "text", "user"},
		{"malformed-user", "version: 1\nformat: json\nunknown: value\n", "", "", "", "", "text", "default"},
		{"environment-priority", "version: 1\nformat: json\n", "version: [", "text", "", "", "text", "env"},
		{"flag-priority", "version: 1\nformat: text\n", "version: [", "text", "json", "", "json", "flag"},
		{"invalid-other-flag", "version: 1\nformat: text\n", "", "", "json", "-1", "json", "flag"},
		{"invalid-format-flag", "version: 1\nformat: json\n", "", "text", "yaml", "", "text", "env"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := testOptions(t)
			writeConfig(t, opts.UserConfig, tc.user)
			if tc.project != "" {
				writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), tc.project)
			}
			env := map[string]string{}
			if tc.envFormat != "" {
				env["NOD_FORMAT"] = tc.envFormat
			}
			opts.LookupEnv = environment(env)
			opts.Overrides = map[string]string{}
			if tc.flagFormat != "" {
				opts.Overrides["format"] = tc.flagFormat
			}
			if tc.invalidOverride != "" {
				opts.Overrides["concurrency"] = tc.invalidOverride
			}
			effective, err := Load(opts)
			if !IsInvalid(err) {
				t.Fatalf("expected invalid settings, got %v", err)
			}
			if effective.Settings.Format != tc.want || effective.Sources["format"] != tc.source {
				t.Fatalf("diagnostic format = %q (%s), want %q (%s)",
					effective.Settings.Format, effective.Sources["format"], tc.want, tc.source)
			}
		})
	}
	t.Run("final-storage-validation", func(t *testing.T) {
		opts := testOptions(t)
		writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), "version: 1\nformat: json\n")
		root := filepath.Join(opts.Dir, "not-directory")
		writeConfig(t, root, "file")
		opts.Overrides = map[string]string{"storage.root": root}
		effective, err := Load(opts)
		if !IsInvalid(err) || effective.Settings.Format != "json" || effective.Sources["format"] != "project" {
			t.Fatalf("final validation lost format: %+v, %v", effective, err)
		}
	})
	t.Run("project-io-error", func(t *testing.T) {
		opts := testOptions(t)
		writeConfig(t, opts.UserConfig, "version: 1\nformat: json\n")
		opts.ExplicitConfig = true
		opts.ProjectConfig = opts.Dir
		effective, err := Load(opts)
		if err == nil || IsInvalid(err) || effective.Settings.Format != "json" {
			t.Fatalf("project IO error lost format: %+v, %v", effective, err)
		}
	})
}

func TestArtifactLimitSettings(t *testing.T) {
	opts := testOptions(t)
	effective, err := Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	if s := effective.Settings; s.ArtifactMaxFiles != 10_000 || s.ArtifactMaxFileSize != 1<<30 || s.ArtifactMaxTotalSize != 1<<30 {
		t.Fatalf("default artifact limits = %d, %d, %d", s.ArtifactMaxFiles, s.ArtifactMaxFileSize, s.ArtifactMaxTotalSize)
	}
	writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), "version: 1\nartifact_max_files: 2000\nartifact_max_file_size: 64MiB\nartifact_max_total_size: 1048576\n")
	opts.LookupEnv = environment(map[string]string{"NOD_ARTIFACT_MAX_TOTAL_SIZE": "2GiB"})
	effective, err = Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	if s := effective.Settings; s.ArtifactMaxFiles != 2000 || s.ArtifactMaxFileSize != 64<<20 || s.ArtifactMaxTotalSize != 2<<30 ||
		effective.Sources["artifact_max_files"] != "project" || effective.Sources["artifact_max_total_size"] != "env" {
		t.Fatalf("artifact limits = %d, %d, %d from %v", s.ArtifactMaxFiles, s.ArtifactMaxFileSize, s.ArtifactMaxTotalSize, effective.Sources)
	}
	writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), "version: 1\nartifact_max_file_size: 010\n")
	opts.LookupEnv = environment(nil)
	if effective, err = Load(opts); err != nil || effective.Settings.ArtifactMaxFileSize != 10 {
		t.Fatalf("leading-zero size = %d, %v", effective.Settings.ArtifactMaxFileSize, err)
	}
	for _, text := range []string{
		"version: 1\nartifact_max_file_size: 0x10\n",
		"version: 1\nartifact_max_files: \"20\"\n", "version: 1\nartifact_max_files: 0\n",
		"version: 1\nartifact_max_file_size: 0\n", "version: 1\nartifact_max_file_size: 1.5GiB\n",
		"version: 1\nartifact_max_total_size: 5GiB\n", "version: 1\nartifact_max_total_size: 1 GiB\n",
	} {
		writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), text)
		if _, err := Load(opts); !IsInvalid(err) {
			t.Errorf("%q accepted: %v", text, err)
		}
	}
}
