package settings

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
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
storage_root: state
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
		"no_color": "user", "non_interactive": "user", "storage_root": "user", "grace_period": "flag",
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
				opts.Overrides = map[string]string{"workspace": "flag-workspace", "file": "flag.json", "storage_root": "flag-state"}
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
		"version: 1\nstorage_root: []\n", "version: 1\nstorage_root: ''\n",
		"version: 1\nstorage: {root: value}\n",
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
		"storage_root: state", "trust: true",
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

func TestProjectEnvironmentMerge(t *testing.T) {
	for _, tc := range []struct {
		name, project string
		want          map[string]string
		source        string
	}{
		{"enabled", "environment_merge: true\nenvironment: {SHARED: project, PROJECT: value}\n",
			map[string]string{"USER": "user", "SHARED": "project", "PROJECT": "value"}, "project"},
		{"disabled", "environment_merge: false\nenvironment: {SHARED: project}\n",
			map[string]string{"SHARED": "project"}, "project"},
		{"default", "environment: {SHARED: project}\n",
			map[string]string{"SHARED": "project"}, "project"},
		{"empty", "environment_merge: true\nenvironment: {}\n",
			map[string]string{"USER": "user", "SHARED": "user"}, "project"},
		{"absent", "environment_merge: true\n",
			map[string]string{"USER": "user", "SHARED": "user"}, "user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := testOptions(t)
			writeConfig(t, opts.UserConfig, "version: 1\nenvironment: {USER: user, SHARED: user}\n")
			project := filepath.Join(opts.Dir, ".nod.yaml")
			content := "version: 1\n" + tc.project
			writeConfig(t, project, content)
			got, err := Load(opts)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Settings.Environment, tc.want) || got.Sources["environment"] != tc.source {
				t.Fatalf("environment = %#v, source %q", got.Settings.Environment, got.Sources["environment"])
			}
			data, err := os.ReadFile(project)
			if err != nil || string(data) != content {
				t.Fatalf("project file changed: %q, %v", data, err)
			}
		})
	}
}

func TestProjectEnvironmentMergeOverridesAndValidation(t *testing.T) {
	opts := testOptions(t)
	writeConfig(t, opts.UserConfig, "version: 1\nenvironment: {USER: user, SHARED: user}\n")
	project := filepath.Join(opts.Dir, ".nod.yaml")
	writeConfig(t, project, "version: 1\nenvironment_merge: true\nenvironment: {SHARED: project}\n")
	opts.Overrides = map[string]string{"environment.SHARED": "flag", "environment.FLAG": "flag"}
	got, err := Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"USER": "user", "SHARED": "flag", "FLAG": "flag"}
	if !reflect.DeepEqual(got.Settings.Environment, want) || got.Sources["environment"] != "project" || got.Sources["environment.SHARED"] != "flag" {
		t.Fatalf("flag precedence or origins incorrect: %+v", got)
	}
	opts.Overrides = map[string]string{"environment": `{"FLAG":"only"}`}
	got, err = Load(opts)
	if err != nil || !reflect.DeepEqual(got.Settings.Environment, map[string]string{"FLAG": "only"}) || got.Sources["environment"] != "flag" {
		t.Fatalf("whole-map flag replacement: %+v, %v", got, err)
	}
	opts.Overrides = nil
	for _, projectContent := range []string{
		"environment_merge: true\nenvironment: {user: project}\n",
		"environment_merge: true\nenvironment: {A: first, a: second}\n",
		"environment_merge: null\n",
		"environment_merge: 'true'\n",
	} {
		writeConfig(t, project, "version: 1\n"+projectContent)
		if _, err := Load(opts); !IsInvalid(err) {
			t.Errorf("invalid project accepted (%q): %v", projectContent, err)
		}
	}
	writeConfig(t, opts.UserConfig, "version: 1\nenvironment: {USER: user}\nsecret_env: {release/key: project}\n")
	writeConfig(t, project, "version: 1\nenvironment_merge: true\nenvironment: {PROJECT: project}\n")
	if _, err := Load(opts); !IsInvalid(err) {
		t.Fatalf("merged environment/secret collision accepted: %v", err)
	}
}

