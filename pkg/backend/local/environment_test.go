package local

import (
	"slices"
	"strings"
	"testing"
)

func withCaseInsensitiveEnvironment(t *testing.T, enabled bool) {
	t.Helper()
	previous := caseInsensitiveEnvironment
	caseInsensitiveEnvironment = enabled
	t.Cleanup(func() { caseInsensitiveEnvironment = previous })
}

func TestCaseInsensitiveEnvironmentOverrideReplacesBaseSpelling(t *testing.T) {
	withCaseInsensitiveEnvironment(t, true)
	merged := mergeEnvironment(
		map[string]string{"Path": `C:\base`, "Other": "1"},
		map[string]string{"PATH": `C:\job`},
	)
	got := environmentList(merged)
	want := []string{"Other=1", `PATH=C:\job`}
	if !slices.Equal(got, want) {
		t.Fatalf("environment = %q, want %q", got, want)
	}
	if value, ok := lookupEnvironment(map[string]string{"Path": "x"}, "PATH"); !ok || value != "x" {
		t.Fatalf("lookupEnvironment = %q %v", value, ok)
	}
}

func TestCaseInsensitiveEnvironmentValidation(t *testing.T) {
	withCaseInsensitiveEnvironment(t, true)
	if problem := validateEnvironment(map[string]string{"Path": "a", "PATH": "b"}); !strings.Contains(problem, "differ only by case") {
		t.Fatalf("case duplicate problem = %q", problem)
	}
	if _, err := New(Options{Environment: map[string]string{"home": "a", "HOME": "b"}}); err == nil {
		t.Fatal("New accepted case-duplicate environment names")
	}
	if problem := validateEnvironment(map[string]string{"=C:": `C:\work`}); problem != "" {
		t.Fatalf("drive variable rejected: %s", problem)
	}
	for _, name := range []string{"=", "==C:", "A=B"} {
		if validateEnvironment(map[string]string{name: "v"}) == "" {
			t.Fatalf("invalid name %q accepted", name)
		}
	}
}

func TestCaseSensitiveEnvironmentKeepsDistinctNames(t *testing.T) {
	withCaseInsensitiveEnvironment(t, false)
	base := map[string]string{"Path": "a", "PATH": "b"}
	if problem := validateEnvironment(base); problem != "" {
		t.Fatalf("case-distinct names rejected: %s", problem)
	}
	if validateEnvironment(map[string]string{"=C:": "v"}) == "" {
		t.Fatal("leading '=' accepted on a case-sensitive platform")
	}
	got := environmentList(mergeEnvironment(base, map[string]string{"path": "c"}))
	want := []string{"PATH=b", "Path=a", "path=c"}
	if !slices.Equal(got, want) {
		t.Fatalf("environment = %q, want %q", got, want)
	}
}
