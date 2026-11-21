package gitlab

import (
	"errors"
	"fmt"
	"strings"

	"github.com/azinke/nodra/pkg/workflow"
)

// pipelineFrame is a pipeline being compiled. The compiler keeps the frames
// of the current pipeline's ancestry so that needs:pipeline:job references
// resolve to ancestor pipelines.
type pipelineFrame struct {
	jobs    []workflow.Job
	baseIDs map[string]string
	// runID is the engine run identity; empty when the caller supplied none.
	runID string
	// pipelineID is the CI_PIPELINE_ID exposed to the pipeline's jobs.
	pipelineID string
	// trigger is the parent pipeline's job that triggers this pipeline.
	trigger string
	// references are made by descendants to this pipeline's jobs. They are
	// checked once the pipeline's jobs are lowered, because descendants are
	// compiled while their trigger job is lowered.
	references []upstreamReference
}

type upstreamReference struct {
	job      string
	optional bool
	// trigger is this pipeline's job that leads to the consumer's pipeline.
	trigger string
	// at locates the consumer job in its own source.
	at sourceMark
	// consumer is the job ID in the descendant pipeline.
	consumer string
}

// resolveUpstream maps a needs:pipeline:job reference to the run of the
// ancestor pipeline whose CI_PIPELINE_ID equals the expanded pipeline value,
// and records it for checking against that pipeline's jobs. Only the
// pipeline ID that nod assigns identifies a pipeline: an explicitly set
// CI_PIPELINE_ID may be forwarded to descendants and so is not unique.
func (compiler *pipelineCompiler) resolveUpstream(consumer string, reference need, at sourceMark) (workflow.UpstreamProducer, error) {
	current := len(compiler.frames) - 1
	target, exposed := -1, -1
	for index, frame := range compiler.frames {
		if frame.pipelineID == "" || frame.pipelineID != reference.pipeline {
			continue
		}
		exposed = index
		if frame.runID == frame.pipelineID {
			target = index
		}
	}
	switch {
	case exposed < 0:
		return workflow.UpstreamProducer{}, fmt.Errorf("needs:pipeline %q is not the CI_PIPELINE_ID of a parent or other ancestor pipeline; pass it from the trigger job, for example PARENT_PIPELINE_ID: $CI_PIPELINE_ID", reference.pipeline)
	case target < 0 && compiler.frames[exposed].runID == "":
		return workflow.UpstreamProducer{}, fmt.Errorf("needs:pipeline %q requires a run ID for the pipeline", reference.pipeline)
	case target < 0:
		return workflow.UpstreamProducer{}, fmt.Errorf("needs:pipeline %q is an explicitly set CI_PIPELINE_ID; needs:pipeline:job requires the pipeline ID that nod assigns", reference.pipeline)
	case target == current:
		return workflow.UpstreamProducer{}, fmt.Errorf("needs:pipeline %q is the current pipeline; list the job in needs without pipeline", reference.pipeline)
	}
	frame := compiler.frames[target]
	frame.references = append(frame.references, upstreamReference{
		job: reference.job, optional: reference.optional, trigger: compiler.frames[target+1].trigger, at: at, consumer: consumer,
	})
	return workflow.UpstreamProducer{RunID: frame.runID, JobID: reference.job, Optional: reference.optional}, nil
}

// checkReferences validates descendants' references against the lowered
// jobs of this pipeline. A producer must belong to the pipeline unless it
// is optional, must not run in parallel, and must be ordered before the trigger
// job leading to the consumer, so that it finished when the consumer's
// pipeline starts.
func (frame *pipelineFrame) checkReferences(jobs []workflow.Job, baseIDs map[string]string) []workflow.Diagnostic {
	if len(frame.references) == 0 {
		return nil
	}
	byID := make(map[string]workflow.Job, len(jobs))
	for _, job := range jobs {
		byID[job.ID] = job
	}
	var diagnostics []workflow.Diagnostic
	report := func(reference upstreamReference, code, format string, args ...any) {
		diagnostics = append(diagnostics, workflow.Diagnostic{
			Severity: workflow.SeverityError, Code: code, Message: fmt.Sprintf(format, args...), JobID: reference.consumer,
			Source: reference.at.file, Line: reference.at.line, Column: reference.at.column,
		})
	}
	for _, reference := range frame.references {
		if base, exact := baseIDs[reference.job]; exact && base != reference.job || !exact && hasParallelJobs(baseIDs, reference.job) {
			report(reference, "gitlab.needs.invalid", "needs:pipeline job %q of pipeline %s runs in parallel; needs:pipeline:job supports only jobs without parallel", reference.job, frame.pipelineID)
			continue
		}
		if _, included := byID[reference.job]; !included {
			switch {
			case reference.optional:
			case baseIDs[reference.job] != "":
				report(reference, "gitlab.needs.excluded", "needs:pipeline job %q is excluded from pipeline %s by its rules; mark the need optional to continue", reference.job, frame.pipelineID)
			default:
				report(reference, "gitlab.needs.missing", "needs:pipeline job %q does not exist in pipeline %s", reference.job, frame.pipelineID)
			}
			continue
		}
		if !dependsOn(byID, reference.trigger, reference.job) {
			report(reference, "gitlab.needs.order", "needs:pipeline job %q must finish before trigger job %q of pipeline %s starts; put it in an earlier stage or list it in the trigger job's needs", reference.job, reference.trigger, frame.pipelineID)
		}
	}
	return diagnostics
}

