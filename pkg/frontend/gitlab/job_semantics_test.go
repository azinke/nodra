package gitlab

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestFlattenNestedStringList(t *testing.T) {
	tests := []struct {
		name    string
		value   any
		want    []string
		wantErr bool
	}{
		{
			name:  "mixed nested arrays preserve command order",
			value: []any{"one", []any{"two", []any{"three"}}, "four"},
			want:  []string{"one", "two", "three", "four"},
		},
		{
			name:  "array levels include the outer array",
			value: nestedArray("last", maxNestedScriptDepth),
			want:  []string{"last"},
		},
		{
			name:    "rejects nesting past ten levels",
			value:   nestedArray("too deep", maxNestedScriptDepth+1),
			wantErr: true,
		},
		{
			name:    "rejects non-string leaves",
			value:   []any{"ok", []any{42}},
			wantErr: true,
		},
		{
			name:  "accepts the scalar compatibility form",
			value: "single command",
			want:  []string{"single command"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := flattenNestedStringList(test.value, "script", maxNestedScriptDepth)
			if (err != nil) != test.wantErr {
				t.Fatalf("error = %v, wantErr %t", err, test.wantErr)
			}
			if !test.wantErr && !reflect.DeepEqual(got, test.want) {
				t.Fatalf("flattened commands = %#v, want %#v", got, test.want)
			}
		})
	}
}

func TestFlattenNestedStringListBoundsTraversal(t *testing.T) {
	tooMany := make([]any, maxNestedScriptItems)
	for index := range tooMany {
		tooMany[index] = "echo"
	}
	if _, err := flattenNestedStringList(tooMany, "script", maxNestedScriptDepth); err == nil {
		t.Fatal("accepted a list exceeding the traversal bound")
	}
}

func TestFlattenRulesBounds(t *testing.T) {
	rule := map[string]any{"when": "always"}
	atLimit := nestedArray(rule, maxNestedScriptDepth).([]any)
	if got, err := flattenRules(atLimit); err != nil || len(got) != 1 {
		t.Fatalf("rules at depth limit = %#v, error %v", got, err)
	}
	tooDeep := nestedArray(rule, maxNestedScriptDepth+1).([]any)
	if _, err := flattenRules(tooDeep); err == nil {
		t.Fatal("accepted rules exceeding nesting limit")
	}
	atCount := make([]any, maxNestedScriptItems)
	if _, err := flattenRules(atCount); err != nil {
		t.Fatalf("rules at value limit: %v", err)
	}
	if _, err := flattenRules(append(atCount, rule)); err == nil {
		t.Fatal("accepted rules exceeding value limit")
	}
}

func TestLowerCommandFlattensAllScriptSections(t *testing.T) {
	command, err := lowerCommand(
		map[string]any{
			"script":        []any{"main one", []any{"main two"}},
			"before_script": []any{"before one", []any{"before two"}},
			"after_script":  []any{"after one", []any{"after two"}},
		},
		nil,
		"sh",
	)
	if err != nil {
		t.Fatal(err)
	}

	args := strings.Join(command.Args, " ")
	for _, sequence := range []string{
		"before one\nbefore two\nmain one\nmain two",
		"after one\nafter two",
	} {
		if !strings.Contains(args, sequence) {
			t.Errorf("shell arguments do not contain %q: %#v", sequence, command.Args)
		}
	}
}

func TestLowerCommandExposesJobStatusToAfterScript(t *testing.T) {
	for script, want := range map[string]string{"true": "success", "false": "failed"} {
		command, err := lowerCommand(map[string]any{
			"script":       script,
			"after_script": `printf %s "$CI_JOB_STATUS" > "$OUT"`,
		}, nil, "sh")
		if err != nil {
			t.Fatal(err)
		}
		out := t.TempDir() + "/status"
		run := exec.Command(command.Path, command.Args...)
		run.Env = append(os.Environ(), "OUT="+out)
		_ = run.Run()
		if got, err := os.ReadFile(out); err != nil || string(got) != want {
			t.Errorf("script %q: CI_JOB_STATUS = %q, %v; want %q", script, got, err, want)
		}
	}
}

