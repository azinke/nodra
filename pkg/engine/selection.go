package engine

import (
	"fmt"
	"path"
	"regexp"
	"sort"

	"github.com/azinke/nodra/pkg/workflow"
)

// selectJobs forms a union of the explicit names, stages and patterns, then
// intersects it with any descendant/ancestor ranges. Dependency closure is
// applied last: range boundaries never silently remove required prerequisites.
func selectJobs(request PlanRequest, jobs []workflow.Job) (map[string]struct{}, []workflow.Diagnostic) {
	selected := make(map[string]struct{}, len(jobs))
	unfiltered := len(request.Jobs)+len(request.Stages)+len(request.JobPatterns)+len(request.JobRegexps) == 0
	if unfiltered && len(request.From)+len(request.Until)+len(request.ExcludeJobs)+len(request.BackendOverrides) == 0 {
		for _, job := range jobs {
			selected[job.ID] = struct{}{}
		}
		return selected, nil
	}
	byID := make(map[string]*workflow.Job, len(jobs))
	var dependents map[string][]string
	if len(request.From) != 0 {
		dependents = make(map[string][]string)
	}
	for index := range jobs {
		job := &jobs[index]
		byID[job.ID] = job
		if dependents != nil {
			for _, dep := range job.Dependencies {
				dependents[dep.JobID] = append(dependents[dep.JobID], job.ID)
			}
		}
	}
	var diagnostics []workflow.Diagnostic
	addError := func(code, message, id string) {
		diagnostics = append(diagnostics, errorDiagnostic(code, message, id))
	}
	seen := make(map[string]bool)
	for _, id := range request.Jobs {
		if seen[id] {
			addError("plan.job.duplicate", fmt.Sprintf("job %q was selected more than once", id), id)
		} else if _, exists := byID[id]; !exists {
			addError("plan.job.missing", fmt.Sprintf("selected job %q does not exist", id), id)
		} else {
			selected[id] = struct{}{}
		}
		seen[id] = true
	}
	for _, stage := range request.Stages {
		matched := false
		for _, job := range jobs {
			if job.Group != nil && job.Group.Name == stage {
				selected[job.ID], matched = struct{}{}, true
			}
		}
		if !matched {
			addError("plan.stage.missing", fmt.Sprintf("selected stage %q does not exist", stage), "")
		}
	}
	for _, pattern := range request.JobPatterns {
		matched := false
		for _, job := range jobs {
			ok, err := path.Match(pattern, job.ID)
			if err != nil {
				addError("plan.pattern.invalid", fmt.Sprintf("invalid job pattern %q: %v", pattern, err), "")
				matched = true
				break
			}
			if ok {
				selected[job.ID], matched = struct{}{}, true
			}
		}
		if !matched {
			addError("plan.pattern.empty", fmt.Sprintf("job pattern %q matches no jobs", pattern), "")
		}
	}
	for _, pattern := range request.JobRegexps {
		expression, err := regexp.Compile(pattern)
		if err != nil {
			addError("plan.regex.invalid", fmt.Sprintf("invalid job regular expression %q: %v", pattern, err), "")
			continue
		}
		matched := false
		for _, job := range jobs {
			if expression.MatchString(job.ID) {
				selected[job.ID], matched = struct{}{}, true
			}
		}
		if !matched {
			addError("plan.regex.empty", fmt.Sprintf("job regular expression %q matches no jobs", pattern), "")
		}
	}
	if unfiltered {
		for _, job := range jobs {
			selected[job.ID] = struct{}{}
		}
	}
	for _, boundary := range []struct {
		name        string
		ids         []string
		descendants bool
	}{{"from", request.From, true}, {"until", request.Until, false}} {
		if len(boundary.ids) == 0 {
			continue
		}
		reachable := make(map[string]bool)
		queue := append([]string(nil), boundary.ids...)
		for _, id := range queue {
			if _, exists := byID[id]; !exists {
				addError("plan.range.missing", fmt.Sprintf("%s job %q does not exist", boundary.name, id), id)
			}
		}
		for head := 0; head < len(queue); head++ {
			id := queue[head]
			if reachable[id] {
				continue
			}
			reachable[id] = true
			if boundary.descendants {
				queue = append(queue, dependents[id]...)
			} else if job := byID[id]; job != nil {
				for _, dep := range job.Dependencies {
					queue = append(queue, dep.JobID)
				}
			}
		}
		for id := range selected {
			if !reachable[id] {
				delete(selected, id)
			}
		}
	}
	excluded := make(map[string]bool)
	for _, id := range request.ExcludeJobs {
		if _, exists := byID[id]; !exists {
			addError("plan.exclude.missing", fmt.Sprintf("excluded job %q does not exist", id), id)
		}
		excluded[id] = true
		delete(selected, id)
	}
	queue := make([]string, 0, len(selected))
	// Stable traversal also makes dependency conflict diagnostics reproducible.
	for _, job := range jobs {
		if _, ok := selected[job.ID]; ok {
			queue = append(queue, job.ID)
		}
	}
	for head := 0; head < len(queue); head++ {
		id := queue[head]
		for _, dependency := range byID[id].Dependencies {
			if excluded[dependency.JobID] {
				addError("plan.exclude.required", fmt.Sprintf("job %q requires excluded dependency %q", id, dependency.JobID), id)
				continue
			}
			if _, exists := byID[dependency.JobID]; !exists {
				continue
			}
			if _, exists := selected[dependency.JobID]; exists {
				continue
			}
			selected[dependency.JobID] = struct{}{}
			queue = append(queue, dependency.JobID)
		}
	}
	if len(selected) == 0 && len(diagnostics) == 0 {
		addError("plan.selection.empty", "job selection matches no jobs", "")
	}
	var unknownOverrides []string
	for id := range request.BackendOverrides {
		if _, exists := byID[id]; !exists {
			unknownOverrides = append(unknownOverrides, id)
		}
	}
	sort.Strings(unknownOverrides)
	for _, id := range unknownOverrides {
		addError("plan.backend_override.job_missing", fmt.Sprintf("backend override refers to unknown job %q", id), id)
	}
	return selected, diagnostics
}
