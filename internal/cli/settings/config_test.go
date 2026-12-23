package settings

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestSetPreservesFieldsAndSecuresAtomicReplacement(t *testing.T) {
	opts := testOptions(t)
	writeConfig(t, opts.UserConfig, `# user preferences
version: 1
format: json
offline: true
concurrency: 3 # jobs
storage_root: state
`)
	beforeInfo, err := os.Stat(opts.UserConfig)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(opts.UserConfig, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(opts.UserConfig), 0755); err != nil {
		t.Fatal(err)
	}
	if err := Set(opts.UserConfig, "concurrency", "0", opts.Dir); err != nil {
		t.Fatal(err)
	}
	got, err := Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	if got.Settings.Concurrency != 0 || !got.Settings.Offline || got.Settings.Format != "json" ||
		got.Settings.StorageRoot != filepath.Join(filepath.Dir(opts.UserConfig), "state") {
		t.Fatalf("other fields not preserved: %+v", got.Settings)
	}
	afterInfo, err := os.Stat(opts.UserConfig)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(beforeInfo, afterInfo) {
		t.Fatal("config was overwritten in place rather than atomically replaced")
	}
	dirInfo, err := os.Stat(filepath.Dir(opts.UserConfig))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && (afterInfo.Mode().Perm() != 0600 || dirInfo.Mode().Perm() != 0700) {
		t.Fatalf("insecure permissions: file %o, dir %o", afterInfo.Mode().Perm(), dirInfo.Mode().Perm())
	}
	data, err := os.ReadFile(opts.UserConfig)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "# user preferences") || !strings.Contains(string(data), "# jobs") {
		t.Fatalf("comments lost: %s", data)
	}
	entries, err := os.ReadDir(filepath.Dir(opts.UserConfig))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Name() != lockName || entries[1].Name() != filepath.Base(opts.UserConfig) {
		t.Fatalf("replacement files leaked: %v", entries)
	}
}

func TestSetEffectiveConcurrentSnapshots(t *testing.T) {
	opts := testOptions(t)
	const count = 12
	results := make(chan error, count)
	for i := 0; i < count; i++ {
		go func(i int) {
			value := fmt.Sprint(i)
			effective, err := SetEffective(opts, "concurrency", value)
			if err == nil && effective.Settings.Concurrency != i {
				err = fmt.Errorf("set %s returned concurrency %d", value, effective.Settings.Concurrency)
			}
			results <- err
		}(i)
	}
	for i := 0; i < count; i++ {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if _, err := Load(opts); err != nil {
		t.Fatal(err)
	}
}

func TestSetEffectiveMergedEnvironmentReporting(t *testing.T) {
	opts := testOptions(t)
	project := filepath.Join(opts.Dir, ".nod.yaml")
	projectContent := "version: 1\nenvironment_merge: true\nenvironment: {SHARED: project}\n"
	writeConfig(t, project, projectContent)
	for _, tc := range []struct {
		key, value string
		effective  bool
	}{
		{"environment.USER", "user", true},
		{"environment.SHARED", "user", false},
		{"environment", `{"USER":"user","SHARED":"user"}`, false},
	} {
		result, err := SetEffective(opts, tc.key, tc.value)
		if err != nil {
			t.Fatal(err)
		}
		effective, value, safe := result.UserSettingResult(tc.key)
		if effective != tc.effective || value != nil || safe {
			t.Errorf("%s: effective=%t, value=%v, safe=%t", tc.key, effective, value, safe)
		}
	}
	opts.Overrides = map[string]string{"environment.USER": "flag"}
	result, err := SetEffective(opts, "environment.USER", "new")
	if err != nil {
		t.Fatal(err)
	}
	if effective, _, _ := result.UserSettingResult("environment.USER"); effective {
		t.Fatal("flag-overridden user entry reported effective")
	}
	opts.Overrides = nil
	writeConfig(t, project, "version: 1\nenvironment_merge: true\nenvironment: {}\n")
	result, err = SetEffective(opts, "environment", `{"USER":"user"}`)
	if err != nil {
		t.Fatal(err)
	}
	if effective, value, safe := result.UserSettingResult("environment"); !effective || value != nil || safe {
		t.Fatalf("unchanged merged user map: effective=%t, value=%v, safe=%t", effective, value, safe)
	}
	writeConfig(t, project, "version: 1\nenvironment_merge: true\n")
	opts.Overrides = map[string]string{"environment.FLAG": "flag"}
	result, err = SetEffective(opts, "environment.USER", "user")
	if err != nil {
		t.Fatal(err)
	}
	if effective, _, _ := result.UserSettingResult("environment.USER"); !effective {
		t.Fatal("inherited user entry reported ineffective")
	}
	if effective, _, _ := result.UserSettingResult("environment"); effective {
		t.Fatal("whole user map reported effective despite flag addition")
	}
	opts.Overrides = nil
	writeConfig(t, project, projectContent)
	before, err := os.ReadFile(opts.UserConfig)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SetEffective(opts, "environment.shared", "invalid alias"); !IsInvalid(err) {
		t.Fatalf("case alias accepted: %v", err)
	}
	after, err := os.ReadFile(opts.UserConfig)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("invalid update modified user file: %q, %v", after, err)
	}
	data, err := os.ReadFile(project)
	if err != nil || string(data) != projectContent {
		t.Fatalf("project file modified: %q, %v", data, err)
	}
}

