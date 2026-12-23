package ui

import (
	"fmt"
	"strings"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

type InspectContent struct {
	ID                       string               `json:"id"`
	RunID                    string               `json:"run_id"`
	Job                      engine.JobSnapshot   `json:"job"`
	Status                   engine.JobStatus     `json:"status"`
	Attempt                  engine.AttemptResult `json:"attempt"`
	Artifacts                []ArtifactFile       `json:"artifacts"`
	ArtifactManifestRetained bool                 `json:"artifact_manifest_retained"`
}

// ArtifactFile describes one stored file. The size of a symbolic link is that
// of its target text.
type ArtifactFile struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Symlink bool   `json:"symlink,omitempty"`
}

func (reporter *Reporter) writeInspect(content InspectContent) error {
	var output strings.Builder
	field := func(label string, value any) {
		fmt.Fprintf(&output, "%s: %s\n", label, safeInline(fmt.Sprint(value)))
	}
	field("Job", content.Job.ID)
	field("ID", content.ID)
	field("Run", content.RunID)
	field("Status", strings.ToLower(string(content.Status)))
	field("Attempt", content.Attempt.Number)
	field("Exit code", content.Attempt.ExitCode)
	if content.Attempt.Duration > 0 {
		field("Duration", fmt.Sprintf("%.1fs", content.Attempt.Duration.Seconds()))
	}
	if content.Attempt.FailureKind != "" {
		field("Failure kind", content.Attempt.FailureKind)
	}
	field("Backend", content.Job.Backend)
	if content.Job.RunnerFallback {
		field("Runner fallback", "automatic (runner tags and capabilities are not verified)")
	}
	if content.Job.Image != "" {
		field("Image", content.Job.Image)
	}
	if status := content.Job.PipelineStatus; status != nil {
		field("Upstream pipeline project", status.Project)
	}
	if options := content.Job.ImageOptions; options != nil {
		if options.Platform != "" {
			field("Image platform", options.Platform)
		}
		if options.User != "" {
			field("Image user", options.User)
		}
		if len(options.PullPolicy) > 0 {
			field("Image pull policy", strings.Join(options.PullPolicy, ", "))
		}
		if options.ShellStdin {
			field("Image script input", "stdin")
		}
	}
	if content.Job.Group != nil {
		field("Group", content.Job.Group.Name)
	}
	if content.Job.Description != "" {
		field("Description", content.Job.Description)
	}
	field("Allow failure", content.Job.AllowFailure)
	if len(content.Job.AllowFailureExitCodes) > 0 {
		field("Allowed failure exit codes", content.Job.AllowFailureExitCodes)
	}
	field("Retries", content.Job.Retries)
	if policy := content.Job.RetryPolicy; policy != nil {
		if len(policy.When) > 0 {
			field("Retry on", policy.When)
		}
		if len(policy.ExitCodes) > 0 {
			field("Retry exit codes", policy.ExitCodes)
		}
	}
	if content.Job.Manual {
		field("Manual", true)
	}
	if content.Job.ManualConfirmation != "" {
		field("Confirmation", content.Job.ManualConfirmation)
	}
	if content.Job.Delay > 0 {
		field("Delay", content.Job.Delay)
	}
	if content.Job.Interruptible {
		field("Interruptible", true)
	}
	if len(content.Job.Dependencies) == 0 {
		field("Needs", "none")
	} else {
		output.WriteString("Needs:\n")
		for _, dependency := range content.Job.Dependencies {
			condition := dependency.Condition
			if condition == "" {
				condition = workflow.OnSuccess
			}
			label := safeInline(dependency.JobID) + " (on " + safeInline(string(condition))
			if dependency.Optional {
				label += ", optional"
			}
			if dependency.AnyOf {
				label += ", any of"
			}
			fmt.Fprintf(&output, "  - %s)\n", label)
		}
	}
	field("Log", "nod log show "+content.ID)
	if !content.ArtifactManifestRetained {
		field("Artifact manifest", "unavailable (not published or expired)")
	} else {
		output.WriteString("Artifacts:\n")
		for _, file := range content.Artifacts {
			if file.Symlink {
				fmt.Fprintf(&output, "  - %s (symbolic link)\n", safeInline(file.Path))
				continue
			}
			fmt.Fprintf(&output, "  - %s (%d bytes)\n", safeInline(file.Path), file.Size)
		}
		field("Extract", "nod artifact extract "+content.ID+" --output DIR")
	}
	return writeFull(reporter.options.Stdout, []byte(output.String()))
}
