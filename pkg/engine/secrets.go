package engine

import (
	"context"
	"fmt"
	"sort"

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

func (e *engine) checkSecretGrants(request PlanRequest, jobs, selected []workflow.Job) (map[string]map[string]secret.Ref, []workflow.Diagnostic) {
	grants := make(map[string]map[string]secret.Ref)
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
		_, bindingExists := job.Secrets[grant.Binding]
		if !exists || !bindingExists {
			diagnostics = append(diagnostics, errorDiagnostic("plan.secret.unknown", "secret grant refers to an unknown job or binding", grant.JobID))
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
	for _, job := range jobs {
		for binding := range job.Secrets {
			ref, exists := allJobs[binding]
			if !exists {
				continue
			}
			if grants[job.ID] == nil {
				grants[job.ID] = make(map[string]secret.Ref)
			}
			if _, specific := grants[job.ID][binding]; !specific {
				grants[job.ID][binding] = ref
			}
		}
	}
	for _, job := range selected {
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
	return grants, diagnostics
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
		_, items := e.checkSecretGrants(PlanRequest{SecretGrants: request.ChildSecretGrants[id]}, job.Trigger.Workflow.Jobs(), nil)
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