func TestRemoveEffectiveMapAndStorageKeys(t *testing.T) {
	opts := testOptions(t)
	writeConfig(t, opts.UserConfig, `version: 1
storage_root: state
environment: {MODE: development}
secret_env: {release/API: API_TOKEN}
secret_grants: {deploy/api: release/API}
`)
	for _, test := range []struct {
		key, removedField string
	}{
		{"environment", "environment"},
		{"secret_env.release/API", "secret_env"},
		{"secret_grants.deploy/api", "secret_grants"},
		{"storage_root", "storage_root"},
	} {
		t.Run(test.key, func(t *testing.T) {
			removed, err := RemoveEffective(opts, test.key)
			if err != nil || !removed {
				t.Fatalf("RemoveEffective(%q) = %t, %v", test.key, removed, err)
			}
			values, _, err := readConfig(opts.UserConfig, true, false)
			if err != nil {
				t.Fatal(err)
			}
			if _, exists := values[test.removedField]; exists {
				t.Fatalf("%s remains after removal: %v", test.removedField, values)
			}
			if _, err := Load(opts); err != nil {
				t.Fatalf("removal produced invalid configuration: %v", err)
			}
		})
	}
}

func TestRemoveEffectiveMissingConfigDoesNotCreateDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "not-created", "config.yaml")
	removed, err := RemoveEffective(Options{Dir: dir, UserConfig: path}, "concurrency")
	if err != nil || removed {
		t.Fatalf("RemoveEffective on missing config = %t, %v", removed, err)
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("no-op removal created config directory: %v", err)
	}
}

func TestRemoveEffectiveRejectsUnknownAndVersion(t *testing.T) {
	opts := testOptions(t)
	original := "version: 1\nconcurrency: 3\n"
	writeConfig(t, opts.UserConfig, original)
	for _, key := range []string{"unknown", "version"} {
		if _, err := RemoveEffective(opts, key); !IsInvalid(err) {
			t.Errorf("RemoveEffective(%q) accepted: %v", key, err)
		}
		data, err := os.ReadFile(opts.UserConfig)
		if err != nil || string(data) != original {
			t.Fatalf("invalid removal changed config: %q, %v", data, err)
		}
	}
}