func TestLowerCommandPreservesMainExitCode(t *testing.T) {
	for _, shell := range []string{"sh", "bash"} {
		if _, err := exec.LookPath(shell); err != nil {
			t.Skipf("%s is unavailable", shell)
		}
		for _, wrapped := range []bool{false, true} {
			for _, test := range []struct {
				name   string
				before string
				script string
				after  string
				code   int
				output string
			}{
				{"success", "", "exit 0", "", 0, ""},
				{"failure", "", "exit 17", "", 17, ""},
				{"timeout-like code", "", "exit 124", "", 124, ""},
				{"runtime-like code", "", "exit 125", "", 125, ""},
				{"maximum code", "", "exit 255", "", 255, ""},
				{"successful cleanup", "", "exit 17", `printf '%s\n' "$CI_JOB_STATUS"; exit 0`, 17, "failed\n"},
				{"failed cleanup after success", "", "exit 0", `printf '%s\n' "$CI_JOB_STATUS"; exit 23`, 0, "success\n"},
				{"failed cleanup after failure", "", "exit 17", `printf '%s\n' "$CI_JOB_STATUS"; exit 23`, 17, "failed\n"},
				{"before failure", "exit 19", "echo must-not-run", `printf '%s\n' "$CI_JOB_STATUS"`, 19, "failed\n"},
				{"errexit", "", "false\necho must-not-run", `printf '%s\n' "$CI_JOB_STATUS"`, 1, "failed\n"},
				{"previous status", "", "set +e\nsh -c 'exit 42'\nexit $?", "exit 23", 42, ""},
			} {
				t.Run(fmt.Sprintf("%s/wrapped=%t/%s", shell, wrapped, test.name), func(t *testing.T) {
					raw := map[string]any{"script": test.script}
					if test.before != "" {
						raw["before_script"] = test.before
					}
					if test.after != "" {
						raw["after_script"] = test.after
					}
					command, err := lowerCommand(raw, nil, shell)
					if err != nil {
						t.Fatal(err)
					}
					args := command.Args
					if wrapped {
						body := args[len(args)-1]
						body = ": | eval " + shellQuote(body) + "\n"
						if args[0] == "-e" {
							body = "set -e\n" + body
						}
						args = []string{"-c", body}
					}
					output, err := runLoweredCommand(command.Path, args...)
					code := 0
					if err != nil {
						var exitErr *exec.ExitError
						if !errors.As(err, &exitErr) {
							t.Fatal(err)
						}
						code = exitErr.ExitCode()
					}
					if code != test.code || string(output) != test.output {
						t.Fatalf("exit=%d output=%q; want exit=%d output=%q", code, output, test.code, test.output)
					}
				})
			}
		}
	}
}

func TestLowerCommandPreservesScriptExecution(t *testing.T) {
	command, err := lowerCommand(map[string]any{
		"before_script": []any{`value=shared`},
		"script": []any{
			"printf '%s\\n' \"$value\"\nprintf '%s\\n' \"second\"",
			`printf '%s\n' 'quoted $value'`,
			"false",
			"echo must-not-run",
		},
		"after_script": []any{`printf 'cleanup %s\n' "$CI_JOB_STATUS"`},
	}, nil, "sh")
	if err != nil {
		t.Fatal(err)
	}
	output, err := runLoweredCommand(command.Path, command.Args...)
	if err == nil {
		t.Fatal("expected the main script to fail")
	}
	want := "shared\nsecond\nquoted $value\ncleanup failed\n"
	if string(output) != want {
		t.Fatalf("output = %q, want %q", output, want)
	}
	if command.Preview != "value=shared\nprintf '%s\\n' \"$value\" # collapsed multi-line command\nprintf '%s\\n' 'quoted $value'\nfalse\necho must-not-run # collapsed multi-line command" {
		t.Fatalf("preview = %q", command.Preview)
	}
}

