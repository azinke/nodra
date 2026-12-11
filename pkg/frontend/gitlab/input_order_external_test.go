package gitlab_test

import (
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func TestOrderedEmbeddedInputsAcrossSources(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `spec:
  include:
    - local: inputs.yml
---
include:
  - local: child.yml
    inputs:
      inherited: $[[ inputs.items ]]
      literal: [{z: 1, 2: two, a: [true]}]
job:
  variables:
    VALUE: 'value: $[[ inputs.items ]]'
  script: echo ok
`)
	write(t, root, "inputs.yml", `inputs:
  items:
    type: array
    default:
      - &base {z: 1, 4: four}
      - {before: yes, <<: *base, z: 2, after: done}
`)
	write(t, root, "child.yml", `spec:
  inputs:
    inherited: {type: array}
    literal: {type: array}
---
child:
  variables:
    INHERITED: 'value: $[[ inputs.inherited ]]'
    LITERAL: 'value: $[[ inputs.literal ]]'
  script: echo ok
`)
	for _, tt := range []struct {
		name       string
		inputs     map[string]any
		inputYAML  map[string]string
		wantParent string
	}{
		{"default", nil, nil, `value: [{"z"=>1, 4=>"four"}, {"before"=>"yes", "z"=>2, 4=>"four", "after"=>"done"}]`},
		{"programmatic override", map[string]any{"items": []any{map[string]any{"z": 1, "a": 2}}}, nil, `value: [{"a"=>2, "z"=>1}]`},
		{"YAML override", map[string]any{"items": []any{map[any]any{"z": 1, 2: "two", "a": true}}}, map[string]string{"items": `[{z: 1, 2: two, a: true}]`}, `value: [{"z"=>1, 2=>"two", "a"=>true}]`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result := loadWithRequest(t, root, engine.LoadRequest{Inputs: tt.inputs, InputYAML: tt.inputYAML})
			if len(result.Diagnostics) != 0 {
				t.Fatalf("diagnostics: %#v", result.Diagnostics)
			}
			job, _ := result.Workflow.Job("job")
			child, _ := result.Workflow.Job("child")
			if got := job.Action.Env["VALUE"]; got != tt.wantParent {
				t.Errorf("parent = %q; want %q", got, tt.wantParent)
			}
			if got := child.Action.Env["INHERITED"]; got != tt.wantParent {
				t.Errorf("inherited = %q; want %q", got, tt.wantParent)
			}
			if got, want := child.Action.Env["LITERAL"], `value: [{"z"=>1, 2=>"two", "a"=>[true]}]`; got != want {
				t.Errorf("literal = %q; want %q", got, want)
			}
		})
	}
}

func TestOrderedInputWholeValueAndSize(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `spec:
  inputs:
    items:
      type: array
      default: [{z: last, a: first}]
---
job:
  script: $[[ inputs.items[0].z ]]
`)
	result := loadWithRequest(t, root, engine.LoadRequest{})
	job, ok := result.Workflow.Job("job")
	if len(result.Diagnostics) != 0 || !ok || !strings.Contains(strings.Join(job.Action.Args, " "), "last") {
		t.Fatalf("whole value result = %#v, diagnostics = %#v", job.Action, result.Diagnostics)
	}

	tooLarge := []any{map[any]any{1: strings.Repeat("x", 1_000_000)}}
	result = loadWithRequest(t, root, engine.LoadRequest{Inputs: map[string]any{"items": tooLarge}})
	if len(result.Diagnostics) == 0 || !strings.Contains(result.Diagnostics[0].Message, "smaller than") {
		t.Fatalf("oversized mixed map diagnostics = %#v", result.Diagnostics)
	}

}

func TestNonInputSequenceStillRejectsNonStringKeys(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", "job:\n  script:\n    - {1: invalid}\n")
	result := loadWithRequest(t, root, engine.LoadRequest{})
	if len(result.Diagnostics) == 0 || !strings.Contains(result.Diagnostics[0].Message, "mapping keys must be strings") {
		t.Fatalf("diagnostics = %#v", result.Diagnostics)
	}
}
