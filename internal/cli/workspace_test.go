package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	gitlabfrontend "github.com/azinke/nodra/pkg/frontend/gitlab"
)

func TestContainerPruningMarkerIncludesStepsAndChildren(t *testing.T) {
	for _, test := range []struct {
		name, root, child string
		want              bool
	}{
		{"shell", "job: {script: echo safe}", "", false},
		{"image", "job: {image: alpine, script: echo safe}", "", true},
		{"steps", "job:\n  image: alpine\n  run: [{name: one, script: echo safe}]", "", true},
		{"child", "job: {trigger: {include: child.yml, strategy: mirror}}", "job: {image: alpine, script: echo safe}", true},
		{"child shell", "job: {trigger: {include: child.yml, strategy: mirror}}", "job: {script: echo safe}", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range map[string]string{".gitlab-ci.yml": test.root, "child.yml": test.child} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			loaded, err := (gitlabfrontend.Frontend{}).Load(context.Background(), engine.LoadRequest{File: ".gitlab-ci.yml", Workspace: dir})
			if err != nil || len(loaded.Diagnostics) != 0 {
				t.Fatalf("load: %v, diagnostics=%v", err, loaded.Diagnostics)
			}
			if got := workflowUsesContainers(loaded.Workflow); got != test.want {
				t.Fatalf("container marker = %v, want %v", got, test.want)
			}
		})
	}
}
