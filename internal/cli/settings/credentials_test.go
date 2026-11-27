package settings

import (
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
