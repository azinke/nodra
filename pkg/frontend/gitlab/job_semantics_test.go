package gitlab

import (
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
