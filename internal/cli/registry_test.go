package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func TestRegistryFlagsSupplyGitLabMetadata(t *testing.T) {
	root := t.TempDir()
	source := `job:
  script: printf '%s\n' "$CI_REGISTRY_IMAGE"
`
	if err := os.WriteFile(filepath.Join(root, ".gitlab-ci.yml"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"plan", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--registry", "registry:5000", "--registry-image", "demo/test"}
	code, out, stderr := logInvocation(t, root, args...)
	if code != 0 || stderr != "" || !strings.Contains(out, "CI_REGISTRY: registry:5000") ||
		!strings.Contains(out, "CI_REGISTRY_IMAGE: registry:5000/demo/test") {
		t.Fatalf("registry environment = %d %q %q", code, out, stderr)
	}
	code, out, stderr = logInvocation(t, root, "plan", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--registry-image", "demo/test")
	if code == 0 || !strings.Contains(out+stderr, "--registry requires") {
		t.Fatalf("registry input validation = %d %q %q", code, out, stderr)
	}
}

func TestRegistryCredentialsResolveOnlyForJobsAndAreRedacted(t *testing.T) {
	root := t.TempDir()
	source := `job:
  script:
    - 'test "$CI_REGISTRY_USER" = "$NODRA_REGISTRY_USER"'
    - 'test "$CI_REGISTRY_PASSWORD" = "$NODRA_REGISTRY_PASSWORD"'
    - 'test -n "$CI_REGISTRY_PASSWORD"'
    - 'printf "%s\n" "$CI_REGISTRY_USER" "$CI_REGISTRY_PASSWORD"'
`
	if err := os.WriteFile(filepath.Join(root, ".gitlab-ci.yml"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	flags := []string{"--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--registry", "registry:5000",
		"--registry-user-env", "NODRA_TEST_REGISTRY_USER", "--registry-password-env", "NODRA_TEST_REGISTRY_PASSWORD"}
	user, password := "private-registry-user", "private-registry-password"
	var reads int
	invoke := func(operation string, credentialsAvailable bool) (int, string, string) {
		var stdout, stderr bytes.Buffer
		args := append([]string{"--storage-root", filepath.Join(root, "state"), operation, "--format", "json"}, flags...)
		code := Execute(context.Background(), args, Options{
			Dir: root, UserConfig: filepath.Join(root, "settings.yml"), Stdout: &stdout, Stderr: &stderr,
			LookupEnv: func(name string) (string, bool) {
				switch name {
				case "NODRA_TEST_REGISTRY_USER":
					reads++
					return user, credentialsAvailable
				case "NODRA_TEST_REGISTRY_PASSWORD":
					reads++
					return password, credentialsAvailable
				default:
					return "", false
				}
			},
		})
		return code, stdout.String(), stderr.String()
	}
	code, out, stderr := invoke("plan", false)
	if code != 0 || stderr != "" || strings.Contains(out, "NODRA_TEST_REGISTRY_") {
		t.Fatalf("plan should require no registry credentials: %d %q %q", code, out, stderr)
	}
	if reads != 0 {
		t.Fatalf("plan read %d credential values", reads)
	}
	code, out, stderr = invoke("run", true)
	if code != 0 || reads != 2 || strings.Contains(out+stderr, user) || strings.Contains(out+stderr, password) {
		t.Fatalf("registry credentials run = %d %q %q", code, out, stderr)
	}
	var result struct {
		Data engine.RunResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil || len(result.Data.Jobs) != 1 || len(result.Data.Jobs[0].Attempts) != 1 {
		t.Fatalf("run output = %q, %v", out, err)
	}
	code, out, stderr = logInvocation(t, root, "log", "show", result.Data.Jobs[0].Attempts[0].ID)
	if code != 0 || strings.Contains(out+stderr, user) || strings.Contains(out+stderr, password) || strings.Count(out, "[REDACTED]") < 2 {
		t.Fatalf("registry credential log = %d %q %q", code, out, stderr)
	}
}