func TestEnvironmentMergeRejectedAsUserSetting(t *testing.T) {
	opts := testOptions(t)
	writeConfig(t, opts.UserConfig, "version: 1\nenvironment_merge: true\n")
	if _, err := Load(opts); !IsInvalid(err) {
		t.Fatalf("user environment_merge accepted: %v", err)
	}
	writeConfig(t, opts.UserConfig, "version: 1\n")
	if err := Set(opts.UserConfig, "environment_merge", "true", opts.Dir); !IsInvalid(err) {
		t.Fatalf("config set environment_merge accepted: %v", err)
	}
	if _, err := RemoveEffective(opts, "environment_merge"); !IsInvalid(err) {
		t.Fatalf("config remove environment_merge accepted: %v", err)
	}
	opts.Overrides = map[string]string{"environment_merge": "true"}
	if _, err := Load(opts); !IsInvalid(err) {
		t.Fatalf("environment_merge override accepted: %v", err)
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
		opts.Overrides = map[string]string{"storage_root": root}
		if _, err := Load(opts); !IsInvalid(err) {
			t.Errorf("unsafe storage root %q accepted: %v", root, err)
		}
	}
	opts.Overrides = map[string]string{"storage_root": filepath.Join(opts.Dir, "missing")}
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

func TestDefaultYAMLFileSelection(t *testing.T) {
	opts := testOptions(t)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(opts.Dir, "xdg"))
	t.Setenv("HOME", opts.Dir)
	t.Setenv("APPDATA", filepath.Join(opts.Dir, "appdata"))
	root, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	opts.UserConfig = ""
	userYML := filepath.Join(root, "nod", "config.yml")
	projectYML := filepath.Join(opts.Dir, ".nod.yml")
	writeConfig(t, userYML, "version: 1\nquiet: true\n")
	writeConfig(t, projectYML, "version: 1\nconcurrency: 3\n")
	writeConfig(t, filepath.Join(opts.Dir, "nod.workflow.yml"), "unused\n")
	got, err := Load(opts)
	if err != nil || !got.Settings.Quiet || got.Settings.Concurrency != 3 ||
		got.Sources["quiet"] != "user" || got.Sources["concurrency"] != "project" ||
		got.Settings.File != filepath.Join(opts.Dir, "nod.workflow.json") {
		t.Fatalf("yml defaults: %+v, %v", got, err)
	}
	if _, err := SetEffective(opts, "offline", "true"); err != nil {
		t.Fatal(err)
	}
	removed, err := RemoveEffective(opts, "quiet")
	if err != nil || !removed {
		t.Fatalf("remove from yml: %v, %v", removed, err)
	}
	values, _, err := readConfig(userYML, true, false)
	if err != nil || values["offline"] != "true" || values["quiet"] != "" {
		t.Fatalf("updates to yml: %v, %v", values, err)
	}
	if _, err := os.Stat(filepath.Join(root, "nod", "config.yaml")); !os.IsNotExist(err) {
		t.Fatalf("unexpected yaml creation: %v", err)
	}
	writeConfig(t, filepath.Join(root, "nod", "config.yaml"), "version: 1\nquiet: true\n")
	writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), "version: 1\nconcurrency: 7\n")
	got, err = Load(opts)
	if err != nil || !got.Settings.Quiet || got.Settings.Offline || got.Settings.Concurrency != 7 {
		t.Fatalf("yaml precedence: %+v, %v", got, err)
	}
	if err := Set("", "offline", "true", opts.Dir); err != nil {
		t.Fatal(err)
	}
	values, _, err = readConfig(filepath.Join(root, "nod", "config.yaml"), true, false)
	if err != nil || values["offline"] != "true" {
		t.Fatalf("update preferred yaml: %v, %v", values, err)
	}
	writeConfig(t, filepath.Join(root, "nod", "config.yaml"), "invalid: true\n")
	if _, err := Load(opts); !IsInvalid(err) {
		t.Fatalf("invalid preferred user config must not fall back: %v", err)
	}
	writeConfig(t, filepath.Join(root, "nod", "config.yaml"), "version: 1\n")
	writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), "version: 1\nsecret_provider: env\n")
	if _, err := Load(opts); !IsInvalid(err) {
		t.Fatalf("invalid preferred project must not fall back: %v", err)
	}
	if err := os.Remove(filepath.Join(opts.Dir, ".nod.yaml")); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, projectYML, "version: 1\nsecret_provider: env\n")
	if _, err := Load(opts); !IsInvalid(err) {
		t.Fatalf("yml project must respect trust restrictions: %v", err)
	}
	opts.ExplicitConfig = true
	opts.ProjectConfig = ".nod.yaml"
	if _, err := Load(opts); !IsInvalid(err) {
		t.Fatalf("explicit missing project must not fall back: %v", err)
	}
	opts.ExplicitConfig = false
	opts.ProjectConfig = ""
	opts.UserConfig = filepath.Join(root, "nod", "missing.yaml")
	writeConfig(t, filepath.Join(root, "nod", "missing.yml"), "version: 1\nbad_setting: true\n")
	if err := os.Remove(projectYML); err != nil {
		t.Fatal(err)
	}
	got, err = Load(opts)
	if err != nil || got.Sources["quiet"] != "default" {
		t.Fatalf("explicit user path must not fall back: %+v, %v", got, err)
	}
}