func TestScriptPreviewBoundsAndIgnoresTrailingNewlines(t *testing.T) {
	command := strings.Repeat("é", maxScriptPreviewRunes+1)
	if got := scriptPreview([]string{"echo single\n"}, false); got != "echo single" {
		t.Fatalf("single-line preview = %q", got)
	}
	if got, want := scriptPreview([]string{command + "\necho second", "echo final"}, false),
		strings.Repeat("é", maxScriptPreviewRunes)+"... # collapsed multi-line command\necho final"; got != want {
		t.Fatalf("long preview = %q, want %q", got, want)
	}
}

func TestScriptPreviewShowsEachArrayEntry(t *testing.T) {
	got := scriptPreview([]string{"echo first", "echo second"}, false)
	if want := "echo first\necho second"; got != want {
		t.Fatalf("script preview = %q, want %q", got, want)
	}
}

func TestLowerCommandPreservesPreviousExitStatus(t *testing.T) {
	command, err := lowerCommand(map[string]any{
		"script": []any{"set +e", "sh -c 'exit 42'", `printf 'status=%s\n' "$?"`},
	}, nil, "sh")
	if err != nil {
		t.Fatal(err)
	}
	output, err := runLoweredCommand(command.Path, command.Args...)
	if err != nil || string(output) != "status=42\n" {
		t.Fatalf("exit status changed: output=%q error=%v", output, err)
	}
}

func TestLowerCommandPreservesShellStateAndSplitSyntax(t *testing.T) {
	shell, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is unavailable")
	}
	for _, test := range []struct {
		name     string
		commands []any
		want     string
	}{
		{"errexit", []any{"! true", "echo reached"}, "reached\n"},
		{"pipeline status", []any{"false | true", `printf '%s\n' "${PIPESTATUS[*]}"`}, "1 0\n"},
		{"split heredoc", []any{"cat <<EOF", "hello", "EOF"}, "hello\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			command, err := lowerCommand(map[string]any{"script": test.commands}, nil, shell)
			if err != nil {
				t.Fatal(err)
			}
			output, err := runLoweredCommand(command.Path, command.Args...)
			if err != nil || string(output) != test.want {
				t.Fatalf("output=%q error=%v, want %q", output, err, test.want)
			}
		})
	}
}

func TestLowerCommandDoesNotInflateScriptArguments(t *testing.T) {
	commands := make([]any, 5000)
	for i := range commands {
		commands[i] = ":"
	}
	command, err := lowerCommand(map[string]any{"script": commands}, nil, "sh")
	if err != nil {
		t.Fatal(err)
	}
	if output, err := runLoweredCommand(command.Path, command.Args...); err != nil {
		t.Fatalf("large script failed: %v: %s", err, output)
	}
}

func TestLowerCommandInterleavesBashScriptPreviews(t *testing.T) {
	command, err := lowerCommand(map[string]any{
		"script": []any{"printf 'first output\\n'", "printf 'second output\\n'"},
	}, nil, "bash")
	if err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command(command.Path, command.Args...).CombinedOutput()
	if err != nil {
		t.Fatalf("script failed: %v: %s", err, output)
	}
	want := "\x1eNODRA_TRACE\x1e1\nfirst output\n\x1eNODRA_TRACE\x1e2\nsecond output\n"
	if string(output) != want {
		t.Fatalf("script output = %q, want %q", output, want)
	}
	// Backends such as OCI wrap the body, which shifts $LINENO.
	body := command.Args[len(command.Args)-1]
	wrapped := "set -e\n\n: | eval '" + strings.ReplaceAll(body, "'", `'"'"'`) + "'\n"
	output, err = exec.Command(command.Path, "-c", wrapped).CombinedOutput()
	if err != nil {
		t.Fatalf("wrapped script failed: %v: %s", err, output)
	}
	if string(output) != want {
		t.Fatalf("wrapped script output = %q, want %q", output, want)
	}
}