func TestRemoveEffectiveConcurrentSetPreservesBothChanges(t *testing.T) {
	opts := testOptions(t)
	for i := 0; i < 12; i++ {
		writeConfig(t, opts.UserConfig, "version: 1\nconcurrency: 3\n")
		start := make(chan struct{})
		results := make(chan error, 2)
		go func() {
			<-start
			_, err := SetEffective(opts, "quiet", "true")
			results <- err
		}()
		go func() {
			<-start
			removed, err := RemoveEffective(opts, "concurrency")
			if err == nil && !removed {
				err = fmt.Errorf("concurrency was not removed")
			}
			results <- err
		}()
		close(start)
		for result := 0; result < 2; result++ {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
		values, _, err := readConfig(opts.UserConfig, true, false)
		if err != nil {
			t.Fatal(err)
		}
		if values["quiet"] != "true" {
			t.Fatalf("concurrent set was lost: %v", values)
		}
		if _, exists := values["concurrency"]; exists {
			t.Fatalf("concurrent remove was lost: %v", values)
		}
	}
}

func TestSetEverySettingAndPathResolution(t *testing.T) {
	values := map[string]string{
		"workspace": "workspace", "frontend": "custom", "file": "custom.json", "backend": "remote",
		"concurrency": "0", "offline": "false", "format": "json", "quiet": "false",
		"no_color": "false", "non_interactive": "false", "storage_root": "state", "grace_period": "500ms",
		"artifact_max_files": "20000", "artifact_max_file_size": "512MiB", "artifact_max_total_size": "4294967296",
		"pages_max_site_size": "512MiB", "cache_max_size": "2GiB", "gitlab.max_inputs": "513",
	}
	for key, value := range values {
		t.Run(key, func(t *testing.T) {
			opts := testOptions(t)
			if err := Set(opts.UserConfig, key, value, opts.Dir); err != nil {
				t.Fatal(err)
			}
			parsed, _, err := readConfig(opts.UserConfig, true, false)
			if err != nil {
				t.Fatal(err)
			}
			want := value
			if key == "workspace" || key == "file" || key == "storage_root" {
				want = filepath.Join(opts.Dir, value)
			}
			if parsed[key] != want || parsed["version"] != "1" {
				t.Fatalf("stored values = %v, want %s=%s", parsed, key, want)
			}
			if _, err := Load(opts); err != nil {
				t.Fatalf("set created unloadable settings: %v", err)
			}
			if key == "storage_root" {
				if _, err := os.Stat(want); !os.IsNotExist(err) {
					t.Fatalf("Set created storage root: %v", err)
				}
			}
		})
	}
}

func TestGitLabNamespaceSettings(t *testing.T) {
	opts := testOptions(t)
	for key, value := range map[string]string{
		"gitlab.url":                  "https://gitlab.example",
		"gitlab.max_inputs":           "600",
		"gitlab.max_extends_depth":    "42",
		"gitlab.max_source_files":     "800",
		"gitlab.no_git_context":       "true",
		"gitlab.allow_duplicate_keys": "true",
		"gitlab.source_hosts":         `["other.example"]`,
	} {
		if err := Set(opts.UserConfig, key, value, opts.Dir); err != nil {
			t.Fatalf("set %s: %v", key, err)
		}
	}
	writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), "version: 1\ngitlab:\n  max_inputs: 700\n  allow_duplicate_keys: false\n")
	got, err := Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	if got.Settings.GitLabURL != "https://gitlab.example" || got.Settings.GitLabMaxInputs != 700 ||
		got.Settings.GitLabMaxSourceFiles != 800 || got.Settings.GitLabMaxExtendsDepth != 42 || got.Settings.GitLabAllowDuplicateKeys || !got.Settings.NoGitContext ||
		!reflect.DeepEqual(got.Settings.SourceHosts, []string{"other.example"}) ||
		got.Sources["gitlab.allow_duplicate_keys"] != "project" {
		t.Fatalf("merged settings: %+v, sources: %v", got.Settings, got.Sources)
	}
	encoded, err := json.Marshal(got.Settings)
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err := json.Unmarshal(encoded, &result); err != nil {
		t.Fatal(err)
	}
	namespace, ok := result["gitlab"].(map[string]any)
	if !ok || namespace["url"] != "https://gitlab.example" || namespace["max_inputs"] != float64(700) || namespace["max_source_files"] != float64(800) || namespace["max_extends_depth"] != float64(42) ||
		namespace["allow_duplicate_keys"] != false || result["gitlab_url"] != nil {
		t.Fatalf("JSON settings = %s", encoded)
	}
	opts.LookupEnv = environment(map[string]string{"NOD_GITLAB_ALLOW_DUPLICATE_KEYS": "true"})
	got, err = Load(opts)
	if err != nil || !got.Settings.GitLabAllowDuplicateKeys || got.Sources["gitlab.allow_duplicate_keys"] != "env" {
		t.Fatalf("environment override: %+v, %v", got, err)
	}
	removed, err := RemoveEffective(opts, "gitlab.url")
	if err != nil || !removed {
		t.Fatalf("remove nested setting: removed=%v err=%v", removed, err)
	}
	data, err := os.ReadFile(opts.UserConfig)
	if err != nil || !strings.Contains(string(data), "gitlab:\n") || strings.Contains(string(data), "  url:") ||
		!strings.Contains(string(data), "  max_inputs: 600") {
		t.Fatalf("nested update damaged other settings: %q, %v", data, err)
	}
}

