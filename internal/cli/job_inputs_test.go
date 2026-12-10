package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/spf13/cobra"
)

func TestParseJobInputsPreservesYAMLTypesAndRejectsDuplicates(t *testing.T) {
	command := &cobra.Command{}
	command.Flags().StringArray("job-input", nil, "")
	if err := command.ParseFlags([]string{
		"--job-input", "build/component/count=3",
		"--job-input", "build/component/enabled=false",
		"--job-input", `build/component/label="3"`,
		"--job-input", "build/component/list=[one, two]",
	}); err != nil {
		t.Fatal(err)
	}
	values, err := parseJobInputs(command)
	if err != nil || !reflect.DeepEqual(values["build/component"], map[string]any{
		"count": 3, "enabled": false, "label": "3", "list": []any{"one", "two"},
	}) {
		t.Fatalf("values=%#v error=%v", values, err)
	}
	for _, entries := range [][]string{
		{"job/value=one", "job/value=two"}, {"job=value"}, {"job/=value"}, {"/value=x"}, {"job/value=[invalid"},
	} {
		command := &cobra.Command{}
		command.Flags().StringArray("job-input", nil, "")
		for _, entry := range entries {
			if err := command.Flags().Set("job-input", entry); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := parseJobInputs(command); err == nil {
			t.Fatalf("accepted invalid flags %v", entries)
		}
	}
}

func TestGitLabJobInputCLIOverrideAndRetryConsistency(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	config := `job:
  inputs:
    message: {default: original}
  script: 'test "${{ job.inputs.message }}" = overridden'
publish:
  when: manual
  script: "true"
`
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	run := func(extra ...string) (int, engine.RunResult, string) {
		t.Helper()
		args := []string{"run", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--no-git-context", "--format", "json"}
		args = append(args, extra...)
		code, output, stderr := retryInvocation(t, dir, state, args...)
		if !onlyCommandPreviews(stderr) {
			t.Fatalf("stderr=%s", stderr)
		}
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
	code, first, output := run("--job-input", "job/message=overridden")
	if code != 0 || len(first.Jobs) != 2 || first.Jobs[0].Status != engine.StatusSuccess || first.Jobs[1].Status != engine.StatusManual {
		t.Fatalf("initial code=%d output=%s", code, output)
	}
	code, retry, output := run("--retry-from", first.ID, "--job-input", "job/message=overridden")
	if code != 0 || len(retry.Jobs) != 2 || retry.Jobs[0].Status != engine.StatusReused || retry.Jobs[1].Status != engine.StatusManual {
		t.Fatalf("retry code=%d output=%s", code, output)
	}
	code, _, output = run("--retry-from", first.ID, "--job-input", "job/message=changed")
	if code != 2 || !strings.Contains(output, "execution context changed") {
		t.Fatalf("changed overrides reused snapshot: code=%d output=%s", code, output)
	}
	var stdout, stderr bytes.Buffer
	code = Execute(context.Background(), []string{"validate", "--frontend", "gitlab", "--file", ".gitlab-ci.yml",
		"--job-input", "job/unknown=1", "--format", "json"}, Options{
		Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	if code == 0 || !strings.Contains(stdout.String(), "unknown job input") {
		t.Fatalf("unknown override code=%d output=%s stderr=%s", code, stdout.String(), stderr.String())
	}
}
