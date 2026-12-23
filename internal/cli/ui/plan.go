package ui

import (
	"strconv"

	"github.com/azinke/nodra/pkg/workflow"
)

func (text *textFields) command(label string, command workflow.Command) {
	text.field(label, command.Path)
	indent := text.indent
	text.indent += "  "
	if len(command.Args) > 0 {
		// Quoting keeps individual arguments recognizable without suggesting
		// that the rendered command is a shell script to execute.
		args := make([]string, len(command.Args))
		for index, arg := range command.Args {
			args[index] = strconv.Quote(arg)
		}
		text.list("Arguments", args)
	}
	text.optional("Directory", command.Dir)
	if len(command.Env) > 0 {
		text.stringMap("Environment", command.Env)
	}
	if command.Timeout != 0 {
		text.field("Timeout", command.Timeout)
	}
	text.optional("Image", command.Image)
	if command.UseImageShell {
		text.field("OCI shell", "auto-detected")
	}
	if len(command.ImageEntrypoint) > 0 {
		text.list("Image entrypoint", command.ImageEntrypoint)
	}
	if options := command.ImageOptions; options != nil {
		text.optional("Image platform", options.Platform)
		text.optional("Image user", options.User)
		if len(options.PullPolicy) > 0 {
			text.list("Image pull policy", options.PullPolicy)
		}
		if options.ShellStdin {
			text.field("Image script input", "stdin")
		}
	}
	text.indent = indent
}

func (text *textFields) job(job workflow.Job) {
	text.optional("Description", job.Description)
	text.optional("Skip reason", job.SkipReason)
	if job.Group != nil {
		text.field("Group", job.Group.Name)
		text.field("Group order", job.Group.Order)
	}
	if len(job.Tags) > 0 {
		text.list("Tags", job.Tags)
	}
	if len(job.Requirements) > 0 {
		text.list("Requirements", job.Requirements)
	}
	if status := job.PipelineStatus; status != nil {
		text.field("Upstream pipeline project", status.Project)
		if job.Action.Timeout != 0 {
			text.field("Timeout", job.Action.Timeout)
		}
	} else {
		text.command("Command", job.Action)
	}
	indent := text.indent
	for index, step := range job.Steps {
		text.field("Step", index+1)
		text.indent = indent + "  "
		text.optional("Name", step.Name)
		text.command("Command", step.Command)
		text.indent = indent
	}
	if len(job.Dependencies) == 0 {
		text.field("Needs", "none")
	} else {
		text.WriteString(indent + "Needs:\n")
		for _, dependency := range job.Dependencies {
			text.indent = indent + "  "
			text.field("Job", dependency.JobID)
			text.indent = indent + "    "
			condition := dependency.Condition
			if condition == "" {
				condition = workflow.OnSuccess
			}
			text.field("Condition", string(condition))
			if dependency.Optional {
				text.field("Optional", true)
			}
			if dependency.AnyOf {
				text.field("Any of", true)
			}
		}
		text.indent = indent
	}
	text.field("Allow failure", job.AllowFailure)
	if len(job.AllowFailureExitCodes) > 0 {
		text.list("Allowed failure exit codes", integerStrings(job.AllowFailureExitCodes))
	}
	text.field("Manual", job.Manual)
	text.optional("Manual confirmation", job.ManualConfirmation)
	text.field("Retries", job.Retries)
	if job.RetryPolicy != nil {
		when := make([]string, len(job.RetryPolicy.When))
		for index, kind := range job.RetryPolicy.When {
			when[index] = string(kind)
		}
		text.list("Retry on", when)
		text.list("Retry exit codes", integerStrings(job.RetryPolicy.ExitCodes))
	}
	if job.Delay != 0 {
		text.field("Delay", job.Delay)
	}
	text.optional("Resource group", job.ResourceGroup)
	text.field("Interruptible", job.Interruptible)
	if len(job.Secrets) > 0 {
		text.stringMap("Secret bindings", job.Secrets)
	}
	text.optional("Coverage", job.Coverage)
	if job.Environment != nil {
		text.field("Environment", job.Environment.Name)
		text.indent = indent + "  "
		text.optional("URL", job.Environment.URL)
		text.optional("Action", job.Environment.Action)
		text.optional("Deployment tier", job.Environment.DeploymentTier)
		text.optional("On stop", job.Environment.OnStop)
		if job.Environment.AutoStopIn != 0 {
			text.field("Auto stop in", job.Environment.AutoStopIn)
		}
		text.indent = indent
	}
	if job.Pages != nil {
		text.field("Pages publish", job.Pages.Publish)
		text.optional("Pages path prefix", job.Pages.PathPrefix)
		text.field("Pages expire in", job.Pages.ExpireIn)
	}
	if job.Hooks != nil {
		stages := []struct {
			label string
			hooks []workflow.Command
		}{
			{"Pre-get-sources hook", job.Hooks.PreGetSources},
			{"Post-get-sources hook", job.Hooks.PostGetSources},
			{"Pre-build hook", job.Hooks.PreBuild},
			{"Post-build hook", job.Hooks.PostBuild},
		}
		for _, stage := range stages {
			for index, command := range stage.hooks {
				text.field(stage.label, index+1)
				text.indent = indent + "  "
				text.command("Command", command)
				text.indent = indent
			}
		}
	}
	if spec := job.Artifacts; spec != nil {
		text.WriteString(indent + "Artifacts:\n")
		text.indent = indent + "  "
		text.list("Paths", spec.Paths)
		text.list("Exclude", spec.Exclude)
		text.optional("When", string(spec.When))
		text.list("Producers", spec.Producers)
		for _, upstream := range spec.Upstream {
			text.field("Upstream run", upstream.RunID)
			text.field("Upstream job", upstream.JobID)
			text.field("Optional", upstream.Optional)
		}
		for _, source := range spec.Projects {
			text.field("Artifact project", source.Project)
			text.field("Artifact ref", source.Ref)
			text.field("Artifact job", source.JobID)
		}
		text.indent = indent
	}
	for _, cache := range job.Caches {
		text.field("Cache", cache.Key)
		text.indent = indent + "  "
		text.list("Fallback keys", cache.FallbackKeys)
		text.list("Paths", cache.Paths)
		text.optional("Policy", string(cache.Policy))
		text.optional("When", string(cache.When))
		text.indent = indent
	}
	for _, service := range job.Services {
		text.field("Service", service.Image)
		text.indent = indent + "  "
		text.list("Aliases", service.Aliases)
		text.stringMap("Variables", service.Variables)
		text.indent = indent
	}
	if trigger := job.Trigger; trigger != nil {
		text.WriteString(indent + "Trigger:\n")
		text.indent = indent + "  "
		text.optional("Strategy", trigger.Strategy)
		text.optional("Run", trigger.RunID)
		if trigger.Workflow != nil {
			child := trigger.Workflow
			text.optional("Workflow", child.Name())
			text.variables(child.Variables())
			policies := child.Policies().AutoCancel
			text.optional("Auto cancel on new commit", string(policies.OnNewCommit))
			text.optional("Auto cancel on job failure", string(policies.OnJobFailure))
			text.field("Jobs", child.Len())
			for _, childJob := range child.Jobs() {
				text.indent = indent + "    "
				text.field("Job", childJob.ID)
				text.indent = indent + "      "
				text.job(childJob)
			}
		}
		text.indent = indent
	}
}

func integerStrings(values []int) []string {
	result := make([]string, len(values))
	for index, value := range values {
		result[index] = strconv.Itoa(value)
	}
	return result
}
