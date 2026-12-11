package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func TestGitLabOrderedInputFlagAndRetry(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	config := `spec:
  inputs:
    items: {type: array}
---
job:
  variables:
    VALUE: 'input: $[[ inputs.items ]]'
  script: "test \"$VALUE\" = 'input: [{\"z\"=>1, 2=>\"two\", \"a\"=>2}]'"
manual:
  when: manual
  script: "true"
`
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	run := func(extra ...string) (int, engine.RunResult, string) {
		t.Helper()
		args := []string{"run", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--no-git-context", "--format", "json", "--input", "items=[{z: 1, 2: two, a: 2}]"}
		args = append(args, extra...)
		code, output, _ := retryInvocation(t, dir, state, args...)
		var result engine.RunResult
		if code == 0 || code == 1 {
			data, err := json.Marshal(document(t, output, code)["data"])
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(data, &result); err != nil {
				t.Fatal(err)
			}
		}
		return code, result, output
	}
	code, first, output := run()
	if code != 0 || len(first.Jobs) != 2 || first.Jobs[0].Status != engine.StatusSuccess {
		t.Fatalf("run code=%d output=%s", code, output)
	}
	code, retry, output := run("--retry-from", first.ID)
	if code != 0 || len(retry.Jobs) != 2 || retry.Jobs[0].Status != engine.StatusReused {
		t.Fatalf("retry code=%d output=%s", code, output)
	}
	code, _, output = run("--retry-from", first.ID, "--input", "items=[{a: 2, z: 1}]")
	if code != 2 || !strings.Contains(output, "provided more than once") {
		t.Fatalf("duplicate input code=%d output=%s", code, output)
	}
}