func TestGitLabNamespaceRejectsOldAndInvalidSettings(t *testing.T) {
	for _, config := range []string{
		"gitlab_url: https://gitlab.example",
		"gitlab_max_inputs: 512",
		"no_git_context: true",
		"source_hosts: []",
		"gitlab.url: https://gitlab.example",
		"gitlab: true",
		"gitlab:\n  unknown: true",
		"gitlab:\n  allow_duplicate_keys: true\n  allow_duplicate_keys: false",
		"gitlab: {}\ngitlab: {}",
	} {
		t.Run(config, func(t *testing.T) {
			opts := testOptions(t)
			writeConfig(t, opts.UserConfig, "version: 1\n"+config+"\n")
			if _, err := Load(opts); !IsInvalid(err) {
				t.Fatalf("accepted invalid configuration: %v", err)
			}
		})
	}
	for _, key := range []string{"gitlab_url", "gitlab_max_inputs", "no_git_context", "source_hosts"} {
		opts := testOptions(t)
		if err := Set(opts.UserConfig, key, "true", opts.Dir); !IsInvalid(err) {
			t.Errorf("accepted old key %s: %v", key, err)
		}
	}
}

func TestSetRejectsInvalidWithoutChangingConfiguration(t *testing.T) {
	opts := testOptions(t)
	original := "version: 1\nformat: json\n"
	writeConfig(t, opts.UserConfig, original)
	for key, value := range map[string]string{
		"version": "1", "unknown": "value", "file": "", "storage_root": "",
		"concurrency": "-1", "grace_period": "0s", "format": "yaml", "quiet": "invalid",
		"artifact_max_files": "50001", "artifact_max_file_size": "2GiB", "artifact_max_total_size": "1GB",
		"pages_max_site_size": "5GiB", "cache_max_size": "5GiB", "gitlab.max_inputs": "0", "gitlab.max_source_files": "0",
	} {
		if err := Set(opts.UserConfig, key, value, opts.Dir); !IsInvalid(err) {
			t.Errorf("%s should be invalid: %v", key, err)
		}
		data, err := os.ReadFile(opts.UserConfig)
		if err != nil || string(data) != original {
			t.Fatalf("failed Set changed config: %s, %v", data, err)
		}
	}
	invalid := "version: 1\nsecret_provider: invalid\n"
	writeConfig(t, opts.UserConfig, invalid)
	if err := Set(opts.UserConfig, "quiet", "true", opts.Dir); !IsInvalid(err) {
		t.Fatalf("existing invalid config accepted: %v", err)
	}
	data, err := os.ReadFile(opts.UserConfig)
	if err != nil || string(data) != invalid {
		t.Fatalf("invalid config rewritten: %s, %v", data, err)
	}
}

