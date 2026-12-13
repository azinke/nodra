package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func configInvocation(t *testing.T, dir, user string, env map[string]string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), args, Options{
		Dir: dir, UserConfig: user, Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(name string) (string, bool) {
			if name == "SECRET_TOKEN" {
				t.Fatal("config command accessed a secret environment variable")
			}
			value, ok := env[name]
			return value, ok
		},
	})
	return code, stdout.String(), stderr.String()
}

func TestConfigCredentialMappingCommands(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(t.TempDir(), "config.yaml")
	mapping := `{"gitlab.example":{"gitlab":{"env":"SECRET_TOKEN"}},"registry.example":{"registry":{"username":{"env":"REGISTRY_USER"},"password":{"ref":"default/registry"}}}}`
	if code, output, stderr := configInvocation(t, dir, user, nil, "config", "set", "credentials", mapping); code != 0 {
		t.Fatalf("set credentials: code=%d %s %s", code, output, stderr)
	}
	for _, format := range []string{"text", "json"} {
		code, output, stderr := configInvocation(t, dir, user, nil, "config", "list", "--show-origin", "--format", format)
		if code != 0 || !strings.Contains(output, "SECRET_TOKEN") || !strings.Contains(output, "default/registry") {
			t.Fatalf("list credentials (%s): code=%d %s %s", format, code, output, stderr)
		}
		if format == "text" && (!strings.Contains(output, "credentials (origin: user)") || !strings.Contains(output, "registry.example.registry.username")) {
			t.Fatalf("text credential references or origin missing: %s", output)
		}
	}
	override := map[string]string{"NOD_CREDENTIALS": `{"other.example":{"gitlab":{"ref":"default/other"}}}`}
	if code, output, stderr := configInvocation(t, dir, user, override, "config", "list", "--format", "json"); code != 0 ||
		!strings.Contains(output, "other.example") || strings.Contains(output, "SECRET_TOKEN") {
		t.Fatalf("credential mapping replacement: code=%d %s %s", code, output, stderr)
	}
	if code, output, stderr := configInvocation(t, dir, user, nil, "config", "remove", "credentials"); code != 0 {
		t.Fatalf("remove credentials: code=%d %s %s", code, output, stderr)
	}
}

