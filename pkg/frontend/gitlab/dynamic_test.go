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

func TestDynamicChildInheritsDuplicateKeyPolicy(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `generate:
  script: echo generate
  artifacts:
    paths: [child.yml]
bridge:
  needs: [generate]
  trigger:
    include:
      - artifact: child.yml
        job: generate
`)
	request := engine.LoadRequest{Workspace: root, File: ".gitlab-ci.yml", RunID: strings.Repeat("a", 32)}
	result, err := (frontend.Frontend{AllowDuplicateKeys: true}).Load(context.Background(), request)
	if err != nil || result.ChildLoader == nil {
		t.Fatalf("parent diagnostics=%+v err=%v", result.Diagnostics, err)
	}
	bridge, ok := result.Workflow.Job("bridge")
	if !ok || bridge.Trigger == nil || bridge.Trigger.Source == nil {
		t.Fatal("missing dynamic child")
	}
	child, err := result.ChildLoader.LoadChild(context.Background(), *bridge.Trigger.Source, bridge.Trigger.RunID, []engine.ChildSourceFile{
		{Source: bridge.Trigger.Source.Artifacts[0], Data: []byte("job:\n  script: echo old\n  script: echo new\n")},
	})
	if err != nil || len(child.Diagnostics) != 0 || child.Workflow.Len() != 1 {
		t.Fatalf("child diagnostics=%+v err=%v", child.Diagnostics, err)
	}
	job, _ := child.Workflow.Job("job")
	if !strings.Contains(strings.Join(job.Action.Args, " "), "echo new") {
		t.Fatalf("child did not use last script: %#v", job.Action)
	}
}

func TestDynamicChildSharesConfiguredSourceLimit(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `generate:
  script: echo generate
  artifacts:
    paths: [child.yml]
bridge:
  needs: [generate]
  trigger:
    include:
      - artifact: child.yml
        job: generate
`)
	request := engine.LoadRequest{Workspace: root, File: ".gitlab-ci.yml", RunID: strings.Repeat("a", 32)}
	for _, limit := range []int{1, 2} {
		result, err := (frontend.Frontend{MaxSourceFiles: limit}).Load(context.Background(), request)
		if err != nil || len(result.Diagnostics) != 0 || result.ChildLoader == nil {
			t.Fatalf("limit %d parent diagnostics=%+v err=%v", limit, result.Diagnostics, err)
		}
		bridge, _ := result.Workflow.Job("bridge")
		child, err := result.ChildLoader.LoadChild(context.Background(), *bridge.Trigger.Source, bridge.Trigger.RunID, []engine.ChildSourceFile{
			{Source: bridge.Trigger.Source.Artifacts[0], Data: []byte("job: {script: echo child}\n")},
		})
		if limit == 1 {
			if err == nil || !strings.Contains(err.Error(), "exceeds 1 source files") {
				t.Fatalf("limit %d child err=%v", limit, err)
			}
		} else if err != nil || len(child.Diagnostics) != 0 || child.Workflow.Len() != 1 {
			t.Fatalf("limit %d child diagnostics=%+v err=%v", limit, child.Diagnostics, err)
		}
	}
}

func TestDynamicChildInheritsExtendsLimit(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", "generate:\n  script: echo generate\n  artifacts: {paths: [child.yml]}\nbridge:\n  needs: [generate]\n  trigger:\n    include:\n      - artifact: child.yml\n        job: generate\n")
	request := engine.LoadRequest{Workspace: root, File: ".gitlab-ci.yml", RunID: strings.Repeat("a", 32)}
	for _, limit := range []int{1, 2} {
		result, err := (frontend.Frontend{MaxExtendsDepth: limit}).Load(context.Background(), request)
		if err != nil || len(result.Diagnostics) != 0 || result.ChildLoader == nil {
			t.Fatalf("parent diagnostics=%+v err=%v", result.Diagnostics, err)
		}
		bridge, _ := result.Workflow.Job("bridge")
		child, err := result.ChildLoader.LoadChild(context.Background(), *bridge.Trigger.Source, bridge.Trigger.RunID, []engine.ChildSourceFile{
			{Source: bridge.Trigger.Source.Artifacts[0], Data: []byte(extendsChain(2))},
		})
		if err != nil {
			t.Fatal(err)
		}
		if limit == 1 && (len(child.Diagnostics) == 0 || !strings.Contains(child.Diagnostics[0].Message, "exceeds extends depth 1")) {
			t.Fatalf("limit %d diagnostics=%#v", limit, child.Diagnostics)
		}
		if limit == 2 && len(child.Diagnostics) != 0 {
			t.Fatalf("limit %d diagnostics=%#v", limit, child.Diagnostics)
		}
	}
}

