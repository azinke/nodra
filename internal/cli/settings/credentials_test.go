package settings

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCredentialMappingPersistenceAndIsolation(t *testing.T) {
	opts := testOptions(t)
	lookup := opts.LookupEnv
	opts.LookupEnv = func(name string) (string, bool) {
		if name == "GITLAB_TOKEN" || name == "REGISTRY_USER" {
			t.Fatal("settings loading resolved a credential")
		}
		return lookup(name)
	}
	value := `{"GitLab.Example:8443":{"gitlab":{"env":"GITLAB_TOKEN"}},"registry.example":{"registry":{"username":{"env":"REGISTRY_USER"},"password":{"ref":"default/gitlab-token"}}}}`
	got, err := SetEffective(opts, "credentials", value)
	if err != nil {
		t.Fatal(err)
	}
	if got.Settings.Credentials["gitlab.example:8443"].GitLab.Env != "GITLAB_TOKEN" ||
		got.Settings.Credentials["registry.example"].Registry.Password.Ref != "default/gitlab-token" {
		t.Fatalf("unexpected credentials: %#v", got.Settings.Credentials)
	}
	loaded, err := Load(opts)
	if err != nil || loaded.Settings.Credentials["registry.example"].Registry.Username.Env != "REGISTRY_USER" {
		t.Fatalf("credential round trip failed: %v", err)
	}
	if effective, _, present := loaded.UserSettingResult("credentials"); !effective || !present {
		t.Fatal("credentials did not report a user origin")
	}
	data, err := os.ReadFile(opts.UserConfig)
	if err != nil || !strings.Contains(string(data), "credentials:\n") || !strings.Contains(string(data), "password:\n") {
		t.Fatalf("credentials were not stored as YAML mappings: %q, %v", data, err)
	}
	project := filepath.Join(opts.Dir, ".nod.yaml")
	writeConfig(t, project, "version: 1\ncredentials: {}\n")
	if _, err := Load(opts); !IsInvalid(err) || !strings.Contains(err.Error(), "project configuration cannot set credentials") {
		t.Fatalf("project credentials were accepted: %v", err)
	}
}

func TestCredentialMappingsRejectAmbiguousAndLiteralValues(t *testing.T) {
	for _, value := range []string{
		`null`,
		`{"gitlab.example":{"gitlab":{"token":"literal-secret"}}}`,
		`{"gitlab.example":{"gitlab":{"env":"BAD-NAME"}}}`,
		`{"gitlab.example":{"gitlab":{"ref":"invalid"}}}`,
		`{"gitlab.example":{"gitlab":{"env":"TOKEN","ref":"default/token"}}}`,
		`{"gitlab.example":{"registry":{"password":{"env":"TOKEN"}}}}`,
		`{"gitlab.example":{}}`,
		`{"*.example":{"gitlab":{"env":"TOKEN"}}}`,
		`{"https://gitlab.example":{"gitlab":{"env":"TOKEN"}}}`,
		`{"user:password@gitlab.example":{"gitlab":{"env":"TOKEN"}}}`,
		`{"gitlab.example:":{"gitlab":{"env":"TOKEN"}}}`,
		`{"gitlab.example":{"gitlab":{"env":"TOKEN"}},"GitLab.Example":{"gitlab":{"env":"OTHER"}}}`,
		`{"gitlab.example":{"gitlab":{"env":"TOKEN"}},"gitlab.example":{"gitlab":{"env":"OTHER"}}}`,
	} {
		var s Settings
		if err := assignCredentials(&s, value); !IsInvalid(err) || strings.Contains(err.Error(), value) || strings.Contains(err.Error(), "literal-secret") {
			t.Errorf("invalid credentials returned %v for %s", err, value)
		}
	}
	opts := testOptions(t)
	for _, body := range []string{
		"credentials:\n  gitlab.example:\n    gitlab: {env: TOKEN, env: OTHER}\n",
		"credentials:\n  gitlab.example:\n    gitlab: {env: 123}\n",
		"credentials:\n  gitlab.example:\n    gitlab: &source {env: TOKEN}\n  other.example:\n    gitlab: *source\n",
	} {
		writeConfig(t, opts.UserConfig, "version: 1\n"+body)
		if _, err := Load(opts); !IsInvalid(err) {
			t.Errorf("invalid YAML credential mapping was accepted: %v", err)
		}
	}
}