func TestDefaultSettingsDanglingSymlink(t *testing.T) {
	for _, scope := range []string{"user", "workspace"} {
		for _, tc := range []struct {
			extension string
			alternate bool
		}{{".yaml", false}, {".yaml", true}, {".yml", false}} {
			t.Run(fmt.Sprintf("%s/%s/alternate=%t", scope, tc.extension, tc.alternate), func(t *testing.T) {
				opts := testOptions(t)
				t.Setenv("XDG_CONFIG_HOME", filepath.Join(opts.Dir, "xdg"))
				t.Setenv("HOME", opts.Dir)
				t.Setenv("APPDATA", filepath.Join(opts.Dir, "appdata"))
				root, err := os.UserConfigDir()
				if err != nil {
					t.Fatal(err)
				}
				opts.UserConfig = ""
				base := filepath.Join(root, "nod", "config")
				if scope == "workspace" {
					base = filepath.Join(opts.Dir, ".nod")
				}
				path := base + tc.extension
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if tc.alternate {
					writeConfig(t, base+".yml", "version: 1\nquiet: true\n")
				}
				if err := os.Symlink(filepath.Join(opts.Dir, "missing"), path); err != nil {
					t.Skipf("cannot create symlink: %v", err)
				}
				_, err = Load(opts)
				if !IsInvalid(err) || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "dangling symlink") {
					t.Fatalf("dangling default must fail: %v", err)
				}
				if scope == "user" {
					if err := Set("", "offline", "true", opts.Dir); !IsInvalid(err) {
						t.Fatalf("set must reject dangling default: %v", err)
					}
					if _, err := RemoveEffective(opts, "quiet"); !IsInvalid(err) {
						t.Fatalf("remove must reject dangling default: %v", err)
					}
				}
				if tc.alternate {
					data, err := os.ReadFile(base + ".yml")
					if err != nil || string(data) != "version: 1\nquiet: true\n" {
						t.Fatalf("alternate configuration changed: %q, %v", data, err)
					}
				}
			})
		}
	}
}

func TestDefaultSettingsSymlinkStatError(t *testing.T) {
	opts := testOptions(t)
	path := filepath.Join(opts.Dir, ".nod.yaml")
	if err := os.Symlink(filepath.Base(path), path); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	_, err := defaultSettingsPath(path)
	if err == nil || IsInvalid(err) || !strings.Contains(err.Error(), "inspect configuration") {
		t.Fatalf("symlink stat error not reported: %v", err)
	}
}

func TestSettingsExplicitAndValidSymlinks(t *testing.T) {
	opts := testOptions(t)
	path := filepath.Join(opts.Dir, ".nod.yaml")
	target := filepath.Join(opts.Dir, "target.yaml")
	writeConfig(t, target, "version: 1\nconcurrency: 7\n")
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	got, err := Load(opts)
	if err != nil || got.Settings.Concurrency != 7 {
		t.Fatalf("valid default symlink: %+v, %v", got, err)
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	opts.ExplicitConfig = true
	opts.ProjectConfig = path
	if _, err := Load(opts); !IsInvalid(err) || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("explicit project symlink must retain missing-file behavior: %v", err)
	}
	opts.ExplicitConfig = false
	opts.ProjectConfig = filepath.Join(opts.Dir, "missing-project.yaml")
	opts.UserConfig = path
	got, err = Load(opts)
	if err != nil || got.Sources["concurrency"] != "default" {
		t.Fatalf("explicit user symlink must remain optional: %+v, %v", got, err)
	}
}

