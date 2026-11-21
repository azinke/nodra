package gitlab_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestJobInputOverridesAreRootPipelineScoped(t *testing.T) {
	for _, dynamic := range []bool{false, true} {
		for _, childName := range []string{"generate", "child"} {
			t.Run(fmt.Sprintf("dynamic=%v/name=%s", dynamic, childName), func(t *testing.T) {
				root := t.TempDir()
				include := "child.yml"
				if dynamic {
					include = "\n      - artifact: child.yml\n        job: generate"
				}
				write(t, root, ".gitlab-ci.yml", `generate:
  inputs:
    mode: {default: root}
  script: "echo ${{ job.inputs.mode }}"
  artifacts:
    paths: [child.yml]
bridge:
  needs: [generate]
  trigger:
    include: `+include+"\n")
				childSource := childName + `:
  inputs:
    mode: {default: child}
  script: "echo ${{ job.inputs.mode }}"
`
				write(t, root, "child.yml", childSource)
				result := loadWithRequest(t, root, engine.LoadRequest{RunID: strings.Repeat("a", 32), JobInputs: map[string]map[string]any{
					"generate": {"mode": "override"},
				}})
				if result.Workflow.Len() != 2 {
					t.Fatal(result.Diagnostics)
				}
				parent, _ := result.Workflow.Job("generate")
				if !strings.Contains(strings.Join(parent.Action.Args, " "), "echo override") {
					t.Fatalf("root override was lost: %#v", parent.Action)
				}
				bridge, _ := result.Workflow.Job("bridge")
				child := bridge.Trigger.Workflow
				if dynamic {
					loaded, err := result.ChildLoader.LoadChild(context.Background(), *bridge.Trigger.Source, bridge.Trigger.RunID,
						[]engine.ChildSourceFile{{Source: bridge.Trigger.Source.Artifacts[0], Data: []byte(childSource)}})
					if err != nil || loaded.Workflow.Len() != 1 {
						t.Fatalf("dynamic child: %v %#v", err, loaded.Diagnostics)
					}
					child = &loaded.Workflow
				}
				job, _ := child.Job(childName)
				if !strings.Contains(strings.Join(job.Action.Args, " "), "echo child") {
					t.Fatalf("parent override contaminated child: %#v", job.Action)
				}
			})
		}
	}
}

func TestConditionalInputsResolveBeforeSourceAndIncludeInterpolation(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `spec:
  inputs:
    publish: {type: boolean, default: false}
    selected:
      rules:
        - if: $[[ inputs.publish ]] == true
          options: [release]
          default: release
        - options: [test]
          default: test
---
include:
  - local: "$[[ inputs.selected ]].yml"
    inputs: {label: "$[[ inputs.selected ]]"}
`)
	for _, selected := range []string{"test", "release"} {
		write(t, root, selected+".yml", `spec:
  inputs:
    label: {}
---
job:
  script: "echo $[[ inputs.label ]]"
`)
	}
	for _, publish := range []bool{false, true} {
		result := loadWithRequest(t, root, engine.LoadRequest{Inputs: map[string]any{"publish": publish}})
		if len(result.Diagnostics) > 0 {
			t.Fatal(result.Diagnostics)
		}
		job, _ := result.Workflow.Job("job")
		want := "echo test"
		if publish {
			want = "echo release"
		}
		if !strings.Contains(strings.Join(job.Action.Args, " "), want) {
			t.Fatalf("publish=%v command=%#v", publish, job.Action)
		}
	}
}

func TestJobInputsTypedOverridesLiteralInterpolationAndSnapshot(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `spec:
  inputs:
    initial: {default: unit}
---
.template:
  inputs:
    suite: {default: "$[[ inputs.initial ]]", options: [unit, integration]}
    count: {type: number, default: 3}
    verbose: {type: boolean, default: false}
    lines: {type: array, default: [echo default]}
    literal: {default: literal}
test:
  extends: .template
  script:
    - "echo ${{ job.inputs.suite }} ${{ job.inputs.count }} ${{ job.inputs.verbose }}"
    - "${{ job.inputs.lines }}"
    - "echo ${{ job.inputs.literal }}"
  image: "alpine:${{ job.inputs.count }}"
`)
	result := loadWithRequest(t, root, engine.LoadRequest{JobInputs: map[string]map[string]any{
		"test": {"suite": "integration", "count": 5, "verbose": true, "lines": []any{"echo override"}, "literal": "${{ job.inputs.suite }} $[[ inputs.initial ]]"},
	}})
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	job, _ := result.Workflow.Job("test")
	body := strings.Join(job.Action.Args, " ")
	if !strings.Contains(body, "echo integration 5 true") || !strings.Contains(body, "echo override") ||
		!strings.Contains(body, "echo ${{ job.inputs.suite }} $[[ inputs.initial ]]") || job.Action.Image != "alpine:5" {
		t.Fatalf("job inputs=%#v", job.Action)
	}
	encoded, err := json.Marshal(result.Workflow)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot struct {
		Jobs []workflow.Job `json:"jobs"`
	}
	if err := json.Unmarshal(encoded, &snapshot); err != nil {
		t.Fatal(err)
	}
	retained, err := workflow.New(snapshot.Jobs)
	if err != nil {
		t.Fatal(err)
	}
	retainedJob, _ := retained.Job("test")
	if strings.Join(retainedJob.Action.Args, " ") != body {
		t.Fatal("persisted job input values changed")
	}
}

func TestJobInputsRejectInvalidDefinitionsOverridesAndPlacement(t *testing.T) {
	for _, test := range []struct {
		name      string
		config    string
		overrides map[string]map[string]any
	}{
		{"required default", "job:\n  inputs: {value: {type: string}}\n  script: echo ok\n", nil},
		{"wrong default type", "job:\n  inputs: {value: {type: number, default: '3'}}\n  script: echo ok\n", nil},
		{"wrong override type", "job:\n  inputs: {value: {type: boolean, default: false}}\n  script: echo ok\n", map[string]map[string]any{"job": {"value": "true"}}},
		{"unknown input", "job:\n  script: echo ok\n", map[string]map[string]any{"job": {"missing": 1}}},
		{"unknown job", "job:\n  script: echo ok\n", map[string]map[string]any{"missing": {"value": 1}}},
		{"options", "job:\n  inputs: {value: {default: one, options: [one, two]}}\n  script: echo ok\n", map[string]map[string]any{"job": {"value": "three"}}},
		{"regex", "job:\n  inputs: {value: {default: one, regex: '^one$'}}\n  script: echo ok\n", map[string]map[string]any{"job": {"value": "two"}}},
		{"unknown expression", "job:\n  script: echo ${{ job.inputs.missing }}\n", nil},
		{"stage", "job:\n  inputs: {value: {default: test}}\n  stage: '${{ job.inputs.value }}'\n  script: echo ok\n", nil},
		{"job name", "'${{ job.inputs.value }}':\n  script: echo ok\n", nil},
		{"rules", "job:\n  inputs: {value: {default: test}}\n  rules: [{if: '${{ job.inputs.value }} == test'}]\n  script: echo ok\n", nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", test.config)
			result := loadWithRequest(t, root, engine.LoadRequest{JobInputs: test.overrides})
			if len(result.Diagnostics) == 0 || result.Diagnostics[0].Severity != workflow.SeverityError {
				t.Fatalf("accepted invalid job inputs: %#v", result)
			}
		})
	}
}
