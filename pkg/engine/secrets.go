package engine

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/workflow"
)

func cloneGrants(source map[string]secret.Ref) map[string]secret.Ref {
	result := make(map[string]secret.Ref, len(source))
	for binding, ref := range source {
		result[binding] = ref
	}
	return result
}

func (e *engine) checkSecretGrants(request PlanRequest, jobs, selected []workflow.Job) (map[string]map[string]secret.Ref, map[string]map[string]bool, []workflow.Diagnostic) {
	grants := make(map[string]map[string]secret.Ref)
	automatic := make(map[string]map[string]bool)
	allJobs := make(map[string]secret.Ref)
	byID := make(map[string]workflow.Job, len(jobs))
	for _, job := range jobs {
		byID[job.ID] = job
	}
	var diagnostics []workflow.Diagnostic
	for _, grant := range request.SecretGrants {
		if grant.JobID == AllJobsSecretGrant {
			if _, ambiguous := byID[AllJobsSecretGrant]; ambiguous {
				diagnostics = append(diagnostics, errorDiagnostic("plan.secret.ambiguous", "all-job secret grants cannot be used with a job named *", grant.JobID))
				continue
			}
			if err := (secret.Ref{Scope: AllJobsSecretGrant, Name: grant.Binding}).Validate(); err != nil {
				diagnostics = append(diagnostics, errorDiagnostic("plan.secret.binding", "invalid all-job secret binding", grant.JobID))
				continue
			}
			if err := grant.Ref.Validate(); err != nil {
				diagnostics = append(diagnostics, errorDiagnostic("plan.secret.reference", "invalid secret grant reference", grant.JobID))
				continue
			}
			if _, duplicate := allJobs[grant.Binding]; duplicate {
				diagnostics = append(diagnostics, errorDiagnostic("plan.secret.duplicate", "duplicate all-job secret grant", grant.JobID))
				continue
			}
			allJobs[grant.Binding] = grant.Ref
			continue
		}
		job, exists := byID[grant.JobID]
		if !exists || job.Trigger != nil || job.PipelineStatus != nil {
			diagnostics = append(diagnostics, errorDiagnostic("plan.secret.unknown", "secret grant refers to an unknown or non-executable job", grant.JobID))
			continue
		}
		if err := (secret.Ref{Scope: "default", Name: grant.Binding}).Validate(); err != nil {
			diagnostics = append(diagnostics, errorDiagnostic("plan.secret.binding", "invalid secret binding", grant.JobID))
			continue
		}
		if err := grant.Ref.Validate(); err != nil {
			diagnostics = append(diagnostics, errorDiagnostic("plan.secret.reference", "invalid secret grant reference", grant.JobID))
			continue
		}
		if grants[grant.JobID] == nil {
			grants[grant.JobID] = make(map[string]secret.Ref)
		}
		if _, duplicate := grants[grant.JobID][grant.Binding]; duplicate {
			diagnostics = append(diagnostics, errorDiagnostic("plan.secret.duplicate", "duplicate secret grant", grant.JobID))
		}
		grants[grant.JobID][grant.Binding] = grant.Ref
	}
	for i := range selected {
		job := &selected[i]
		if job.Trigger == nil && job.PipelineStatus == nil {
			if grants[job.ID] == nil {
				grants[job.ID] = make(map[string]secret.Ref)
			}
			for binding, ref := range allJobs {
				if _, specific := grants[job.ID][binding]; !specific {
					grants[job.ID][binding] = ref
				}
			}
			jobCopy := cloneWorkflowJob(*job)
			*job = jobCopy
			automaticNames := make(map[string]bool)
			for _, binding := range sortedGrantBindings(grants[job.ID]) {
				if _, declared := job.Secrets[binding]; declared {
					continue
				}
				if !secret.ValidEnvName(binding) {
					diagnostics = append(diagnostics, errorDiagnostic("plan.secret.environment", fmt.Sprintf("automatic secret binding %q is not a valid environment name; declare its destination explicitly", binding), job.ID))
					continue
				}
				canonical := strings.ToUpper(binding)
				if automaticNames[canonical] {
					diagnostics = append(diagnostics, errorDiagnostic("plan.secret.environment", fmt.Sprintf("automatic secret binding %q conflicts with another grant", binding), job.ID))
					continue
				}
				if environmentHasName(job.Action.Env, binding) || secretDestinationHasName(job.Secrets, binding) || e.variableOverrides[strings.ToUpper(binding)] {
					delete(grants[job.ID], binding)
					continue
				}
				if job.Secrets == nil {
					job.Secrets = make(map[string]string)
				}
				job.Secrets[binding] = binding
				automaticNames[canonical] = true
				if automatic[job.ID] == nil {
					automatic[job.ID] = make(map[string]bool)
				}
				automatic[job.ID][binding] = true
			}
		}
		bindings := sortedBindings(job.Secrets)
		for _, binding := range bindings {
			if _, granted := grants[job.ID][binding]; !granted {
				diagnostics = append(diagnostics, errorDiagnostic("plan.secret.unapproved", fmt.Sprintf("secret binding %q needs an explicit grant", binding), job.ID))
			}
		}
		if len(bindings) > 0 && e.secrets == nil {
			diagnostics = append(diagnostics, errorDiagnostic("plan.secret.provider", "a secret provider is required", job.ID))
		}
	}
	return grants, automatic, diagnostics
}