func TestConfigCredentialCommandsPreserveMappings(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "config.yaml")
	mapping := `{"gitlab.example":{"registry":{"username":{"env":"REGISTRY_USER"},"password":{"ref":"default/registry"}}},"other.example":{"gitlab":{"env":"OTHER_TOKEN"}}}`
	if code, output, stderr := configInvocation(t, dir, user, nil, "config", "set", "credentials", mapping); code != 0 {
		t.Fatalf("seed credentials: code=%d %s %s", code, output, stderr)
	}
	override := map[string]string{"NOD_CREDENTIALS": `{"override.example":{"gitlab":{"env":"OVERRIDE"}}}`}
	code, output, stderr := configInvocation(t, dir, user, override, "config", "credential", "set", "GitLab.Example", "--ref", "default/gitlab-api", "--format", "json")
	if code != 0 || document(t, output, code)["data"].(map[string]any)["effective"] != false {
		t.Fatalf("set credential: code=%d %s %s", code, output, stderr)
	}
	code, output, stderr = configInvocation(t, dir, user, nil, "config", "list", "--format", "json")
	if code != 0 || !strings.Contains(output, "default/gitlab-api") || !strings.Contains(output, "default/registry") || !strings.Contains(output, "OTHER_TOKEN") {
		t.Fatalf("other mappings were lost: code=%d %s %s", code, output, stderr)
	}
	for _, args := range [][]string{
		{"config", "credential", "set", "gitlab.example"},
		{"config", "credential", "set", "gitlab.example", "--ref", "invalid"},
		{"config", "credential", "set", "gitlab.example", "--ref", "default/token", "--env", "TOKEN"},
		{"config", "credential", "set", "gitlab.example", "--ref", "default/token", "--gitlab-env", "TOKEN"},
		{"config", "credential", "set", "gitlab.example", "--gitlab-ref", "default/token", "--env", "TOKEN"},
		{"config", "credential", "set", "gitlab.example", "--ref", "default/token", "--gitlab-ref", "default/other"},
		{"config", "credential", "set", "gitlab.example", "--env", "TOKEN", "--gitlab-env", "OTHER"},
		{"config", "set", "commands.config.credential.set.env", "TOKEN"},
	} {
		if code, output, stderr := configInvocation(t, dir, user, nil, args...); code != 2 {
			t.Fatalf("invalid input accepted: %v code=%d %s %s", args, code, output, stderr)
		}
	}
	code, output, stderr = configInvocation(t, dir, user, nil, "config", "credential", "set", "gitlab.example", "--env", "SECRET_TOKEN")
	if code != 0 {
		t.Fatalf("replace keyring reference with environment reference: code=%d %s %s", code, output, stderr)
	}
	code, output, stderr = configInvocation(t, dir, user, nil, "config", "list", "--format", "json")
	if code != 0 || !strings.Contains(output, "SECRET_TOKEN") || strings.Contains(output, "default/gitlab-api") {
		t.Fatalf("credential reference was not replaced: code=%d %s %s", code, output, stderr)
	}
	code, output, stderr = configInvocation(t, dir, user, nil, "config", "credential", "remove", "GITLAB.EXAMPLE", "--format", "json")
	if code != 0 || document(t, output, code)["data"].(map[string]any)["removed"] != true {
		t.Fatalf("remove credential: code=%d %s %s", code, output, stderr)
	}
	code, output, stderr = configInvocation(t, dir, user, nil, "config", "list", "--format", "json")
	if code != 0 || strings.Contains(output, "SECRET_TOKEN") || !strings.Contains(output, "default/registry") || !strings.Contains(output, "OTHER_TOKEN") {
		t.Fatalf("remove affected other mappings: code=%d %s %s", code, output, stderr)
	}
}

func TestConfigCredentialDeprecatedFlags(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "config.yaml")
	for _, args := range [][]string{
		{"--gitlab-ref", "default/token"},
		{"--gitlab-env", "SECRET_TOKEN"},
	} {
		command := append([]string{"config", "credential", "set", "gitlab.example"}, args...)
		code, output, stderr := configInvocation(t, dir, user, nil, command...)
		if code != 0 {
			t.Fatalf("deprecated flag %s: code=%d %s %s", args[0], code, output, stderr)
		}
		code, output, stderr = configInvocation(t, dir, user, nil, "config", "list", "--format", "json")
		if code != 0 || !strings.Contains(output, args[1]) {
			t.Fatalf("deprecated flag %s did not set reference: code=%d %s %s", args[0], code, output, stderr)
		}
	}
}

func TestConfigShowOriginsOptIn(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	if err := os.WriteFile(user, []byte("version: 1\nconcurrency: 3\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"json", "text"} {
		for _, origin := range []bool{false, true} {
			args := []string{"config", "list", "--format", format}
			if origin {
				args = append(args, "--show-origin")
			}
			code, output, stderr := configInvocation(t, dir, user, nil, args...)
			if code != 0 {
				t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr)
			}
			if format == "json" {
				data := document(t, output, code)["data"].(map[string]any)
				if _, exists := data["sources"]; exists != origin {
					t.Fatalf("unexpected origins: %s", output)
				}
				if data["settings"].(map[string]any)["concurrency"] != float64(3) {
					t.Fatalf("settings missing: %v", data)
				}
				if origin && data["sources"].(map[string]any)["concurrency"] != "user" {
					t.Fatalf("sources missing: %v", data)
				}
			} else {
				if json.Valid([]byte(output)) {
					t.Fatalf("text settings rendered as JSON: %s", output)
				}
				found := false
				for _, line := range strings.Split(strings.ToLower(output), "\n") {
					if strings.Contains(line, "concurrency") {
						found = true
						if !strings.Contains(line, "3") || strings.Contains(line, "user") != origin {
							t.Fatalf("incorrect setting or origin: %s", line)
						}
					}
				}
				if !found {
					t.Fatalf("concurrency missing: %s", output)
				}
			}
		}
	}
}

