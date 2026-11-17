package gitlab

import (
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"testing"
)

type keywordGroups struct {
	Supported   []string `json:"supported"`
	Partial     []string `json:"partial"`
	Unsupported []string `json:"unsupported"`
	YAMLTags    []string `json:"yaml_tags"`
}

type keywordManifest struct {
	SchemaRevision string `json:"schema_revision"`
	SchemaPath     string `json:"schema_path"`
	Extensions     struct {
		Root   []string `json:"root"`
		Nested []string `json:"nested"`
	} `json:"extensions"`
	Root keywordGroups
	Job  keywordGroups
}

func TestPinnedGitLabSchemaKeywordManifest(t *testing.T) {
	data, err := os.ReadFile("testdata/ci-schema-keywords.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest keywordManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.SchemaRevision == "" || manifest.SchemaPath == "" {
		t.Fatal("manifest must pin a schema revision and path")
	}

	rootSupported := append(append([]string(nil), manifest.Root.Supported...), manifest.Root.Partial...)
	rootUnsupported := append([]string(nil), manifest.Root.Unsupported...)
	rootAll := append(append(append(append([]string(nil), rootSupported...), rootUnsupported...), manifest.Root.YAMLTags...), manifest.Extensions.Root...)
	assertNoDuplicates(t, "root manifest", rootAll)

	rootKeywords := cloneKeywordSet(topLevelKeywords)
	assertKeywordSet(t, "root supported and partial", rootKeywords, rootSupported)
	rootUnsupportedSet := cloneKeywordSet(knownUnsupportedTopLevelKeywords)
	for key := range topLevelSpecialJobs {
		rootUnsupportedSet[key] = true
	}
	assertKeywordSet(t, "root unsupported", rootUnsupportedSet, rootUnsupported)
	assertKeywordSet(t, "root extensions", topLevelExtensions, manifest.Extensions.Root)
	wantNested := []string{"default:variables", "rules:variables:value", "workflow:rules:variables:value", "secrets:nodra"}
	if !reflect.DeepEqual(manifest.Extensions.Nested, wantNested) {
		t.Fatalf("nested extensions = %v, want %v", manifest.Extensions.Nested, wantNested)
	}
	if !reflect.DeepEqual(manifest.Root.YAMLTags, []string{"!reference"}) {
		t.Fatalf("root YAML tags = %v, want only !reference", manifest.Root.YAMLTags)
	}

	assertKeywordSet(t, "job partial", jobKeywords, manifest.Job.Partial)
	assertKeywordSet(t, "job unsupported", knownUnsupportedJobKeywords, manifest.Job.Unsupported)
	if len(manifest.Job.Supported) != 0 || len(manifest.Job.YAMLTags) != 0 {
		t.Fatalf("job manifest has unexpected supported keywords or YAML tags: %#v", manifest.Job)
	}
}

func cloneKeywordSet(source map[string]bool) map[string]bool {
	result := make(map[string]bool, len(source))
	for key := range source {
		result[key] = true
	}
	return result
}

func assertKeywordSet(t *testing.T, label string, got map[string]bool, want []string) {
	t.Helper()
	expected := make(map[string]bool, len(want))
	for _, key := range want {
		if expected[key] {
			t.Fatalf("%s manifest contains duplicate keyword %q", label, key)
		}
		expected[key] = true
	}
	var missing, extra []string
	for key := range expected {
		if !got[key] {
			missing = append(missing, key)
		}
	}
	for key := range got {
		if !expected[key] {
			extra = append(extra, key)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) != 0 || len(extra) != 0 {
		t.Fatalf("%s classification mismatch: missing %v, extra %v", label, missing, extra)
	}
}

func assertNoDuplicates(t *testing.T, label string, values []string) {
	t.Helper()
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		if seen[value] {
			t.Fatalf("%s has duplicate classification for %q", label, value)
		}
		seen[value] = true
	}
}