func TestSetEnvironmentAndSecretMappingsPreservesEntries(t *testing.T) {
	opts := testOptions(t)
	writeConfig(t, opts.UserConfig, `version: 1
format: json
environment:
  EXISTING: value
secret_env:
  release/OLD: OLD_TOKEN
secret_grants:
  deploy/old: release/OLD
`)
	for _, update := range []struct{ key, value string }{
		{"environment.EMPTY", ""},
		{"environment.NEW", "literal"},
		{"secret_env.release/NEW", "NEW_TOKEN"},
		{"secret_grants.deploy/new", "release/NEW"},
		{"secret_provider", "env"},
	} {
		if err := Set(opts.UserConfig, update.key, update.value, opts.Dir); err != nil {
			t.Fatalf("Set(%q) failed: %v", update.key, err)
		}
	}
	got, err := Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	if got.Settings.Environment["EXISTING"] != "value" ||
		got.Settings.Environment["EMPTY"] != "" || got.Settings.Environment["NEW"] != "literal" {
		t.Fatalf("environment entries were not preserved: %#v", got.Settings.Environment)
	}
	if got.Settings.SecretEnv["release/OLD"] != "OLD_TOKEN" ||
		got.Settings.SecretEnv["release/NEW"] != "NEW_TOKEN" ||
		got.Settings.SecretGrants["deploy/old"] != "release/OLD" ||
		got.Settings.SecretGrants["deploy/new"] != "release/NEW" ||
		got.Settings.SecretProvider != "env" {
		t.Fatalf("secret mappings were not preserved: %+v", got.Settings)
	}
	parsed, _, err := readConfig(opts.UserConfig, true, false)
	if err != nil || parsed["environment"] == "" || parsed["secret_env"] == "" || parsed["secret_grants"] == "" {
		t.Fatalf("mapping fields were not serialized: %v, %v", parsed, err)
	}
}

func TestSetRejectsInvalidEnvironmentMappingWithoutChangingFile(t *testing.T) {
	opts := testOptions(t)
	original := "version: 1\nenvironment: {KEEP: value}\n"
	writeConfig(t, opts.UserConfig, original)
	for _, update := range []struct{ key, value string }{
		{"environment.BAD-NAME", "x"},
		{"environment.NUL", "a\x00b"},
		{"environment.keep", "collision"},
		{"secret_env.bad", "TOKEN"},
		{"secret_env.release/TOKEN", "NOT-PORTABLE"},
		{"secret_grants.bad", "release/TOKEN"},
		{"secret_grants.deploy/job", "bad/ref/too-many"},
		{"secret_provider", ""},
		{"secret_provider", "vault"},
		{"environment", `{"MODE":null}`},
		{"environment", `{"MODE":false}`},
		{"environment", `[]`},
		{"environment", `{"MODE":"value"} {}`},
		{"environment", `{"MODE":"first","MODE":"second"}`},
		{"secret_env", `{"release/token":"FIRST","release/token":"SECOND"}`},
		{"secret_grants", `{"deploy/token":"release/first","deploy/token":"release/second"}`},
	} {
		if err := Set(opts.UserConfig, update.key, update.value, opts.Dir); !IsInvalid(err) {
			t.Errorf("Set(%q, ...) accepted invalid value: %v", update.key, err)
		}
		data, err := os.ReadFile(opts.UserConfig)
		if err != nil || string(data) != original {
			t.Fatalf("invalid Set changed configuration: %q, %v", data, err)
		}
	}
}