func TestConfigShowReportsSelectedFilesAndMergedEnvironmentOrigins(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	project := filepath.Join(dir, ".nod.yml")
	for path, content := range map[string]string{
		user:    "version: 1\nenvironment: {USER_ONLY: user, SHARED: user}\n",
		project: "version: 1\nenvironment_merge: true\nenvironment: {SHARED: project}\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	code, output, stderr := configInvocation(t, dir, user, nil, "config", "list", "--show-origin", "--format=json")
	if code != 0 || stderr != "" {
		t.Fatalf("show: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	data := document(t, output, code)["data"].(map[string]any)
	files := data["files"].(map[string]any)
	origins := data["environment_sources"].(map[string]any)
	if files["user"] != user || files["project"] != project || origins["USER_ONLY"] != "user" || origins["SHARED"] != "project" {
		t.Fatalf("incorrect origins: %v", data)
	}
}

func TestConfigShowReportsInvalidBackendOrigin(t *testing.T) {
	for _, source := range []string{"user", "project", "env"} {
		t.Run(source, func(t *testing.T) {
			dir := t.TempDir()
			user := filepath.Join(dir, "user.yaml")
			project := filepath.Join(dir, ".nod.yml")
			env := make(map[string]string)
			var path, wantOrigin string
			switch source {
			case "user":
				path, wantOrigin = user, "user configuration "+user
			case "project":
				path, wantOrigin = project, "project configuration "+project
			case "env":
				env["NOD_BACKEND"] = "oci"
				wantOrigin = "NOD_BACKEND"
			}
			if path != "" {
				if err := os.WriteFile(path, []byte("version: 1\nbackend: oci\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			code, output, stderr := configInvocation(t, dir, user, env, "config", "list")
			if code != 2 || output != "" || !strings.Contains(stderr, wantOrigin) ||
				!strings.Contains(stderr, "oci/NAME") || !strings.Contains(stderr, "nod runners list") {
				t.Fatalf("show: code=%d stdout=%s stderr=%s", code, output, stderr)
			}
		})
	}
}

func TestConfigRepairsInvalidTargetWithoutLoadingBrokenProject(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	project := filepath.Join(dir, ".nod.yaml")
	if err := os.WriteFile(project, []byte("version: [\n"), 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"NOD_CONCURRENCY": "invalid"}
	for _, change := range [][]string{{"set", "concurrency", "4"}, {"remove", "concurrency"}} {
		if err := os.WriteFile(user, []byte("version: 1\nconcurrency: [invalid]\nquiet: true\n"), 0600); err != nil {
			t.Fatal(err)
		}
		args := append([]string{"config", "--user", "--format=json"}, change...)
		code, output, stderr := configInvocation(t, dir, user, env, args...)
		if code != 0 || stderr != "" {
			t.Fatalf("repair %v: code=%d stdout=%s stderr=%s", args, code, output, stderr)
		}
		code, output, stderr = configInvocation(t, dir, user, env, "config", "list", "--user", "--format=json")
		if code != 0 || stderr != "" {
			t.Fatalf("show repaired user settings: code=%d stdout=%s stderr=%s", code, output, stderr)
		}
		data := document(t, output, code)["data"].(map[string]any)
		got := data["settings"].(map[string]any)
		want := float64(0)
		if change[0] == "set" {
			want = 4
		}
		if got["concurrency"] != want || got["quiet"] != true || data["user_only"] != true {
			t.Fatalf("repair discarded settings or scope: %v", data)
		}
	}
}

func TestConfigSetPrecedenceAndSensitiveMaps(t *testing.T) {
	for _, test := range []struct {
		name, project, key, value string
		env                       map[string]string
		flags                     []string
		effective                 bool
		effectiveValue            any
	}{
		{"user scalar", "", "concurrency", "4", nil, nil, true, nil},
		{"project scalar", "concurrency: 7\n", "concurrency", "4", nil, nil, false, float64(7)},
		{"equal value still shadowed", "concurrency: 4\n", "concurrency", "4", nil, nil, false, float64(4)},
		{"environment false", "", "offline", "true", map[string]string{"NOD_OFFLINE": "false"}, nil, false, false},
		{"environment zero", "", "concurrency", "4", map[string]string{"NOD_CONCURRENCY": "0"}, nil, false, float64(0)},
		{"flag path alias", "", "storage_root", "other", nil, []string{"--storage-root", "selected"}, false, "PATH"},
		{"hyphenated scalar", "", "non-interactive", "true", nil, []string{"--non-interactive=false"}, false, false},
		{"entry shadowed", "environment: {EXISTING: TOP-SECRET}\n", "environment.NEW", "literal", nil, nil, false, nil},
		{"whole map shadowed", "environment: {EXISTING: TOP-SECRET}\n", "environment", `{"NEW":"literal"}`, nil, nil, false, nil},
		{"entry user", "", "environment.NEW", "literal", nil, nil, true, nil},
		{"secret map alias", "", "secret-env.scope/secret", "SECRET_TOKEN", nil, nil, true, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			user := filepath.Join(dir, "user.yaml")
			if test.project != "" {
				if err := os.WriteFile(filepath.Join(dir, ".nod.yaml"), []byte("version: 1\n"+test.project), 0600); err != nil {
					t.Fatal(err)
				}
			}
			args := append([]string{"config", "set", test.key, test.value, "--format", "json"}, test.flags...)
			code, output, stderr := configInvocation(t, dir, user, test.env, args...)
			if code != 0 {
				t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr)
			}
			data := document(t, output, code)["data"].(map[string]any)
			if data["key"] != test.key || data["value"] != test.value || data["updated"] != "user" || data["effective"] != test.effective {
				t.Fatalf("unexpected result: %v", data)
			}
			want := test.effectiveValue
			if want == "PATH" {
				want = filepath.Join(dir, "selected")
			}
			value, exists := data["effective_value"]
			if exists != (want != nil) || value != want {
				t.Fatalf("effective value=%v exists=%v want=%v", value, exists, want)
			}
			if strings.Contains(output, `"sources"`) || strings.Contains(output, "TOP-SECRET") {
				t.Fatalf("unexpected origin or sensitive map value: %s", output)
			}
			if _, err := os.Stat(user); err != nil {
				t.Fatalf("user config not persisted: %v", err)
			}
		})
	}
}

func TestConfigSetTextReportsShadowedValue(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	if err := os.WriteFile(filepath.Join(dir, ".nod.yaml"), []byte("version: 1\nconcurrency: 7\n"), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := configInvocation(t, dir, user, nil, "config", "set", "concurrency", "4")
	text := strings.ToLower(output)
	if code != 0 || json.Valid([]byte(output)) || !strings.Contains(text, "effective") ||
		!strings.Contains(text, "false") || !strings.Contains(text, "7") ||
		!strings.Contains(text, "4") || !strings.Contains(text, "concurrency") {
		t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr)
	}
}

func TestConfigSetWorkspaceUsesNewProject(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	newWorkspace := filepath.Join(dir, "new")
	if err := os.Mkdir(newWorkspace, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newWorkspace, ".nod.yaml"), []byte("version: 1\nworkspace: from-project\n"), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := configInvocation(t, dir, user, nil, "config", "set", "workspace", "new", "--format", "json")
	if code != 0 {
		t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr)
	}
	data := document(t, output, code)["data"].(map[string]any)
	if data["effective"] != false || data["effective_value"] != filepath.Join(newWorkspace, "from-project") {
		t.Fatalf("new workspace project not reflected: %v", data)
	}
}

func TestConfigSetUserAndProjectPathOverlap(t *testing.T) {
	for _, mode := range []string{"same", "project-link", "user-link", "link-chain", "hardlink", "hardlink-other", "case-alias"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			user := filepath.Join(dir, "user.yaml")
			project := user
			target := filepath.Join(dir, "target.yaml")
			if mode == "user-link" || mode == "link-chain" {
				if err := os.WriteFile(target, []byte("version: 1\nconcurrency: 3\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, user); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
				if mode == "user-link" {
					project = target
				}
			} else if err := os.WriteFile(user, []byte("version: 1\nconcurrency: 3\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if mode == "project-link" || mode == "link-chain" {
				project = filepath.Join(dir, "project.yaml")
				if err := os.Symlink(user, project); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			}
			if mode == "hardlink" || mode == "hardlink-other" {
				name := "USER.YAML"
				if mode == "hardlink-other" {
					name = "linked.yaml"
				}
				project = filepath.Join(dir, name)
				if err := os.Link(user, project); err != nil {
					t.Skipf("distinct case-variant hard link unavailable: %v", err)
				}
			}
			if mode == "case-alias" {
				project = filepath.Join(dir, "USER.YAML")
				userInfo, userErr := os.Stat(user)
				projectInfo, projectErr := os.Stat(project)
				if userErr != nil || projectErr != nil || !os.SameFile(userInfo, projectInfo) {
					t.Skip("filesystem is case-sensitive")
				}
			}
			code, output, stderr := configInvocation(t, dir, user, nil,
				"config", "set", "concurrency", "4", "--config", project, "--format", "json")
			if code != 0 {
				t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr)
			}
			data := document(t, output, code)["data"].(map[string]any)
			want := float64(4)
			if mode == "user-link" || mode == "hardlink" || mode == "hardlink-other" {
				want = 3
			}
			if data["effective"] != false || data["effective_value"] != want {
				t.Fatalf("effective project settings do not match replacement: %v", data)
			}
			if mode == "case-alias" {
				before, err := os.ReadFile(user)
				if err != nil {
					t.Fatal(err)
				}
				code, output, stderr = configInvocation(t, dir, user, nil,
					"config", "set", "secret_provider", "env", "--config", project, "--format", "json")
				after, readErr := os.ReadFile(user)
				if code != 2 || readErr != nil || !bytes.Equal(before, after) {
					t.Fatalf("invalid project candidate: code=%d output=%s stderr=%s read=%v", code, output, stderr, readErr)
				}
			}
		})
	}
}

func TestConfigSetCandidateFailureDoesNotPublish(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	original := "version: 1\nformat: json\n"
	if err := os.WriteFile(user, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "bad"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad", ".nod.yaml"), []byte("invalid: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := configInvocation(t, dir, user, nil, "config", "set", "workspace", "bad")
	if code != 2 {
		t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr)
	}
	doc := document(t, output, code)
	if doc["data"] != nil || doc["error"] == nil {
		t.Fatalf("failure looks successful: %v", doc)
	}
	file, err := os.Open(user)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	got, err := io.ReadAll(file)
	if err != nil || string(got) != original {
		t.Fatalf("failure changed config: %q, %v", got, err)
	}
}

func TestConfigSetReportsResolutionFailureWithoutPublishing(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	original := "version: 1\n"
	if err := os.WriteFile(user, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	lookups := 0
	code := Execute(context.Background(), []string{"config", "set", "offline", "true", "--format", "json"}, Options{
		Dir: dir, UserConfig: user, Stdout: &stdout, Stderr: io.Discard,
		LookupEnv: func(name string) (string, bool) {
			if name == "NOD_CONCURRENCY" {
				lookups++
				if lookups > 1 {
					return "invalid", true
				}
			}
			return "", false
		},
	})
	if code != 2 {
		t.Fatalf("code=%d output=%s", code, stdout.String())
	}
	doc := document(t, stdout.String(), code)
	if doc["data"] != nil || doc["error"] == nil {
		t.Fatalf("resolution failure looks successful: %v", doc)
	}
	got, err := os.ReadFile(user)
	if err != nil || string(got) != original {
		t.Fatalf("failure changed config: %q, %v", got, err)
	}
}

func TestConfigSetRejectsShowOrigin(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	code, output, _ := configInvocation(t, dir, user, nil,
		"config", "set", "offline", "true", "--show-origin", "--format", "json")
	if code != 2 || strings.Contains(output, `"sources"`) {
		t.Fatalf("code=%d output=%s", code, output)
	}
	if _, err := os.Stat(user); !os.IsNotExist(err) {
		t.Fatalf("rejected flag changed user config: %v", err)
	}
}

func TestCommandDefaultsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	invoke := func(args ...string) map[string]any {
		t.Helper()
		args = append(args, "--format=json", "--storage-root="+filepath.Join(dir, "state"))
		code, output, stderr := configInvocation(t, dir, user, nil, args...)
		if code != 0 {
			t.Fatalf("%v: code=%d output=%s stderr=%s", args, code, output, stderr)
		}
		return document(t, output, code)["data"].(map[string]any)
	}
	for key, value := range map[string]string{
		"commands.storage.prune.dry_run":   "true",
		"commands.storage.prune.kind":      `["log","run"]`,
		"commands.config.list.show-origin": "true",
		"commands.run.watch-interval":      "1s",
		"commands.runs.trends.limit":       "2",
		"commands.secret.list.scope":       "deploy",
	} {
		if result := invoke("config", "set", key, value); result["effective"] != true {
			t.Fatalf("setting %s: %v", key, result)
		}
	}
	if got := invoke("storage", "prune")["dry_run"]; got != true {
		t.Fatalf("saved dry-run = %v", got)
	}
	if got := invoke("storage", "prune", "--dry-run=false")["dry_run"]; got != false {
		t.Fatalf("explicit dry-run = %v", got)
	}
	if got := invoke("secret", "ls")["scope"]; got != "deploy" {
		t.Fatalf("saved scope through alias = %v", got)
	}
	shown := invoke("config", "show")
	defaults := shown["settings"].(map[string]any)["commands"].(map[string]any)
	if defaults["run.watch-interval"] != "1s" || defaults["runs.trends.limit"] != float64(2) ||
		shown["sources"].(map[string]any)["commands.storage.prune.dry-run"] != "user" {
		t.Fatalf("unexpected saved defaults: %v", shown)
	}
	if _, showOrigin := invoke("config", "ls", "--show-origin=false")["sources"]; showOrigin {
		t.Fatal("explicit false did not override saved --show-origin")
	}
	if got := invoke("config", "rm", "commands.storage.prune.dry-run")["removed"]; got != true {
		t.Fatalf("remove = %v", got)
	}
	if got := invoke("storage", "prune")["dry_run"]; got != false {
		t.Fatalf("dry-run after removal = %v", got)
	}
}

func TestCommandDefaultsReplaceRepeatableOptions(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	command := testCommand(t, "success")
	workflow := fmt.Sprintf(`{"version":1,"jobs":[{"id":"test-one","command":%s},{"id":"lint","command":%s}]}`, command, command)
	if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), []byte(workflow), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := configInvocation(t, dir, user, nil,
		"config", "set", "commands.plan.job-regex", `["^(test-one|[a,b])$","^test-"]`)
	if code != 0 {
		t.Fatalf("set: code=%d output=%s stderr=%s", code, output, stderr)
	}
	for _, test := range []struct {
		flags []string
		job   string
	}{
		{job: "test-one"},
		{flags: []string{"--job-regex=^lint$"}, job: "lint"},
	} {
		args := append([]string{"plan", "--format=json"}, test.flags...)
		code, output, stderr := configInvocation(t, dir, user, nil, args...)
		if code != 0 {
			t.Fatalf("%v: code=%d output=%s stderr=%s", args, code, output, stderr)
		}
		data := document(t, output, code)["data"].(map[string]any)
		jobs := data["jobs"].([]any)
		if len(jobs) != 1 || jobs[0].(map[string]any)["job"].(map[string]any)["id"] != test.job {
			t.Fatalf("%v: expected only %q, got %v", args, test.job, jobs)
		}
	}
}

func TestCommandDefaultsRejectInvalidSettings(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	for _, test := range []struct{ key, value string }{
		{"commands.storage.prune.dry-run", "maybe"},
		{"commands.plan.job-pattern", `["build",null]`},
		{"commands.run.watch-interval", "eventually"},
		{"commands.run.watch-interval", "1ms"},
		{"commands.storage.prune.older-than", "eventually"},
		{"commands.run.does-not-exist", "true"},
		{"commands.storage.prune.yes", "true"},
	} {
		code, out, stderr := configInvocation(t, dir, user, nil, "config", "set", test.key, test.value)
		if code != 2 || !strings.Contains(stderr, test.key) {
			t.Fatalf("%s: code=%d output=%s stderr=%s", test.key, code, out, stderr)
		}
	}
	if _, err := os.Stat(user); !os.IsNotExist(err) {
		t.Fatalf("invalid values changed user config: %v", err)
	}
	project := filepath.Join(dir, ".nod.yaml")
	if err := os.WriteFile(project, []byte("version: 1\ncommands: {run: {security-opt: [label=disable]}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := configInvocation(t, dir, user, nil, "config", "list")
	if code != 2 || !strings.Contains(stderr, "project configuration cannot set commands") {
		t.Fatalf("project config: code=%d output=%s stderr=%s", code, output, stderr)
	}
}

func TestConfigRemoveAndAlias(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	if err := os.WriteFile(user, []byte("version: 1\nconcurrency: 4\nenvironment: {MODE: development}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".nod.yaml"), []byte("version: 1\nconcurrency: 7\n"), 0600); err != nil {
		t.Fatal(err)
	}

	code, output, stderr := configInvocation(t, dir, user, nil, "config", "rm", "concurrency", "--format", "json")
	if code != 0 {
		t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr)
	}
	doc := document(t, output, code)
	if doc["command"] != "nod config remove" ||
		doc["data"].(map[string]any)["removed"] != true {
		t.Fatalf("unexpected remove result: %v", doc)
	}
	config, err := os.ReadFile(user)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(config), "concurrency:") || !strings.Contains(string(config), "environment:") {
		t.Fatalf("incorrect user config after scalar removal: %s", config)
	}
	code, output, stderr = configInvocation(t, dir, user, nil, "config", "list", "--format", "json")
	if code != 0 {
		t.Fatalf("show after removal: code=%d output=%s stderr=%s", code, output, stderr)
	}
	settings := document(t, output, code)["data"].(map[string]any)["settings"].(map[string]any)
	if settings["concurrency"] != float64(7) {
		t.Fatalf("project setting did not become effective: %v", settings)
	}

	code, output, stderr = configInvocation(t, dir, user, nil, "config", "remove", "environment.MODE", "--format", "json")
	if code != 0 {
		t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr)
	}
	doc = document(t, output, code)
	if doc["data"].(map[string]any)["removed"] != true {
		t.Fatalf("map entry was not removed: %v", doc)
	}
	config, err = os.ReadFile(user)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(config), "environment:") {
		t.Fatalf("empty map was not removed: %s", config)
	}

	code, output, stderr = configInvocation(t, dir, user, nil, "config", "rm", "concurrency", "--format", "json")
	if code != 0 {
		t.Fatalf("absent setting: code=%d output=%s stderr=%s", code, output, stderr)
	}
	doc = document(t, output, code)
	if doc["data"].(map[string]any)["removed"] != false {
		t.Fatalf("absent setting reported removed: %v", doc)
	}
}
