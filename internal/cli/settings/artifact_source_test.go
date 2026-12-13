package settings

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPersistArtifactSourceSettings(t *testing.T) {
	opts := testOptions(t)
	lookup := opts.LookupEnv
	opts.LookupEnv = func(name string) (string, bool) {
		if name == "ARTIFACT_ACCESS_TOKEN" {
			t.Fatal("loading settings accessed the referenced credential")
		}
		return lookup(name)
	}
	for _, setting := range []struct{ key, value string }{
		{"artifact_token_env", "ARTIFACT_ACCESS_TOKEN"},
		{"artifact_url", "https://GitLab.Example:443/"},
		{"artifact_source", "gitlab"},
		{"artifact_hosts", `["CDN.Example", "storage.example:8443", "cdn.example"]`},
		{"gitlab.url", "https://GitLab.Example:8443/"},
		{"gitlab.source_hosts", `["Other.Example", "other.example"]`},
	} {
		got, err := SetEffective(opts, setting.key, setting.value)
		if err != nil {
			t.Fatalf("set %s: %v", setting.key, err)
		}
		if effective, _, ok := got.UserSettingResult(setting.key); !effective || !ok {
			t.Fatalf("setting %s did not report a user origin", setting.key)
		}
	}
	if _, err := SetEffective(opts, "artifact_token_ref", "gitlab/artifact-reader"); !IsInvalid(err) {
		t.Fatalf("accepted two credentials in one setting layer: %v", err)
	}
	got, err := Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	s := got.Settings
	if s.ArtifactSource != "gitlab" || s.ArtifactURL != "https://gitlab.example:443" || s.ArtifactTokenEnv != "ARTIFACT_ACCESS_TOKEN" ||
		s.ArtifactTokenRef != "" || !slices.Equal(s.ArtifactHosts, []string{"cdn.example", "storage.example:8443"}) ||
		s.GitLabURL != "https://gitlab.example:8443" || !slices.Equal(s.SourceHosts, []string{"other.example"}) {
		t.Fatalf("artifact settings = %#v", s)
	}
	if removed, err := RemoveEffective(opts, "artifact_token_env"); err != nil || !removed {
		t.Fatalf("remove environment credential: %v, %v", removed, err)
	}
	got, err = SetEffective(opts, "artifact_token_ref", "gitlab/artifact-reader")
	if err != nil || got.Settings.ArtifactTokenRef != "gitlab/artifact-reader" {
		t.Fatalf("set keyring credential: %#v, %v", got.Settings, err)
	}
	data, err := os.ReadFile(opts.UserConfig)
	if err != nil || !strings.Contains(string(data), "artifact_hosts:\n") || !strings.Contains(string(data), "source_hosts:\n") {
		t.Fatalf("artifact hosts were not stored as a YAML sequence: %q, %v", data, err)
	}
	if got, err := SetEffective(opts, "artifact_source", "none"); err != nil || got.Settings.ArtifactSource != "none" {
		t.Fatalf("disable artifact source: %#v, %v", got.Settings, err)
	}
	for _, key := range []string{"artifact_url", "artifact_source", "artifact_token_ref", "artifact_hosts"} {
		if removed, err := RemoveEffective(opts, key); err != nil || !removed {
			t.Fatalf("remove %s: %v, %v", key, removed, err)
		}
	}
}