// needsPipeline returns the unexpanded needs:pipeline value of a needs
// mapping. Only needs:pipeline:job, which downloads artifacts from an
// ancestor pipeline, is supported.
func needsPipeline(mapping map[string]any) (string, error) {
	raw, exists := mapping["pipeline"]
	if !exists {
		return "", nil
	}
	pipeline, ok := raw.(string)
	if !ok || strings.TrimSpace(pipeline) == "" {
		return "", errors.New("needs:pipeline must be a non-empty pipeline ID")
	}
	if _, hasJob := mapping["job"]; !hasJob {
		return "", errors.New("needs:pipeline without job (mirroring an upstream pipeline status) is not supported")
	}
	return pipeline, nil
}

// linkUpstreamArtifacts lowers a job's needs:pipeline:job references into
// upstream artifact producers. They add no ordering in the job's pipeline:
// like needs: [], a list of only such references starts the job at once.
func linkUpstreamArtifacts(job *workflow.Job, raw map[string]any, references []need, environment map[string]string, metadata *lowerMetadata) (workflow.Diagnostic, bool) {
	fail := func(code, format string, args ...any) (workflow.Diagnostic, bool) {
		return diagnostic(code, fmt.Sprintf(format, args...), job.ID), true
	}
	if job.Trigger != nil {
		return fail("gitlab.needs.invalid", "needs:pipeline:job cannot be used in trigger jobs; use it in the child pipeline's jobs")
	}
	if _, exists := raw["dependencies"]; exists {
		return fail("gitlab.dependencies.invalid", "dependencies cannot be combined with needs:pipeline:job")
	}
	if metadata.upstream == nil {
		return fail("gitlab.needs.invalid", "needs:pipeline:job requires a parent pipeline")
	}
	for _, reference := range references {
		pipeline, err := expandStringBounded(reference.pipeline, environment)
		if err != nil {
			return fail("gitlab.needs.invalid", "needs:pipeline: %v", err)
		}
		if strings.TrimSpace(pipeline) == "" {
			return fail("gitlab.needs.invalid", "needs:pipeline %q expands to an empty pipeline ID", reference.pipeline)
		}
		reference.pipeline = strings.TrimSpace(pipeline)
		producer, err := metadata.upstream(job.ID, reference)
		if err != nil {
			return fail("gitlab.needs.invalid", "%v", err)
		}
		if job.Artifacts == nil {
			job.Artifacts = &workflow.ArtifactSpec{}
		}
		job.Artifacts.Upstream = append(job.Artifacts.Upstream, producer)
	}
	return workflow.Diagnostic{}, false
}

// hasParallelJobs reports whether parallel or parallel:matrix expands name.
func hasParallelJobs(baseIDs map[string]string, name string) bool {
	for id, base := range baseIDs {
		if base == name && id != name {
			return true
		}
	}
	return false
}

// dependsOn reports whether job transitively depends on dependency.
func dependsOn(jobs map[string]workflow.Job, job, dependency string) bool {
	seen := map[string]bool{job: true}
	queue := []string{job}
	for head := 0; head < len(queue); head++ {
		for _, edge := range jobs[queue[head]].Dependencies {
			if edge.JobID == dependency {
				return true
			}
			if !seen[edge.JobID] {
				seen[edge.JobID] = true
				queue = append(queue, edge.JobID)
			}
		}
	}
	return false
}
