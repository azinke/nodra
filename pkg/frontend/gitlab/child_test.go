package gitlab_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	frontend "github.com/azinke/nodra/pkg/frontend/gitlab"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestStaticChildSharesConfiguredSourceLimit(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", "parent:\n  trigger:\n    include: child.yml\n    strategy: mirror\n")
	write(t, root, "child.yml", "child: {script: echo ok}\n")
	request := engine.LoadRequest{File: ".gitlab-ci.yml", Workspace: root, Offline: true}
	for _, limit := range []int{1, 2} {
		result, err := (frontend.Frontend{MaxSourceFiles: limit}).Load(context.Background(), request)
		if err != nil {
			t.Fatal(err)
		}
		if limit == 1 {
			if len(result.Diagnostics) != 1 || !strings.Contains(result.Diagnostics[0].Message, "exceeds 1 source files") {
				t.Fatalf("limit %d diagnostics=%#v", limit, result.Diagnostics)
			}
		} else if len(result.Diagnostics) != 0 {
			t.Fatalf("limit %d diagnostics=%#v", limit, result.Diagnostics)
		}
	}
}

func TestTriggerIncludeAliasedRuleLimit(t *testing.T) {
	for _, test := range []struct {
		name        string
		nestedRules int
		extraRule   bool
		wantError   bool
	}{
		{name: "at limit", nestedRules: 100},
		{name: "nested and direct at limit", nestedRules: 99, extraRule: true},
		{name: "over limit", nestedRules: 101, wantError: true},
		{name: "nested and direct rules", nestedRules: 100, extraRule: true, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			var config strings.Builder
			config.WriteString(".shared_rules: &shared_rules\n")
			for range test.nestedRules {
				config.WriteString("  - when: always\n")
			}
			config.WriteString("parent:\n  trigger:\n    include:\n      - local: child.yml\n        rules:\n          - *shared_rules\n")
			if test.extraRule {
				config.WriteString("          - when: never\n")
			}
			write(t, root, ".gitlab-ci.yml", config.String())
			write(t, root, "child.yml", "child: {script: echo ok}\n")
			result := load(t, root, ".gitlab-ci.yml")
			if test.wantError {
				if len(result.Diagnostics) != 1 || !strings.Contains(result.Diagnostics[0].Message, "trigger:include:rules must be an array of at most 100 rules") {
					t.Fatalf("diagnostics: %#v", result.Diagnostics)
				}
			} else if len(result.Diagnostics) != 0 {
				t.Fatalf("unexpected diagnostics: %#v", result.Diagnostics)
			}
		})
	}
}

func TestStaticChildInheritsExtendsLimit(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", "parent:\n  trigger:\n    include: child.yml\n")
	write(t, root, "child.yml", extendsChain(2))
	for _, limit := range []int{1, 2} {
		result, err := (frontend.Frontend{MaxExtendsDepth: limit}).Load(context.Background(), engine.LoadRequest{File: ".gitlab-ci.yml", Workspace: root})
		if err != nil {
			t.Fatal(err)
		}
		if limit == 1 && (len(result.Diagnostics) == 0 || !strings.Contains(result.Diagnostics[0].Message, "exceeds extends depth 1")) {
			t.Fatalf("limit %d diagnostics=%#v", limit, result.Diagnostics)
		}
		if limit == 2 && len(result.Diagnostics) != 0 {
			t.Fatalf("limit %d diagnostics=%#v", limit, result.Diagnostics)
		}
	}
}

func TestLocalChildPipelineCompilesInputsAndForwarding(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `variables:
  YAML_VALUE: yaml
parent:
  trigger:
    include:
      - local: child.yml
        inputs:
          command: echo child
    strategy: mirror
    forward:
      yaml_variables: true
      pipeline_variables: false
`)
	write(t, root, "child.yml", `spec:
  inputs:
    command:
      type: string
---
child:
  rules:
    - if: '$CI_PIPELINE_SOURCE == "parent_pipeline"'
  script: $[[ inputs.command ]]
`)
	result := loadWithVariables(t, root, ".gitlab-ci.yml", map[string]string{"PIPELINE_VALUE": "not forwarded"})
	for _, diagnostic := range result.Diagnostics {
		if diagnostic.Severity == workflow.SeverityError {
			t.Fatal(result.Diagnostics)
		}
	}
	parent, ok := result.Workflow.Job("parent")
	if !ok || parent.Trigger == nil || parent.Trigger.Strategy != "mirror" {
		t.Fatalf("missing typed child pipeline: %#v", parent)
	}
	if len(parent.Action.Env) != 0 {
		t.Fatal("trigger retained an unused command environment after forwarding")
	}
	child, ok := parent.Trigger.Workflow.Job("child")
	if !ok || child.Action.Env["YAML_VALUE"] != "yaml" ||
		child.Action.Env["CI_PIPELINE_SOURCE"] != "parent_pipeline" ||
		child.Action.Env["CI_JOB_NAME"] != "child" || child.Action.Env["PIPELINE_VALUE"] != "" {
		t.Fatalf("child context or forwarding: %#v", child)
	}
	if len(result.Sources) != 2 {
		t.Fatalf("child sources missing from manifest: %#v", result.Sources)
	}
}

