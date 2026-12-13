package gitlab

import (
	"context"
	"fmt"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestExtendsChainAllocationsGrowLinearly(t *testing.T) {
	allocations := func(depth int) float64 {
		jobs := make(map[string]map[string]any, depth+1)
		tree := &sourceTree{children: make(map[string]*sourceTree, depth+1)}
		parent := ""
		for i := 0; i <= depth; i++ {
			name := fmt.Sprintf(".parent_%d", i)
			if i == depth {
				name = "job"
			}
			key := fmt.Sprintf("VAR_%d", i)
			job := map[string]any{"variables": map[string]any{key: "value"}}
			if parent != "" {
				job["extends"] = parent
			}
			jobs[name] = job
			tree.children[name] = &sourceTree{children: map[string]*sourceTree{
				"variables": {children: map[string]*sourceTree{key: {mark: sourceMark{file: "source", line: i + 1}}}},
			}}
			parent = name
		}
		shared := sharedJobResolutions(jobs)
		return testing.AllocsPerRun(2, func() {
			job, err := resolveJobWithMarks("job", jobs, make(map[string]jobResolution), shared, make(map[string]bool), 0, depth, tree)
			if err != nil || len(configMap(job.config["variables"])) != depth+1 {
				t.Fatalf("depth %d: config=%v err=%v", depth, job.config, err)
			}
			if got := job.marks.children["variables"].children["VAR_0"].mark.line; got != 1 {
				t.Fatalf("inherited mark line = %d, want 1", got)
			}
		})
	}
	small, large := allocations(32), allocations(64)
	if large > small*2.6 {
		t.Fatalf("chain allocations grew from %.0f to %.0f, want at most 2.6x", small, large)
	}
}

func TestExtendsSharedParentDoesNotMutateSiblings(t *testing.T) {
	jobs := map[string]map[string]any{
		".base":  {"variables": map[string]any{"VALUE": "base"}},
		"parent": {"extends": ".base", "variables": map[string]any{"OTHER": "parent"}},
		"first":  {"extends": "parent", "variables": map[string]any{"VALUE": "first"}},
		"second": {"extends": "parent"},
	}
	tree := &sourceTree{children: map[string]*sourceTree{}}
	for _, name := range []string{".base", "parent", "first"} {
		tree.children[name] = &sourceTree{children: map[string]*sourceTree{
			"variables": {mark: sourceMark{file: name}},
		}}
	}
	cache := make(map[string]jobResolution)
	shared := sharedJobResolutions(jobs)
	results := make(map[string]jobResolution)
	for _, name := range []string{"parent", "first", "second"} {
		job, err := resolveJobWithMarks(name, jobs, cache, shared, make(map[string]bool), 0, 32, tree)
		if err != nil {
			t.Fatal(err)
		}
		results[name] = job
	}
	for name, want := range map[string]string{"parent": "base", "first": "first", "second": "base"} {
		variables := configMap(results[name].config["variables"])
		if variables["VALUE"] != want || variables["OTHER"] != "parent" {
			t.Fatalf("%s variables = %#v", name, variables)
		}
	}
	if results["parent"].marks.children["variables"].mark.file != "parent" {
		t.Fatal("resolving a child changed its parent's source mark")
	}
}

func TestKeywordMarksIncludesAndExtends(t *testing.T) {
	sources := map[string]string{
		"https://example.test/a": `.base:
  script: echo base
  image: alpine
  variables:
    A: one
job:
  extends: .base
  tags: [one]
`,
		"https://example.test/b": `job:
  image: debian
  tags: null
`,
	}
	loader := newTestSourceLoader(t, resolverFunc(func(_ context.Context, request SourceRequest) (ResolvedSource, error) {
		return ResolvedSource{Identity: request.URL, Data: []byte(sources[request.URL])}, nil
	}))
	config, err := loader.loadData("root", []byte(`include:
  - remote: https://example.test/a
  - remote: https://example.test/b
job:
  variables:
    B: two
`), nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	jobs := map[string]map[string]any{".base": configMap(config[".base"]), "job": configMap(config["job"])}
	marks, err := resolvedJobSourceMarks(jobs, loader.sourceTree)
	if err != nil {
		t.Fatal(err)
	}
	assertMark := func(key, file string, line int) {
		t.Helper()
		if got := marks["job"][key]; got.file != file || got.line != line || got.column != 3 {
			t.Errorf("%s mark = %#v, want %s:%d:3", key, got, file, line)
		}
	}
	assertMark("script", "https://example.test/a", 2)
	assertMark("image", "https://example.test/b", 2)
	assertMark("tags", "https://example.test/a", 8) // null is removed inside include b
	assertMark("variables", "root", 5)
	variables := loader.sourceTree.children["job"].children["variables"]
	if variables.children["B"].mark.line != 6 {
		t.Fatalf("nested variable mark = %#v", variables.children["B"].mark)
	}
}

func TestKeywordMarksExtendsNullMultipleParentsAndDefaults(t *testing.T) {
	loader := newTestSourceLoader(t, nil)
	config, err := loader.loadData("root", []byte(`default:
  image: default-image
  services: [redis]
.a:
  script: echo a
  image: a
  services: [a]
.b:
  script: echo b
first:
  extends: [.a, .b]
  image: null
  services: null
second:
  extends: [.a, .b]
`), nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	jobs := make(map[string]map[string]any)
	for _, name := range []string{".a", ".b", "first", "second"} {
		jobs[name] = configMap(config[name])
	}
	marks, err := resolvedJobSourceMarks(jobs, loader.sourceTree)
	if err != nil {
		t.Fatal(err)
	}
	// Null image is deleted when loading the source, so inheritance supplies it.
	if got := marks["first"]["image"]; got.line != 6 {
		t.Fatalf("inherited image mark = %#v", got)
	}
	if got := marks["first"]["script"]; got.line != 9 {
		t.Fatalf("later parent mark = %#v", got)
	}
	if got := marks["second"]["script"]; got.line != 9 {
		t.Fatalf("cached parent mark = %#v", got)
	}
	cache := make(map[string]jobResolution)
	job, err := resolveJob("first", jobs, cache, make(map[string]bool), 0)
	if err != nil {
		t.Fatal(err)
	}
	jobMarks := applyDefaultsWithSourceMarks(job.config, configMap(config["default"]), nil, marks["first"], sourceTreeMarks(loader.sourceTree, "default"))
	if got := jobMarks["services"]; got.line != 3 {
		t.Fatalf("default services mark = %#v", got)
	}
}

func TestKeywordMarksYAMLMergeAndInterpolatedKeys(t *testing.T) {
	loader := newTestSourceLoader(t, nil)
	config, err := loader.loadData("root", []byte(`spec:
  inputs:
    key:
      default: image
---
.base: &base
  "$[[ inputs.key ]]": alpine
  script: echo base
job:
  <<: *base
  script: echo child
`), nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}

	jobs := map[string]map[string]any{"job": configMap(config["job"])}
	marks, err := resolvedJobSourceMarks(jobs, loader.sourceTree)
	if err != nil {
		t.Fatal(err)
	}
	if got := marks["job"]["image"]; got.line != 7 {
		t.Fatalf("merged interpolated key mark = %#v", got)
	}
	if got := marks["job"]["script"]; got.line != 11 {
		t.Fatalf("explicit override mark = %#v", got)
	}
}

func TestDuplicateKeysKeepWinningMarksAndAnchors(t *testing.T) {
	node, _, err := parseSourceDocuments([]byte(`.base: &original {script: echo anchor}
.base: {script: echo newer}
job:
  <<: *original
  script: echo first
  script: echo last
`), true)
	if err != nil {
		t.Fatal(err)
	}
	value, err := decodeYAMLNode(node, make(map[*yaml.Node]bool))
	if err != nil {
		t.Fatal(err)
	}
	config := value.(map[string]any)
	if configMap(config[".base"])["script"] != "echo newer" || configMap(config["job"])["script"] != "echo last" {
		t.Fatalf("unexpected decoded values: %#v", config)
	}
	job := mappingValue(node, "job")
	if got := mappingValue(job, "script"); got == nil || got.Line != 6 {
		t.Fatalf("winning script node = %#v", got)
	}
	resolved, err := decodeYAMLNode(job.Content[1], make(map[*yaml.Node]bool))
	if err != nil || configMap(resolved)["script"] != "echo anchor" {
		t.Fatalf("overwritten anchor = %#v, %v", resolved, err)
	}
}

func TestDuplicateKeysInSpecHeader(t *testing.T) {
	_, spec, err := parseSourceDocuments([]byte(`spec:
  inputs:
    target:
      default: first
      default: second
---
job: {script: echo ok}
`), true)
	if err != nil {
		t.Fatal(err)
	}
	if got := configMap(spec.inputs["target"])["default"]; got != "second" {
		t.Fatalf("input default = %#v", got)
	}
}

func TestKeywordMarksRawNullsAndUnknownSource(t *testing.T) {
	node, _, err := parseSourceDocuments([]byte(`.base:
  script: base
  image: alpine
  variables:
    A: a
    B: b
job:
  extends: .base
  image: null
  variables:
    A: null
    C: c
`), false)
	if err != nil {
		t.Fatal(err)
	}

	value, err := decodeYAMLNode(node, make(map[*yaml.Node]bool))
	if err != nil {
		t.Fatal(err)
	}
	raw := value.(map[string]any)
	jobs := map[string]map[string]any{".base": configMap(raw[".base"]), "job": configMap(raw["job"])}
	tree := sourceMarkTree(node, nil, nil, "root")
	job, err := resolveJobWithMarks("job", jobs, make(map[string]jobResolution), sharedJobResolutions(jobs), make(map[string]bool), 0, DefaultMaxExtendsDepth, tree)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := job.config["image"]; ok {
		t.Fatal("null image was not deleted")
	}
	if _, ok := sourceTreeMarks(job.marks)["image"]; ok {
		t.Fatal("deleted image retained a mark")
	}
	variables := sourceTreeMarks(job.marks, "variables")
	if _, ok := variables["A"]; ok || variables["B"].line != 6 || variables["C"].line != 12 {
		t.Fatalf("nested variable marks = %#v", variables)
	}
	if len(sourceTreeMarks(nil, "job")) != 0 {
		t.Fatal("unknown source produced marks")
	}
}

func TestKeywordMarksInterpolatedDeletion(t *testing.T) {
	loader := newTestSourceLoader(t, resolverFunc(func(_ context.Context, request SourceRequest) (ResolvedSource, error) {
		return ResolvedSource{Identity: request.URL, Data: []byte("job:\n  image: alpine\n  script: echo ok\n")}, nil
	}))
	config, err := loader.loadData("root", []byte(`spec:
  inputs:
    key:
      default: image
---
include: {remote: https://example.test/a}
job:
  "$[[ inputs.key ]]": null
`), nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	job := configMap(config["job"])
	if _, ok := job["image"]; ok {
		t.Fatal("interpolated null did not delete included image")
	}
	marks := sourceTreeMarks(loader.sourceTree, "job")
	if _, ok := marks["image"]; ok || marks["script"].file != "https://example.test/a" {
		t.Fatalf("marks after interpolated deletion = %#v", marks)
	}
}