func TestSetReplacesMappingFieldsWithReloadableYAML(t *testing.T) {
	for _, field := range []string{"environment", "secret_env", "secret_grants"} {
		t.Run(field, func(t *testing.T) {
			opts := testOptions(t)
			writeConfig(t, opts.UserConfig, `version: 1
format: json
environment: {EXISTING: literal}
secret_env: {release/OLD: OLD_TOKEN}
secret_grants: {deploy/old: release/OLD}
`)
			want := map[string]string{"NEW": ""}
			if field == "secret_env" {
				want = map[string]string{"release/new": "NEW_TOKEN"}
			} else if field == "secret_grants" {
				want = map[string]string{"build-job/api-token": "release/new"}
			}
			for _, values := range []map[string]string{want, {}} {
				encoded, err := json.Marshal(values)
				if err != nil {
					t.Fatal(err)
				}
				if err := Set(opts.UserConfig, field, string(encoded), opts.Dir); err != nil {
					t.Fatal(err)
				}
				loaded, err := Load(opts)
				if err != nil {
					t.Fatalf("Set produced unloadable mapping: %v", err)
				}
				got := loaded.Settings.Environment
				if field == "secret_env" {
					got = loaded.Settings.SecretEnv
				} else if field == "secret_grants" {
					got = loaded.Settings.SecretGrants
				}
				if !reflect.DeepEqual(got, values) || loaded.Settings.Format != "json" {
					t.Fatalf("mapping replacement or unrelated setting changed: %+v", loaded.Settings)
				}
			}
		})
	}
}

func TestSetRejectsCrossMappingCollisionsBeforePublishing(t *testing.T) {
	for _, update := range []struct{ key, value string }{
		{"environment", `{"TOKEN":"literal"}`},
		{"secret_env", `{"release/other":"EXISTING"}`},
	} {
		t.Run(update.key, func(t *testing.T) {
			opts := testOptions(t)
			original := "version: 1\nenvironment: {EXISTING: value}\nsecret_env: {release/token: TOKEN}\n"
			writeConfig(t, opts.UserConfig, original)
			if err := Set(opts.UserConfig, update.key, update.value, opts.Dir); !IsInvalid(err) {
				t.Fatalf("cross-map collision accepted: %v", err)
			}
			data, err := os.ReadFile(opts.UserConfig)
			if err != nil || string(data) != original {
				t.Fatalf("invalid update changed configuration: %q, %v", data, err)
			}
		})
	}
}

func TestSetHyphenatedMapFieldPreservesIdentifier(t *testing.T) {
	opts := testOptions(t)
	if err := Set(opts.UserConfig, "secret-grants.build-job/api-token", "release/api-token", opts.Dir); err != nil {
		t.Fatal(err)
	}
	got, err := Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Settings.SecretGrants, map[string]string{"build-job/api-token": "release/api-token"}) {
		t.Fatalf("map key was rewritten: %v", got.Settings.SecretGrants)
	}
}

func TestSetJSONMappingPreservesEscapedUnicode(t *testing.T) {
	opts := testOptions(t)
	if err := Set(opts.UserConfig, "environment", `{"LABEL":"\ud83d\ude00"}`, opts.Dir); err != nil {
		t.Fatal(err)
	}
	got, err := Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	if got.Settings.Environment["LABEL"] != "\U0001f600" {
		t.Fatalf("escaped value was changed: %q", got.Settings.Environment["LABEL"])
	}
}

func TestSetRenameFailureLeavesNoReplacementFile(t *testing.T) {
	opts := testOptions(t)
	// A path whose parent is a regular file fails before replacing any content.
	parent := filepath.Join(opts.Dir, "blocked")
	writeConfig(t, parent, "original")
	path := filepath.Join(parent, "config.yaml")
	err := Set(path, "quiet", "true", opts.Dir)
	if err == nil || IsInvalid(err) {
		t.Fatalf("filesystem failure must be infrastructure error: %v", err)
	}
	data, err := os.ReadFile(parent)
	if err != nil || string(data) != "original" {
		t.Fatalf("filesystem failure modified existing file: %s, %v", data, err)
	}
}