func TestLocalChildPipelineRejectsCyclesAndPreservesSourceDiagnostics(t *testing.T) {
	t.Run("cycle", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, ".gitlab-ci.yml", "parent:\n  trigger:\n    include: child.yml\n    strategy: mirror\n")
		write(t, root, "child.yml", "child:\n  trigger:\n    include: .gitlab-ci.yml\n    strategy: mirror\n")
		result := load(t, root, ".gitlab-ci.yml")
		found := false
		for _, diagnostic := range result.Diagnostics {
			found = found || strings.Contains(diagnostic.Message, "cycle")
		}
		if !found || result.Workflow.Len() != 0 {
			t.Fatalf("child cycle accepted: %#v", result.Diagnostics)
		}
	})
	t.Run("source", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, ".gitlab-ci.yml", "parent:\n  trigger:\n    include: child.yml\n    strategy: mirror\n")
		write(t, root, "child.yml", "\nchild:\n  script: echo ok\n  misspelled: true\n")
		result := load(t, root, ".gitlab-ci.yml")
		found := false
		for _, diagnostic := range result.Diagnostics {
			if strings.Contains(diagnostic.Message, "misspelled") {
				found = strings.HasSuffix(diagnostic.Source, "child.yml") && diagnostic.Line == 4 && diagnostic.Column == 3
			}
		}
		if !found || result.Workflow.Len() != 0 {
			t.Fatalf("child source diagnostics lost: %#v", result.Diagnostics)
		}
	})
	t.Run("malformed child", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, ".gitlab-ci.yml", "parent:\n  trigger:\n    include: child.yml\n    strategy: mirror\n")
		write(t, root, "child.yml", "child:\n  script: echo first\n  script: echo second\n")
		result := load(t, root, ".gitlab-ci.yml")
		if len(result.Diagnostics) != 1 {
			t.Fatalf("diagnostics: %#v", result.Diagnostics)
		}
		d := result.Diagnostics[0]
		if d.Source != canonicalPath(t, filepath.Join(root, "child.yml")) || d.Line != 3 || d.Column != 3 {
			t.Fatalf("child source location lost: %#v", d)
		}
	})
	t.Run("merged child keyword", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, ".gitlab-ci.yml", "parent:\n  trigger:\n    include: [first.yml, second.yml]\n    strategy: mirror\n")
		write(t, root, "first.yml", "job:\n  tags: true\n  script: echo ok\n")
		write(t, root, "second.yml", "job:\n  retry: 1\n")
		result := load(t, root, ".gitlab-ci.yml")
		for _, d := range result.Diagnostics {
			if d.Source == canonicalPath(t, filepath.Join(root, "first.yml")) && d.Line == 2 && d.Column == 3 {
				return
			}
		}
		t.Fatalf("child keyword location lost: %#v", result.Diagnostics)
	})
}

func TestChildPipelineVariablesAreNotTransitivelyForwarded(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `parent:
  trigger:
    include: child.yml
    strategy: mirror
    forward:
      pipeline_variables: true
`)
	write(t, root, "child.yml", `child:
  trigger:
    include: grandchild.yml
    strategy: mirror
`)
	write(t, root, "grandchild.yml", "grandchild:\n  script: echo nested\n")
	result := loadWithVariables(t, root, ".gitlab-ci.yml", map[string]string{"PIPELINE_VALUE": "root"})
	for _, diagnostic := range result.Diagnostics {
		if diagnostic.Severity == workflow.SeverityError {
			t.Fatal(result.Diagnostics)
		}
	}
	parent, _ := result.Workflow.Job("parent")
	child, _ := parent.Trigger.Workflow.Job("child")
	grandchild, _ := child.Trigger.Workflow.Job("grandchild")
	if grandchild.Action.Env["PIPELINE_VALUE"] != "" {
		t.Fatalf("pipeline variable forwarded through a second trigger without consent: %#v", grandchild.Action.Env)
	}
}
