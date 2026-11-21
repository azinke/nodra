package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestFailedJobsPublishOpaqueReportsIndependentlyOfArtifactWhen(t *testing.T) {
	for _, test := range []struct {
		name         string
		paths        []string
		when         artifact.When
		wantOrdinary bool
	}{
		{name: "report only"},
		{name: "ordinary success condition", paths: []string{"ordinary.txt"}},
		{name: "ordinary failure condition", paths: []string{"ordinary.txt"}, when: artifact.OnFailure, wantOrdinary: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend := scriptBackend{scripts: map[string]func(string, int) (int, error){
				"build": func(root string, _ int) (int, error) {
					writeFile(t, root, "report.xml", "invalid XML preserved as bytes")
					writeFile(t, root, "ordinary.txt", "ordinary")
					return 1, nil
				},
				"inspect": func(root string, _ int) (int, error) {
					data, err := os.ReadFile(filepath.Join(root, "report.xml"))
					if !os.IsNotExist(err) {
						return 1, fmt.Errorf("report-only file downloaded: %q, %v", data, err)
					}
					_, err = os.Stat(filepath.Join(root, "ordinary.txt"))
					if (err == nil) != test.wantOrdinary {
						return 1, fmt.Errorf("ordinary artifact present = %v, want %v", err == nil, test.wantOrdinary)
					}
					return 0, nil
				},
			}}
			runner := newTransferEngine(t, backend, newFakeWorkspaces(t), nil)
			result := runTransfer(t, runner, newWorkflow(t,
				workflow.Job{ID: "build", Action: workflow.Command{Path: "build"},
					Artifacts: &workflow.ArtifactSpec{
						Paths: test.paths, Exclude: []string{"report.xml"}, When: test.when,
						Reports: []artifact.Report{{Type: "junit", Paths: []string{"report.xml"}}},
					}},
				workflow.Job{ID: "inspect", Action: workflow.Command{Path: "inspect"},
					Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.Always}},
					Artifacts:    &workflow.ArtifactSpec{Producers: []string{"build"}}},
			))
			for _, job := range result.Jobs {
				if job.JobID == "inspect" && job.Status != StatusSuccess {
					t.Fatalf("consumer failed: %#v", job)
				}
			}
		})
	}
}