func TestLowerCommandInterleavesBashSubshellAndStderrOutput(t *testing.T) {
	command, err := lowerCommand(map[string]any{
		"script": []any{"(printf 'subshell output\\n')", "printf 'stderr output\\n' >&2"},
	}, nil, "bash")
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	process := exec.Command(command.Path, command.Args...)
	process.Stdout, process.Stderr = &stdout, &stderr
	if err := process.Run(); err != nil {
		t.Fatalf("script failed: %v: stdout=%q stderr=%q", err, stdout.String(), stderr.String())
	}
	wantStdout := "\x1eNODRA_TRACE\x1e1\nsubshell output\n\x1eNODRA_TRACE\x1e2\nstderr output\n"
	wantStderr := ""
	if stdout.String() != wantStdout || stderr.String() != wantStderr {
		t.Fatalf("stdout=%q, stderr=%q; want stdout=%q, stderr=%q",
			stdout.String(), stderr.String(), wantStdout, wantStderr)
	}
	body := command.Args[len(command.Args)-1]
	wrapped := "set -e\n\n: | eval '" + strings.ReplaceAll(body, "'", `'"'"'`) + "'\n"
	output, err := exec.Command(command.Path, "-c", wrapped).CombinedOutput()
	if err != nil {
		t.Fatalf("wrapped script failed: %v: %s", err, output)
	}
	if string(output) != wantStdout {
		t.Fatalf("wrapped script output = %q, want %q", output, wantStdout)
	}
}

func TestLowerCommandDoesNotTraceInsideBashFunctionBodies(t *testing.T) {
	command, err := lowerCommand(map[string]any{
		"script": []any{"f() {\n  printf 'from function\\n'\n}", "f", "printf 'after\\n'"},
	}, nil, "bash")
	if err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command(command.Path, command.Args...).CombinedOutput()
	if err != nil {
		t.Fatalf("script failed: %v: %s", err, output)
	}
	want := "\x1eNODRA_TRACE\x1e4\nfrom function\n\x1eNODRA_TRACE\x1e5\nafter\n"
	if string(output) != want {
		t.Fatalf("script output = %q, want %q", output, want)
	}
}

func TestLowerCommandKeepsBashPreviewsOutOfCapturedOutput(t *testing.T) {
	for _, test := range []struct {
		name   string
		script string
	}{
		{"command substitution", `value=$(printf payload)`},
		{"combined streams", `value=$(printf payload 2>&1)`},
		{"nested substitution", `value=$(printf '%s' "$(printf payload)")`},
		{"pipeline", `value=$(printf payload | cat)`},
		{"process substitution", `read -r value < <(printf 'payload\n')`},
		{"redirected group", `{ printf payload; } > "$OUT"; value=$(cat "$OUT")`},
	} {
		t.Run(test.name, func(t *testing.T) {
			command, err := lowerCommand(map[string]any{
				"script": []any{test.script, `[ "$value" = payload ]`, `printf '<%s>\n' "$value"`},
			}, nil, "bash")
			if err != nil {
				t.Fatal(err)
			}
			body := command.Args[len(command.Args)-1]
			for _, wrapped := range []bool{false, true} {
				t.Run(fmt.Sprint("wrapped=", wrapped), func(t *testing.T) {
					args := command.Args
					if wrapped {
						args = []string{"-c", "set -e\n\n: | eval " + shellQuote(body) + "\n"}
					}
					process := exec.Command(command.Path, args...)
					out := t.TempDir() + "/output"
					process.Env = append(os.Environ(), "OUT="+out)
					output, err := process.CombinedOutput()
					if err != nil {
						t.Fatalf("script failed: %v: %q", err, output)
					}
					if got := string(stripRuntimePreviewMarkers(output)); got != "<payload>\n" {
						t.Fatalf("script output = %q, want captured payload only", got)
					}
					for _, marker := range []string{"\x1eNODRA_TRACE\x1e1\n", "\x1eNODRA_TRACE\x1e2\n", "\x1eNODRA_TRACE\x1e3\n"} {
						if !bytes.Contains(output, []byte(marker)) {
							t.Fatalf("missing preview marker %q in %q", marker, output)
						}
					}
					if test.name == "redirected group" {
						data, err := os.ReadFile(out)
						if err != nil || string(data) != "payload" {
							t.Fatalf("redirected output = %q, %v, want payload", data, err)
						}
					}
				})
			}
		})
	}
}