func sortedGrantBindings(grants map[string]secret.Ref) []string {
	names := make([]string, 0, len(grants))
	for name := range grants {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func environmentHasName(environment map[string]string, name string) bool {
	for key := range environment {
		if strings.EqualFold(key, name) {
			return true
		}
	}
	return false
}

func secretDestinationHasName(bindings map[string]string, name string) bool {
	for _, destination := range bindings {
		if strings.EqualFold(destination, name) {
			return true
		}
	}
	return false
}

func (e *engine) checkChildGrants(request PlanRequest, jobs []workflow.Job) []workflow.Diagnostic {
	byID := make(map[string]workflow.Job, len(jobs))
	for _, job := range jobs {
		byID[job.ID] = job
	}
	keys := make([]string, 0, len(request.ChildSecretGrants))
	for id := range request.ChildSecretGrants {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	var diagnostics []workflow.Diagnostic
	for _, id := range keys {
		job, ok := byID[id]
		if !ok || job.Trigger == nil || job.Trigger.Workflow == nil && job.Trigger.Source == nil {
			diagnostics = append(diagnostics, errorDiagnostic("plan.secret.child_unknown", "child secret grants require a known trigger job", id))
			continue
		}
		if job.Trigger.Source != nil {
			// The authorized names are checked against the child when its
			// artifact-backed workflow becomes available, before execution.
			continue
		}
		_, _, items := e.checkSecretGrants(PlanRequest{SecretGrants: request.ChildSecretGrants[id]}, job.Trigger.Workflow.Jobs(), nil)
		diagnostics = append(diagnostics, items...)
	}
	return diagnostics
}

func sortedBindings(bindings map[string]string) []string {
	names := make([]string, 0, len(bindings))
	for name := range bindings {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (e *engine) resolveSecrets(ctx context.Context, job PlannedJob, registry *redactions) (map[string]secret.Value, error) {
	values := make(map[string]secret.Value, len(job.grants))
	for _, binding := range sortedBindings(job.job.Secrets) {
		if e.secrets == nil {
			return nil, fmt.Errorf("resolve job %q secrets: %w", job.job.ID, secret.ErrUnavailable)
		}
		ref, approved := job.grants[binding]
		if !approved {
			return nil, fmt.Errorf("unapproved secret binding for job %q", job.job.ID)
		}
		value, err := e.secrets.Resolve(ctx, ref)
		if err != nil {
			return nil, fmt.Errorf("resolve secret %s/%s for job %q: %w", ref.Scope, ref.Name, job.job.ID, err)
		}
		if len(value.Reveal()) == 0 {
			return nil, fmt.Errorf("empty secret for job %q: %w", job.job.ID, secret.ErrInvalid)
		}
		registry.add(value.Reveal())
		values[job.job.Secrets[binding]] = value
	}
	return values, nil
}