func TestUpdateGitLabCredentialPreservesBindingsAndOverrides(t *testing.T) {
	opts := testOptions(t)
	writeConfig(t, opts.UserConfig, `version: 1
credentials:
  GitLab.Example:8443:
    gitlab: {env: OLD_TOKEN}
    registry:
      username: {env: REGISTRY_USER}
      password: {ref: default/password}
  other.example:
    gitlab: {env: OTHER_TOKEN}
`)
	opts.Overrides = map[string]string{"credentials": `{"override.example":{"gitlab":{"env":"OVERRIDE"}}}`}
	removed, effective, err := UpdateGitLabCredential(opts, "GITLAB.EXAMPLE:8443", &CredentialSource{Ref: "default/new-token"})
	if err != nil || removed || effective.Sources["credentials"] != "flag" || effective.Settings.Credentials["override.example"].GitLab == nil {
		t.Fatalf("set = %t, %#v, %v", removed, effective.Settings.Credentials, err)
	}
	opts.Overrides = nil
	loaded, err := Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	host := loaded.Settings.Credentials["gitlab.example:8443"]
	if host.GitLab == nil || host.GitLab.Ref != "default/new-token" || host.Registry == nil ||
		host.Registry.Password.Ref != "default/password" || loaded.Settings.Credentials["other.example"].GitLab.Env != "OTHER_TOKEN" {
		t.Fatalf("set lost bindings: %#v", loaded.Settings.Credentials)
	}
	removed, effective, err = UpdateGitLabCredential(opts, "GitLab.Example:8443", nil)
	if err != nil || !removed || effective.Sources["credentials"] != "user" ||
		effective.Settings.Credentials["gitlab.example:8443"].GitLab != nil ||
		effective.Settings.Credentials["gitlab.example:8443"].Registry == nil ||
		effective.Settings.Credentials["other.example"].GitLab == nil {
		t.Fatalf("remove = %t, %#v, %v", removed, effective.Settings.Credentials, err)
	}
	removed, _, err = UpdateGitLabCredential(opts, "other.EXAMPLE", nil)
	if err != nil || !removed {
		t.Fatalf("remove other = %t, %v", removed, err)
	}
	loaded, err = Load(opts)
	if err != nil || len(loaded.Settings.Credentials) != 1 || loaded.Settings.Credentials["gitlab.example:8443"].Registry == nil {
		t.Fatalf("unexpected persisted credentials: %#v, %v", loaded.Settings.Credentials, err)
	}
}

func TestUpdateGitLabCredentialValidationAndNoop(t *testing.T) {
	opts := testOptions(t)
	for _, host := range []string{"", "*.example", "https://example.com", "example.com:", "user@example.com", " bad.example"} {
		for _, source := range []*CredentialSource{nil, {Env: "TOKEN"}} {
			if _, _, err := UpdateGitLabCredential(opts, host, source); !IsInvalid(err) {
				t.Errorf("host %q accepted: %v", host, err)
			}
		}
	}
	for _, source := range []CredentialSource{{}, {Env: "BAD-NAME"}, {Ref: "bad"}, {Env: "TOKEN", Ref: "default/token"}} {
		if _, _, err := UpdateGitLabCredential(opts, "example.com", &source); !IsInvalid(err) {
			t.Errorf("source %#v accepted: %v", source, err)
		}
	}
	removed, effective, err := UpdateGitLabCredential(opts, "example.com", nil)
	if err != nil || removed || effective.Settings.Version != 1 {
		t.Fatalf("missing config removal = %t, %#v, %v", removed, effective, err)
	}
	if _, err := os.Stat(filepath.Dir(opts.UserConfig)); !os.IsNotExist(err) {
		t.Fatalf("no-op created config directory: %v", err)
	}
	original := "version: 1\ncredentials:\n  Example.com:\n    registry:\n      username: {env: USERNAME}\n      password: {env: PASSWORD}\n"
	writeConfig(t, opts.UserConfig, original)
	removed, _, err = UpdateGitLabCredential(opts, "EXAMPLE.COM", nil)
	if err != nil || removed {
		t.Fatalf("registry-only removal = %t, %v", removed, err)
	}
	data, err := os.ReadFile(opts.UserConfig)
	if err != nil || string(data) != original {
		t.Fatalf("no-op changed config: %q, %v", data, err)
	}
	opts.Overrides = map[string]string{"credentials": `{"bad":{"gitlab":{"env":"BAD-NAME"}}}`}
	if _, _, err := UpdateGitLabCredential(opts, "example.com", &CredentialSource{Env: "TOKEN"}); !IsInvalid(err) {
		t.Fatalf("invalid effective override accepted: %v", err)
	}
	data, err = os.ReadFile(opts.UserConfig)
	if err != nil || string(data) != original {
		t.Fatalf("failed update changed config: %q, %v", data, err)
	}
}

func TestUpdateGitLabCredentialConcurrent(t *testing.T) {
	opts := testOptions(t)
	const count = 12
	results := make(chan error, count)
	for i := 0; i < count; i++ {
		go func(i int) {
			host := fmt.Sprintf("host%d.example", i)
			_, result, err := UpdateGitLabCredential(opts, host, &CredentialSource{Env: "TOKEN"})
			if err == nil && result.Settings.Credentials[host].GitLab == nil {
				err = fmt.Errorf("snapshot missing %s", host)
			}
			results <- err
		}(i)
	}
	for i := 0; i < count; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	loaded, err := Load(opts)
	if err != nil || len(loaded.Settings.Credentials) != count {
		t.Fatalf("concurrent updates lost bindings: %#v, %v", loaded.Settings.Credentials, err)
	}
}

func TestUpdateGitLabCredentialRemoveLastBindingWithEnvironmentOverride(t *testing.T) {
	opts := testOptions(t)
	writeConfig(t, opts.UserConfig, "version: 1\ncredentials:\n  Example.com:\n    gitlab: {env: TOKEN}\n")
	opts.LookupEnv = environment(map[string]string{
		"NOD_CREDENTIALS": `{"env.example":{"gitlab":{"env":"ENV_TOKEN"}}}`,
	})
	removed, effective, err := UpdateGitLabCredential(opts, "EXAMPLE.COM", nil)
	if err != nil || !removed || effective.Sources["credentials"] != "env" || effective.Settings.Credentials["env.example"].GitLab == nil {
		t.Fatalf("remove with override = %t, %#v, %v", removed, effective.Settings.Credentials, err)
	}
	values, _, err := readConfig(opts.UserConfig, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := values["credentials"]; ok {
		t.Fatal("empty credentials mapping was not removed")
	}
}