func TestSetDefaultConfigAndEmptyDir(t *testing.T) {
	opts := testOptions(t)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(opts.Dir, "xdg"))
	t.Setenv("HOME", opts.Dir)
	t.Setenv("APPDATA", filepath.Join(opts.Dir, "appdata"))
	if err := Set("", "storage_root", "private-state", ""); err != nil {
		t.Fatal(err)
	}
	root, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	values, _, err := readConfig(filepath.Join(root, "nod", "config.yaml"), true, false)
	if err != nil {
		t.Fatal(err)
	}
	if values["storage_root"] != filepath.Join(cwd, "private-state") {
		t.Fatalf("default config path resolution failed: %v", values)
	}
}

func TestSetDoesNotCreateConfigOnInvalidInput(t *testing.T) {
	opts := testOptions(t)
	for _, key := range []string{"version", "trust", "storage_root"} {
		if err := Set(opts.UserConfig, key, "", opts.Dir); !IsInvalid(err) {
			t.Fatalf("invalid %s accepted: %v", key, err)
		}
	}
	if _, err := os.Stat(filepath.Dir(opts.UserConfig)); !os.IsNotExist(err) {
		t.Fatalf("invalid input created config directory: %v", err)
	}
}

func TestSetRootAndNonDirectoryStorage(t *testing.T) {
	opts := testOptions(t)
	file := filepath.Join(opts.Dir, "file")
	writeConfig(t, file, "content")
	for i, root := range []string{filepath.VolumeName(opts.Dir) + string(filepath.Separator), file} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			if err := Set(opts.UserConfig, "storage_root", root, opts.Dir); !IsInvalid(err) {
				t.Fatalf("unsafe storage %q accepted: %v", root, err)
			}
		})
	}
}