func TestLowerCommandOmitsPreviewsWithoutDescriptorAllocation(t *testing.T) {
	tests := []struct {
		name       string
		script     []any
		wantOutput string
		wantError  bool
	}{
		{
			name:       "successful command substitution",
			script:     []any{`value=$(printf payload)`, `printf '<%s>\n' "$value"`},
			wantOutput: "<payload>\n",
		},
		{
			name:       "failure stops later commands",
			script:     []any{`printf 'before failure\n'`, "false", "echo must-not-run"},
			wantOutput: "before failure\n",
			wantError:  true,
		},
	}
	for _, version := range []string{"3.2.57(1)-release", "4.0.44(1)-release"} {
		for _, test := range tests {
			t.Run(version+"/"+test.name, func(t *testing.T) {
				command, err := lowerCommand(map[string]any{"script": test.script}, nil, "bash")
				if err != nil {
					t.Fatal(err)
				}
				body := command.Args[len(command.Args)-1]
				output, err := exec.Command(command.Path, "-e", "-c", "BASH_VERSION="+shellQuote(version)+"; "+body).CombinedOutput()
				if (err != nil) != test.wantError || string(output) != test.wantOutput {
					t.Fatalf("fallback output = %q, %v; want %q (error=%t)", output, err, test.wantOutput, test.wantError)
				}
			})
		}
	}
}

func TestLowerCommandPreservesExistingBashDescriptors(t *testing.T) {
	command, err := lowerCommand(map[string]any{
		"script": []any{`printf payload >&10`, `value=$(cat "$OUT")`, `[ "$value" = payload ]`},
	}, nil, "bash")
	if err != nil {
		t.Fatal(err)
	}
	body := command.Args[len(command.Args)-1]
	process := exec.Command(command.Path, "-e", "-c", `exec 10>"$OUT"; set -u; shopt -s varredir_close 2>/dev/null || :; `+body)
	out := t.TempDir() + "/output"
	process.Env = append(os.Environ(), "OUT="+out)
	output, err := process.CombinedOutput()
	if err != nil || len(stripRuntimePreviewMarkers(output)) != 0 {
		t.Fatalf("script failed or descriptors were clobbered: %v: %q", err, output)
	}
	if !bytes.Contains(output, []byte("\x1eNODRA_TRACE\x1e3\n")) {
		t.Fatalf("preview descriptor did not remain open: %q", output)
	}
}

func runLoweredCommand(path string, args ...string) ([]byte, error) {
	output, err := exec.Command(path, args...).CombinedOutput()
	return stripRuntimePreviewMarkers(output), err
}

func stripRuntimePreviewMarkers(output []byte) []byte {
	var clean bytes.Buffer
	for _, line := range strings.SplitAfter(string(output), "\n") {
		if !strings.HasPrefix(line, "\x1eNODRA_TRACE\x1e") {
			_, _ = clean.WriteString(line)
		}
	}
	return clean.Bytes()
}

func TestImageNameBoundsVariableExpansion(t *testing.T) {
	image := strings.Repeat("x", MaxSourceBytes+1)
	if _, err := imageValue("$IMAGE", map[string]string{"IMAGE": image}); err == nil {
		t.Fatal("image variable expansion exceeded the configured size bound")
	}
}