func TestWorkspaceSelectionFindsYMLProject(t *testing.T) {
	opts := testOptions(t)
	writeConfig(t, opts.UserConfig, "version: 1\nworkspace: ../selected\n")
	writeConfig(t, filepath.Join(opts.Dir, "selected", ".nod.yml"), "version: 1\nfile: chosen.json\n")
	got, err := Load(opts)
	if err != nil || got.Settings.File != filepath.Join(opts.Dir, "selected", "chosen.json") {
		t.Fatalf("selected workspace yml: %+v, %v", got, err)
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
		opts.Overrides = map[string]string{"storage_root": root}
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

func TestGitLabMaxInputsSetting(t *testing.T) {
	opts := testOptions(t)
	effective, err := Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	if effective.Settings.GitLabMaxInputs != 512 {
		t.Fatalf("default gitlab_max_inputs = %d, want 512", effective.Settings.GitLabMaxInputs)
	}

	writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), "version: 1\ngitlab:\n  max_inputs: 600\n")
	opts.LookupEnv = environment(map[string]string{"NOD_GITLAB_MAX_INPUTS": "700"})
	effective, err = Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	if effective.Settings.GitLabMaxInputs != 700 || effective.Sources["gitlab.max_inputs"] != "env" {
		t.Fatalf("gitlab_max_inputs = %d from %q, want 700 from env", effective.Settings.GitLabMaxInputs, effective.Sources["gitlab.max_inputs"])
	}

	opts.LookupEnv = environment(nil)
	effective, err = Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	if effective.Settings.GitLabMaxInputs != 600 || effective.Sources["gitlab.max_inputs"] != "project" {
		t.Fatalf("gitlab_max_inputs = %d from %q, want 600 from project", effective.Settings.GitLabMaxInputs, effective.Sources["gitlab.max_inputs"])
	}
	for _, text := range []string{
		"version: 1\ngitlab:\n  max_inputs: 0\n",
		"version: 1\ngitlab:\n  max_inputs: \"512\"\n",
	} {
		writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), text)
		if _, err := Load(opts); !IsInvalid(err) {
			t.Errorf("%q accepted: %v", text, err)
		}
	}
}

func TestGitLabMaxSourceFilesSetting(t *testing.T) {
	opts := testOptions(t)
	effective, err := Load(opts)
	if err != nil || effective.Settings.GitLabMaxSourceFiles != 512 {
		t.Fatalf("default: %+v, %v", effective.Settings, err)
	}
	writeConfig(t, opts.UserConfig, "version: 1\ngitlab:\n  max_source_files: 600\n")
	writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), "version: 1\ngitlab:\n  max_source_files: 700\n")
	for _, test := range []struct {
		name      string
		env       map[string]string
		overrides map[string]string
		want      int
		source    string
	}{
		{"project", nil, nil, 700, "project"},
		{"environment", map[string]string{"NOD_GITLAB_MAX_SOURCE_FILES": "800"}, nil, 800, "env"},
		{"flag", map[string]string{"NOD_GITLAB_MAX_SOURCE_FILES": "800"}, map[string]string{"gitlab.max_source_files": "900"}, 900, "flag"},
	} {
		t.Run(test.name, func(t *testing.T) {
			opts.LookupEnv, opts.Overrides = environment(test.env), test.overrides
			got, err := Load(opts)
			if err != nil || got.Settings.GitLabMaxSourceFiles != test.want || got.Sources["gitlab.max_source_files"] != test.source {
				t.Fatalf("settings=%+v sources=%v err=%v", got.Settings, got.Sources, err)
			}
		})
	}
	opts.LookupEnv, opts.Overrides = environment(nil), nil
	for _, value := range []string{"0", "-1", `"512"`} {
		writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), "version: 1\ngitlab:\n  max_source_files: "+value+"\n")
		if _, err := Load(opts); !IsInvalid(err) {
			t.Errorf("accepted %s: %v", value, err)
		}
	}
}