func TestSetConcurrentProcessesPreserveEveryUpdate(t *testing.T) {
	opts := testOptions(t)
	writeConfig(t, opts.UserConfig, "version: 1\n")
	unlock, err := lockUserConfig(opts.UserConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if unlock != nil {
			if err := unlock(); err != nil {
				t.Error(err)
			}
		}
	}()
	updates := map[string]string{
		"concurrency": "7", "quiet": "true", "format": "json",
		"offline": "true", "no_color": "true", "grace_period": "500ms",
	}
	var helpers []*configHelper
	for key, value := range updates {
		helpers = append(helpers, startConfigHelper(t, opts.UserConfig, "set", key, value))
	}
	type result struct {
		helper *configHelper
		err    error
	}
	results := make(chan result, len(helpers))
	for _, helper := range helpers {
		go func() { results <- result{helper, <-helper.done} }()
	}
	timer := time.NewTimer(150 * time.Millisecond)
	defer timer.Stop()
	// All helpers have reached Set. None may complete before the parent releases
	// the lock; this also catches locking only the final atomic replacement.
	select {
	case completed := <-results:
		t.Fatalf("Set bypassed transaction lock: %v (%s)", completed.err, completed.helper.stderr.String())
	case <-timer.C:
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	unlock = nil
	for range helpers {
		completed := <-results
		if completed.err != nil {
			t.Fatalf("concurrent Set failed: %v (%s)", completed.err, completed.helper.stderr.String())
		}
	}
	values, _, err := readConfig(opts.UserConfig, true, false)
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range updates {
		if values[key] != value {
			t.Errorf("lost concurrent update %s: got %q, want %q", key, values[key], value)
		}
	}
}

func TestConfigLockReleasedOnProcessDeath(t *testing.T) {
	opts := testOptions(t)
	holder := startConfigHelper(t, opts.UserConfig, "hold", "", "")
	if err := holder.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-holder.done
	writer := startConfigHelper(t, opts.UserConfig, "set", "quiet", "true")
	if err := <-writer.done; err != nil {
		t.Fatalf("process death left a stale lock: %v (%s)", err, writer.stderr.String())
	}
	values, _, err := readConfig(opts.UserConfig, true, false)
	if err != nil || values["quiet"] != "true" {
		t.Fatalf("update after process death failed: %v, %v", values, err)
	}
}

type configHelper struct {
	cmd    *exec.Cmd
	done   chan error
	stderr bytes.Buffer
}

func startConfigHelper(t *testing.T, path, operation, key, value string) *configHelper {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	helper := &configHelper{done: make(chan error, 1)}
	helper.cmd = exec.CommandContext(ctx, os.Args[0], "-test.run=^TestConfigProcessHelper$")
	helper.cmd.Env = append(os.Environ(),
		"NOD_SETTINGS_TEST_OPERATION="+operation, "NOD_SETTINGS_TEST_PATH="+path,
		"NOD_SETTINGS_TEST_KEY="+key, "NOD_SETTINGS_TEST_VALUE="+value)
	helper.cmd.Stderr = &helper.stderr
	stdout, err := helper.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "ready\n" {
		cancel()
		helper.cmd.Wait()
		t.Fatalf("configuration helper failed to start: %q, %v (%s)", line, err, helper.stderr.String())
	}
	go func() { helper.done <- helper.cmd.Wait() }()
	return helper
}

func TestConfigProcessHelper(t *testing.T) {
	operation := os.Getenv("NOD_SETTINGS_TEST_OPERATION")
	if operation == "" {
		return
	}
	path := os.Getenv("NOD_SETTINGS_TEST_PATH")
	if operation == "hold" {
		unlock, err := lockUserConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := unlock(); err != nil {
				t.Error(err)
			}
		}()
		fmt.Println("ready")
		for {
			time.Sleep(time.Hour)
		}
	}
	fmt.Println("ready")
	if err := Set(path, os.Getenv("NOD_SETTINGS_TEST_KEY"), os.Getenv("NOD_SETTINGS_TEST_VALUE"), filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
}

func TestConfigLockRejectsUnsafePaths(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink", "directory"} {
		t.Run(kind, func(t *testing.T) {
			opts := testOptions(t)
			writeConfig(t, opts.UserConfig, "version: 1\n")
			lock := filepath.Join(filepath.Dir(opts.UserConfig), lockName)
			target := filepath.Join(opts.Dir, "target")
			writeConfig(t, target, "original")
			var err error
			switch kind {
			case "symlink":
				err = os.Symlink(target, lock)
			case "hardlink":
				err = os.Link(target, lock)
			case "directory":
				err = os.Mkdir(lock, 0700)
			}
			if err != nil {
				t.Skipf("cannot create test path: %v", err)
			}
			if err := Set(opts.UserConfig, "quiet", "true", opts.Dir); err == nil || IsInvalid(err) {
				t.Fatalf("unsafe lock should be an explicit infrastructure failure: %v", err)
			}
			data, err := os.ReadFile(target)
			if err != nil || string(data) != "original" {
				t.Fatalf("lock target changed: %q, %v", data, err)
			}
			data, err = os.ReadFile(opts.UserConfig)
			if err != nil || string(data) != "version: 1\n" {
				t.Fatalf("unsafe lock modified configuration: %q, %v", data, err)
			}
		})
	}
	t.Run("directory-symlink", func(t *testing.T) {
		opts := testOptions(t)
		target := filepath.Join(opts.Dir, "target")
		if err := os.Mkdir(target, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Dir(opts.UserConfig)); err != nil {
			t.Skipf("cannot create directory symlink: %v", err)
		}
		if err := Set(opts.UserConfig, "quiet", "true", opts.Dir); err == nil || IsInvalid(err) {
			t.Fatalf("symlink configuration directory accepted: %v", err)
		}
		entries, err := os.ReadDir(target)
		if err != nil || len(entries) != 0 {
			t.Fatalf("symlink target modified: %v, %v", entries, err)
		}
	})
}