func TestArtifactSourceSettingOrigins(t *testing.T) {
	opts := testOptions(t)
	writeConfig(t, opts.UserConfig, "version: 1\nartifact_source: gitlab\nartifact_token_env: USER_TOKEN\nartifact_token_ref: gitlab/token\nartifact_hosts: [user.example]\n")
	lookup := opts.LookupEnv
	opts.LookupEnv = func(key string) (string, bool) {
		switch key {
		case "NOD_ARTIFACT_TOKEN_ENV":
			return "ENV_TOKEN", true
		case "NOD_ARTIFACT_HOSTS":
			return `["env.example"]`, true
		default:
			return lookup(key)
		}
	}
	opts.Overrides = map[string]string{"artifact-source": "none", "artifact-hosts": `["flag.example"]`}
	got, err := Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"artifact_source": "flag", "artifact_token_env": "env", "artifact_token_ref": "user", "artifact_hosts": "flag", "artifact_url": "default",
	} {
		if got.Sources[key] != want {
			t.Errorf("origin of %s = %q, want %q", key, got.Sources[key], want)
		}
	}
	if s := got.Settings; s.ArtifactSource != "none" || s.ArtifactTokenEnv != "ENV_TOKEN" ||
		s.ArtifactTokenRef != "gitlab/token" || !slices.Equal(s.ArtifactHosts, []string{"flag.example"}) {
		t.Fatalf("artifact settings = %#v", s)
	}
}

func TestArtifactSourceSettingsAreUserOnly(t *testing.T) {
	for _, setting := range []struct{ key, value string }{
		{"artifact_source", "none"},
		{"artifact_url", "https://gitlab.example"},
		{"artifact_token_env", "TOKEN"},
		{"artifact_token_ref", "gitlab/token"},
		{"artifact_hosts", "[cdn.example]"},
		{"gitlab.source_hosts", "[gitlab.example]"},
	} {
		t.Run(setting.key, func(t *testing.T) {
			opts := testOptions(t)
			for _, explicit := range []bool{false, true} {
				path := filepath.Join(opts.Dir, ".nod.yaml")
				if explicit {
					path = filepath.Join(opts.Dir, "alternate.yaml")
					opts.ProjectConfig, opts.ExplicitConfig = path, true
				}
				key := setting.key
				if key == "gitlab.source_hosts" {
					key = "gitlab:\n  source_hosts"
				}
				writeConfig(t, path, "version: 1\n"+key+": "+setting.value+"\n")
				_, err := Load(opts)
				if !IsInvalid(err) || !strings.Contains(err.Error(), "project configuration cannot set "+setting.key) {
					t.Fatalf("explicit project %v: %v", explicit, err)
				}
			}
		})
	}
}

func TestProjectConfigurationSelectsGitLabInstance(t *testing.T) {
	opts := testOptions(t)
	writeConfig(t, filepath.Join(opts.Dir, ".nod.yaml"), "version: 1\ngitlab:\n  url: https://GitLab.Example/\n")
	effective, err := Load(opts)
	if err != nil || effective.Settings.GitLabURL != "https://gitlab.example" || effective.Sources["gitlab.url"] != "project" {
		t.Fatalf("project gitlab.url: %+v sources=%v err=%v", effective.Settings.GitLabURL, effective.Sources["gitlab.url"], err)
	}
}

func TestArtifactSourceRejectsInvalidValues(t *testing.T) {
	opts := testOptions(t)
	for _, setting := range []struct{ key, value string }{
		{"artifact_source", "invalid"},
		{"artifact_url", "http://gitlab.example"},
		{"artifact_url", "https://user:password@gitlab.example"},
		{"artifact_url", "https://gitlab.example/path"},
		{"artifact_token_env", "literal-token"},
		{"artifact_token_ref", "invalid"},
		{"artifact_token_ref", "gitlab/access token"},
		{"artifact_hosts", `null`},
		{"artifact_hosts", `["https://cdn.example"]`},
		{"artifact_hosts", `[null]`},
		{"gitlab.url", "http://gitlab.example"},
		{"gitlab.url", "https://gitlab.example/group"},
		{"gitlab.source_hosts", `["https://gitlab.example"]`},
	} {
		if _, err := SetEffective(opts, setting.key, setting.value); !IsInvalid(err) || strings.Contains(err.Error(), setting.value) {
			t.Errorf("set %s=%q returned %v", setting.key, setting.value, err)
		}
	}
}