func TestDynamicChildMergedKeywordLocation(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `generate:
  script: echo generate
  artifacts:
    paths: [child.yml]
bridge:
  needs: [generate]
  trigger:
    include:
      - local: first.yml
      - artifact: child.yml
        job: generate
`)
	write(t, root, "first.yml", "job:\n  tags: true\n  script: echo ok\n")
	result := loadWithRequest(t, root, engine.LoadRequest{RunID: strings.Repeat("a", 32)})
	if result.ChildLoader == nil {
		t.Fatalf("missing child loader: %#v", result.Diagnostics)
	}

	bridge, ok := result.Workflow.Job("bridge")
	if !ok || bridge.Trigger == nil || bridge.Trigger.Source == nil {
		t.Fatalf("missing deferred trigger: %#v", result.Diagnostics)
	}
	child, err := result.ChildLoader.LoadChild(context.Background(), *bridge.Trigger.Source, bridge.Trigger.RunID, []engine.ChildSourceFile{
		{Source: bridge.Trigger.Source.Artifacts[0], Data: []byte("job:\n  retry: 1\n")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(child.Diagnostics) != 1 || child.Diagnostics[0].Source != canonicalPath(t, filepath.Join(root, "first.yml")) ||
		child.Diagnostics[0].Line != 2 || child.Diagnostics[0].Column != 3 {
		t.Fatalf("child diagnostics: %#v", child.Diagnostics)
	}
}

func TestDynamicChildDefersCompilationAndChecksAncestorArtifacts(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `generate:
  script: echo generate
  artifacts:
    paths: [child.yml, marker]
bridge:
  needs: [generate]
  variables:
    PARENT: $CI_PIPELINE_ID
  trigger:
    include:
      - artifact: child.yml
        job: generate
    strategy: mirror
`)
	parentID := strings.Repeat("a", 32)
	result := loadWithRequest(t, root, engine.LoadRequest{RunID: parentID})
	if result.Workflow.Len() != 2 || result.ChildLoader == nil {
		t.Fatalf("dynamic parent: %#v", result.Diagnostics)
	}
	bridge, _ := result.Workflow.Job("bridge")
	if bridge.Trigger.Workflow != nil || bridge.Trigger.Source == nil {
		t.Fatal("dynamic child was not deferred")
	}
	child, err := result.ChildLoader.LoadChild(context.Background(), *bridge.Trigger.Source, bridge.Trigger.RunID, []engine.ChildSourceFile{
		{Source: bridge.Trigger.Source.Artifacts[0], Data: []byte(`child:
  needs:
    - pipeline: $PARENT
      job: generate
  script: cat marker
`)},
	})
	if err != nil || child.Workflow.Len() != 1 {
		t.Fatalf("child=%#v err=%v", child.Diagnostics, err)
	}
	job, _ := child.Workflow.Job("child")
	if job.Artifacts == nil || len(job.Artifacts.Upstream) != 1 || job.Artifacts.Upstream[0].RunID != parentID {
		t.Fatalf("ancestor artifacts were lost: %#v", job.Artifacts)
	}
}

func TestDynamicChildRejectsUnorderedAndInvalidSources(t *testing.T) {
	for _, source := range []string{
		"artifact: child.yml\n        job: missing",
		"artifact: ../child.yml\n        job: generate",
	} {
		t.Run(source, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", `generate:
  script: echo generate
  artifacts:
    paths: [child.yml]
bridge:
  trigger:
    include:
      - `+source+"\n")
			result := load(t, root, ".gitlab-ci.yml")
			found := false
			for _, item := range result.Diagnostics {
				found = found || item.Severity == workflow.SeverityError
			}
			if !found {
				t.Fatalf("accepted invalid child source: %#v", result)
			}
		})
	}
}