func TestGitLabMaxExtendsDepthSetting(t *testing.T) {
	opts := testOptions(t)
	effective, err := Load(opts)
	if err != nil || effective.Settings.GitLabMaxExtendsDepth != 32 {
		t.Fatalf("default: %+v, %v", effective.Settings, err)
	}
	writeConfig(t, opts.UserConfig, "version: 1\ngitlab:\n  max_extends_depth: 20\n")
	writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), "version: 1\ngitlab:\n  max_extends_depth: 30\n")
	for _, test := range []struct {
		name           string
		env, overrides map[string]string
		want           int
		source         string
	}{
		{"project", nil, nil, 30, "project"},
		{"environment", map[string]string{"NOD_GITLAB_MAX_EXTENDS_DEPTH": "40"}, nil, 40, "env"},
		{"flag", map[string]string{"NOD_GITLAB_MAX_EXTENDS_DEPTH": "40"}, map[string]string{"gitlab.max_extends_depth": "50"}, 50, "flag"},
	} {
		t.Run(test.name, func(t *testing.T) {
			opts.LookupEnv, opts.Overrides = environment(test.env), test.overrides
			got, err := Load(opts)
			if err != nil || got.Settings.GitLabMaxExtendsDepth != test.want || got.Sources["gitlab.max_extends_depth"] != test.source {
				t.Fatalf("settings=%+v sources=%v err=%v", got.Settings, got.Sources, err)
			}
		})
	}
	opts.LookupEnv, opts.Overrides = environment(nil), nil
	for _, value := range []string{"0", "-1", `"512"`} {
		writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), "version: 1\ngitlab:\n  max_extends_depth: "+value+"\n")
		if _, err := Load(opts); !IsInvalid(err) {
			t.Errorf("accepted %s: %v", value, err)
		}
	}
}

func TestArtifactLimitSettings(t *testing.T) {
	opts := testOptions(t)
	effective, err := Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	if s := effective.Settings; s.ArtifactMaxFiles != 10_000 || s.ArtifactMaxFileSize != 1<<30 || s.ArtifactMaxTotalSize != 1<<30 || s.PagesMaxSiteSize != 256<<20 || s.CacheMaxSize != 1<<30 {
		t.Fatalf("default size limits = %d, %d, %d, %d, %d", s.ArtifactMaxFiles, s.ArtifactMaxFileSize, s.ArtifactMaxTotalSize, s.PagesMaxSiteSize, s.CacheMaxSize)
	}
	writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), "version: 1\nartifact_max_files: 2000\nartifact_max_file_size: 64MiB\nartifact_max_total_size: 1048576\npages_max_site_size: 128MiB\ncache_max_size: 128MiB\n")
	opts.LookupEnv = environment(map[string]string{"NOD_ARTIFACT_MAX_TOTAL_SIZE": "2GiB", "NOD_PAGES_MAX_SITE_SIZE": "2GiB", "NOD_CACHE_MAX_SIZE": "4GiB"})
	effective, err = Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	if s := effective.Settings; s.ArtifactMaxFiles != 2000 || s.ArtifactMaxFileSize != 64<<20 || s.ArtifactMaxTotalSize != 2<<30 || s.PagesMaxSiteSize != 2<<30 || s.CacheMaxSize != 4<<30 ||
		effective.Sources["artifact_max_files"] != "project" || effective.Sources["artifact_max_total_size"] != "env" || effective.Sources["pages_max_site_size"] != "env" || effective.Sources["cache_max_size"] != "env" {
		t.Fatalf("size limits = %d, %d, %d, %d, %d from %v", s.ArtifactMaxFiles, s.ArtifactMaxFileSize, s.ArtifactMaxTotalSize, s.PagesMaxSiteSize, s.CacheMaxSize, effective.Sources)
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
		"version: 1\npages_max_site_size: 5GiB\n", "version: 1\npages_max_site_size: 1 GiB\n",
		"version: 1\ncache_max_size: 5GiB\n", "version: 1\ncache_max_size: 1 GiB\n",
	} {
		writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), text)
		if _, err := Load(opts); !IsInvalid(err) {
			t.Errorf("%q accepted: %v", text, err)
		}
	}
}