func TestImageNameRejectsEmptyExpansion(t *testing.T) {
	for _, value := range []any{"$IMAGE", map[string]any{"name": "$IMAGE"}} {
		for _, replacement := range []string{"", "  "} {
			if _, err := imageValue(value, map[string]string{"IMAGE": replacement}); err == nil {
				t.Fatal("an empty expanded image must not select local execution")
			}
			if _, err := imageValue("$MISSING", nil); err == nil {
				t.Fatal("an unresolved image must not select local execution")
			}
			if got, err := imageValue("registry/$MISSING:tag", nil); err != nil || got.Image != "registry/:tag" {
				t.Fatalf("image with undefined variable = %q, %v", got.Image, err)
			}
		}
	}
}

func TestImageEntrypointParsing(t *testing.T) {
	for _, test := range []struct {
		name       string
		value      any
		entrypoint []string
		wantErr    bool
	}{
		{name: "string image", value: "alpine"},
		{name: "reset", value: map[string]any{"name": "alpine", "entrypoint": []any{""}}, entrypoint: []string{""}},
		{name: "command and arguments", value: map[string]any{"name": "alpine", "entrypoint": []any{"/bin/sh", "-c", "$LITERAL"}}, entrypoint: []string{"/bin/sh", "-c", "$LITERAL"}},
		{name: "empty", value: map[string]any{"name": "alpine", "entrypoint": []any{}}, wantErr: true},
		{name: "null", value: map[string]any{"name": "alpine", "entrypoint": nil}, wantErr: true},
		{name: "scalar", value: map[string]any{"name": "alpine", "entrypoint": "sh"}, wantErr: true},
		{name: "non-string", value: map[string]any{"name": "alpine", "entrypoint": []any{"sh", 1}}, wantErr: true},
		{name: "reset with argument", value: map[string]any{"name": "alpine", "entrypoint": []any{"", "arg"}}, wantErr: true},
		{name: "NUL", value: map[string]any{"name": "alpine", "entrypoint": []any{"sh\x00"}}, wantErr: true},
		{name: "unknown option", value: map[string]any{"name": "alpine", "entrypoint": []any{""}, "docker": "x"}, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			command, err := imageValue(test.value, map[string]string{"LITERAL": "expanded"})
			if (err != nil) != test.wantErr {
				t.Fatalf("error = %v, wantErr %t", err, test.wantErr)
			}
			if !test.wantErr && (command.Image != "alpine" || !reflect.DeepEqual(command.ImageEntrypoint, test.entrypoint)) {
				t.Fatalf("image = %q, entrypoint = %#v", command.Image, command.ImageEntrypoint)
			}
		})
	}
}

func TestImageDockerOptionsAndOrderedPullPolicy(t *testing.T) {
	command, err := imageValue(map[string]any{
		"name": "alpine:$TAG", "pull_policy": []any{"always", "if-not-present", "never"},
		"docker": map[string]any{"platform": "$ARCH/v8", "user": "$UID:$GID"},
	}, map[string]string{"TAG": "3", "ARCH": "arm64", "UID": "1000", "GID": "1001"})
	if err != nil || command.Image != "alpine:3" || command.ImageOptions == nil {
		t.Fatalf("image = %+v, %v", command, err)
	}
	options := command.ImageOptions
	if options.Platform != "arm64/v8" || options.User != "1000:1001" || !options.ShellStdin ||
		!reflect.DeepEqual(options.PullPolicy, []string{"always", "if-not-present", "never"}) {
		t.Fatalf("options = %+v", options)
	}
	for key, value := range map[string]any{
		"pull_policy": "if-needed", "docker": map[string]any{"platform": 42}, "kubernetes": map[string]any{"user": "1000"},
	} {
		if _, err := imageValue(map[string]any{"name": "alpine", key: value}, nil); err == nil {
			t.Errorf("accepted invalid option %s", key)
		}
	}
}

func TestTimeoutValueParsesGoAndHumanDurations(t *testing.T) {
	for _, test := range []struct {
		input string
		want  time.Duration
	}{
		{input: "1h30m", want: 90 * time.Minute},
		{input: "1.5h", want: 90 * time.Minute},
		{input: "1µs", want: time.Microsecond},
		{input: "1 minute", want: time.Minute},
		{input: "an hour", want: time.Hour},
		{input: "2h20min", want: 140 * time.Minute},
		{input: "1h30m12s", want: time.Hour + 30*time.Minute + 12*time.Second},
		{input: "3mins4sec", want: 3*time.Minute + 4*time.Second},
		{input: "1h 30m 12s", want: 90*time.Minute + 12*time.Second},
		{input: "2 days", want: 48 * time.Hour},
		{input: "1 hour and 30 minutes", want: 90 * time.Minute},
		{input: "three mins four sec", want: 3*time.Minute + 4*time.Second},
		{input: "two hours and twenty minutes", want: 2*time.Hour + 20*time.Minute},
		{input: "3 weeks and, 2 days", want: 23 * 24 * time.Hour},
		{input: "minute 30s", want: 90 * time.Second},
		{input: "day", want: 24 * time.Hour},
		{input: "1:20", want: 80 * time.Second},
		{input: "4:01:01", want: 4*time.Hour + time.Minute + time.Second},
		{input: "29 days", want: 29 * 24 * time.Hour},
		{input: "744h", want: 744 * time.Hour},
	} {
		t.Run(test.input, func(t *testing.T) {
			got, err := timeoutValue(test.input)
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("timeout = %s, want %s", got, test.want)
			}
		})
	}
}

func TestTimeoutValueRejectsInvalidOrUnboundedDurations(t *testing.T) {
	for _, input := range []string{
		"",
		"0",
		"0 seconds",
		"-1h",
		"1 fortnight",
		"1 2 hours",
		"a",
		"1 month",
		"30 days",
		"1 year",
		"2562047h47m16.854775808s",
		strings.Repeat("1s ", maxTimeoutLength),
		strings.Repeat("1s ", maxTimeoutComponents+1),
	} {
		t.Run(fmt.Sprintf("%q", input), func(t *testing.T) {
			if got, err := timeoutValue(input); err == nil {
				t.Fatalf("timeoutValue(%q) = %s, want an error", input, got)
			}
		})
	}
}

func TestTimeoutValueAcceptsLargestGoDuration(t *testing.T) {
	const maxDuration = "2562047h47m16.854775807s"
	got, err := timeoutValue(maxDuration)
	if err != nil {
		t.Fatal(err)
	}
	if got != time.Duration(1<<63-1) {
		t.Fatalf("timeout = %s, want maximum time.Duration", got)
	}
}

func TestTimeoutValuePreservesLongGoDurations(t *testing.T) {
	value := strings.Repeat("0s", maxTimeoutLength) + "1s"
	got, err := timeoutValue(value)
	if err != nil || got != time.Second {
		t.Fatalf("timeoutValue(long Go duration) = %s, %v", got, err)
	}
}

func nestedArray(value any, levels int) any {
	for range levels {
		value = []any{value}
	}
	return value
}

func BenchmarkFlattenNestedStringList(b *testing.B) {
	value := make([]any, 10_000)
	for index := range value {
		value[index] = "echo value"
	}
	for _, test := range []struct {
		name  string
		value any
	}{
		{name: "large", value: value},
		{name: "deep", value: nestedArray("echo value", maxNestedScriptDepth)},
	} {
		b.Run(test.name, func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				if _, err := flattenNestedStringList(test.value, "script", maxNestedScriptDepth); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkTimeoutValue(b *testing.B) {
	for b.Loop() {
		if _, err := timeoutValue("1h 30m 12s"); err != nil {
			b.Fatal(err)
		}
	}
}
