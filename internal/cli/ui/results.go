package ui

import (
	"fmt"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/internal/runnerpool"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

// Result fields are declared alphabetically by JSON key, matching the key
// order of the map-based results that preceded these types.
type ValidationResult struct {
	Jobs      int                           `json:"jobs"`
	Name      string                        `json:"name,omitempty"`
	Sources   []engine.Source               `json:"sources"`
	Valid     bool                          `json:"valid"`
	Variables []workflow.VariableDefinition `json:"variables,omitempty"`
}

type PlannedJob struct {
	Job           workflow.Job     `json:"job"`
	Backend       string           `json:"backend"`
	Runner        string           `json:"runner,omitempty"`
	Status        engine.JobStatus `json:"status,omitempty"`
	BlockedReason string           `json:"blocked_reason,omitempty"`
	Executor      string           `json:"executor,omitempty"`
	Pool          string           `json:"pool,omitempty"`
}

type PlanResult struct {
	Explanations []engine.JobExplanation       `json:"explanations,omitempty"`
	Jobs         []PlannedJob                  `json:"jobs"`
	Name         string                        `json:"name,omitempty"`
	Sources      []engine.Source               `json:"sources"`
	Variables    []workflow.VariableDefinition `json:"variables,omitempty"`
}

type PlanNamesResult struct {
	Jobs []PlannedJobName `json:"jobs"`
}

type PlannedJobName struct {
	Name  string `json:"name"`
	Stage string `json:"stage,omitempty"`
}

type ConfigShow struct {
	Settings           settings.Settings  `json:"settings"`
	Sources            *map[string]string `json:"sources,omitempty"`
	Files              map[string]string  `json:"files,omitempty"`
	EnvironmentSources map[string]string  `json:"environment_sources,omitempty"`
	UserOnly           bool               `json:"user_only,omitempty"`
}

type ConfigSet struct {
	Effective      bool   `json:"effective"`
	EffectiveValue *any   `json:"effective_value,omitempty"`
	Key            string `json:"key"`
	Updated        string `json:"updated"`
	Value          string `json:"value"`
	UserOnly       bool   `json:"user_only,omitempty"`
}

type ConfigRemoved struct {
	Key      string `json:"key"`
	Removed  bool   `json:"removed"`
	UserOnly bool   `json:"user_only,omitempty"`
}

type SecretStored struct {
	Name   string `json:"name"`
	Scope  string `json:"scope"`
	Stored bool   `json:"stored"`
}

type SecretRemoved struct {
	Name     string `json:"name"`
	Removed  bool   `json:"removed"`
	Scope    string `json:"scope"`
	NotFound bool   `json:"-"`
}

type SecretIdentifier struct {
	Name string `json:"name"`
}

type SecretList struct {
	Scope   string             `json:"scope"`
	Secrets []SecretIdentifier `json:"secrets"`
}

type RunnerLeases struct {
	Leases []runnerpool.Record `json:"leases"`
}

type RunnerRecovered struct {
	Recovered string `json:"recovered"`
}

type CacheRemoved struct {
	Key      string `json:"key"`
	Removed  bool   `json:"removed"`
	Canceled bool   `json:"-"`
}

type WorkspacePrune struct {
	KeptWorkspaces int      `json:"kept_workspaces"`
	RemovedRuns    []string `json:"removed_runs"`
}

type VersionResult struct {
	ApplicationVersion string `json:"application_version"`
	SchemaVersion      int    `json:"schema_version"`
}

// textFields uses fixed indentation, never widths derived from user values.
type textFields struct {
	strings.Builder
	indent string
}

func (text *textFields) field(label string, value any) {
	fmt.Fprintf(&text.Builder, "%s%s: %s\n", text.indent, safeInline(label), safeInline(fmt.Sprint(value)))
}

func (text *textFields) optional(label, value string) {
	if value != "" {
		text.field(label, value)
	}
}

func (text *textFields) list(label string, values []string) {
	if len(values) == 0 {
		text.field(label, "none")
		return
	}
	fmt.Fprintf(&text.Builder, "%s%s:\n", text.indent, safeInline(label))
	for _, value := range values {
		fmt.Fprintf(&text.Builder, "%s  - %s\n", text.indent, safeInline(value))
	}
}

func (text *textFields) stringMap(label string, values map[string]string) {
	if len(values) == 0 {
		text.field(label, "none")
		return
	}
	fmt.Fprintf(&text.Builder, "%s%s:\n", text.indent, safeInline(label))
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		fmt.Fprintf(&text.Builder, "%s  %s: %s\n", text.indent, safeInline(key), safeInline(values[key]))
	}
}

func (text *textFields) sources(sources []engine.Source) {
	if len(sources) == 0 {
		text.field("Sources", "none")
		return
	}
	text.WriteString(text.indent + "Sources:\n")
	for _, source := range sources {
		fmt.Fprintf(&text.Builder, "%s  - %s (digest: %s)\n", text.indent, safeInline(source.Identity), safeInline(source.Digest))
	}
}

func (text *textFields) variables(variables []workflow.VariableDefinition) {
	if len(variables) == 0 {
		return
	}
	text.WriteString(text.indent + "Variables:\n")
	indent := text.indent
	for _, variable := range variables {
		text.indent = indent + "  "
		text.field("Variable", variable.Name)
		text.indent = indent + "    "
		text.optional("Description", variable.Description)
		if len(variable.Options) > 0 {
			text.list("Options", variable.Options)
		}
		if variable.Expand != nil {
			text.field("Expand", *variable.Expand)
		}
	}
	text.indent = indent
}

func (reporter *Reporter) writeResultText(data any) (bool, error) {
	var text textFields
	switch result := data.(type) {
	case ValidationResult:
		text.optional("Workflow", result.Name)
		text.field("Valid", result.Valid)
		text.field("Jobs", result.Jobs)
		text.sources(result.Sources)
		text.variables(result.Variables)
	case PlanResult:
		for _, explanation := range result.Explanations {
			name := explanation.JobID
			if name == "" {
				name = "workflow"
			}
			text.field("Eligibility", name)
			text.indent = "  "
			text.field("Included", explanation.Included)
			text.field("Reason", explanation.Reason)
			text.optional("Source", explanation.Source)
			if len(explanation.MissingVariables) > 0 {
				text.list("Missing variables", explanation.MissingVariables)
			}
			for _, rule := range explanation.Rules {
				text.field(fmt.Sprintf("Rule %d matched", rule.Index), rule.Matched)
				text.optional("  when", rule.When)
				for _, condition := range rule.Conditions {
					text.field("  "+condition.Kind, condition.Matched)
				}
			}
			for _, variable := range explanation.Variables {
				text.field(variable.Name, strings.Join(variable.Sources, " > "))
			}
			text.indent = ""
		}
		text.optional("Workflow", result.Name)
		text.field("Jobs", len(result.Jobs))
		text.sources(result.Sources)
		text.variables(result.Variables)
		if len(result.Jobs) == 0 {
			text.WriteString("No planned jobs\n")
		}
		for _, entry := range result.Jobs {
			text.WriteByte('\n')
			text.field("Job", entry.Job.ID)
			text.indent = "  "
			text.field("Backend", entry.Backend)
			text.optional("Runner", entry.Runner)
			text.optional("Executor", entry.Executor)
			text.optional("Pool", entry.Pool)
			text.optional("Status", string(entry.Status))
			text.optional("Blocked reason", entry.BlockedReason)
			text.job(entry.Job)
			text.indent = ""
		}
	case PlanNamesResult:
		if len(result.Jobs) == 0 {
			text.WriteString("No planned jobs\n")
			break
		}
		table := tabwriter.NewWriter(&text.Builder, 0, 0, 2, ' ', 0)
		if _, err := fmt.Fprintln(table, "JOB\tSTAGE"); err != nil {
			return true, err
		}
		for _, job := range result.Jobs {
			stage := job.Stage
			if stage == "" {
				stage = "-"
			}
			if _, err := fmt.Fprintf(table, "%s\t%s\n", safeInline(job.Name), safeInline(stage)); err != nil {
				return true, err
			}
		}
		if err := table.Flush(); err != nil {
			return true, err
		}
	case ConfigShow:
		text.config(result)
	case ConfigSet:
		fmt.Fprintf(&text.Builder, "Updated %s setting %s: %s\n", safeInline(result.Updated), safeInline(result.Key), safeInline(result.Value))
		label := "Effective"
		if result.UserOnly {
			label = "Effective in user settings"
		}
		text.field(label, result.Effective)
		if result.EffectiveValue != nil {
			text.field("Effective value", *result.EffectiveValue)
		}
	case ConfigRemoved:
		if result.Removed {
			fmt.Fprintf(&text.Builder, "Removed user setting %s\n", safeInline(result.Key))
		} else {
			fmt.Fprintf(&text.Builder, "User setting %s not found\n", safeInline(result.Key))
		}
	case SecretStored:
		action := "Stored"
		if !result.Stored {
			action = "Canceled storing"
		}
		fmt.Fprintf(&text.Builder, "%s secret %s/%s\n", action, safeInline(result.Scope), safeInline(result.Name))
	case SecretRemoved:
		switch {
		case !result.Removed:
			fmt.Fprintf(&text.Builder, "Canceled removing secret %s/%s\n", safeInline(result.Scope), safeInline(result.Name))
		case result.NotFound:
			fmt.Fprintf(&text.Builder, "Secret %s/%s not found; inventory updated\n", safeInline(result.Scope), safeInline(result.Name))
		default:
			fmt.Fprintf(&text.Builder, "Removed secret %s/%s\n", safeInline(result.Scope), safeInline(result.Name))
		}
	case SecretList:
		text.field("Scope", result.Scope)
		if len(result.Secrets) == 0 {
			text.WriteString("No inventoried secrets\n")
		}
		for _, secret := range result.Secrets {
			fmt.Fprintf(&text.Builder, "  - %s\n", safeInline(secret.Name))
		}
	case RunnerLeases:
		if len(result.Leases) == 0 {
			text.WriteString("No runner leases\n")
		}
		for _, lease := range result.Leases {
			text.field("Lease", lease.ID)
			text.indent = "  "
			text.field("Runner", lease.Runner)
			text.field("Concurrency", lease.Concurrency)
			text.field("Pool", lease.Pool)
			text.field("Run", lease.RunID)
			text.field("Job", lease.JobID)
			text.field("Attempt", lease.Attempt)
			text.field("Active", lease.Active)
			text.field("Capacity CPU (millicores)", lease.Capacity.CPU)
			text.field("Capacity memory (bytes)", lease.Capacity.Memory)
			text.field("Reserved CPU (millicores)", lease.Reservation.CPU)
			text.field("Reserved memory (bytes)", lease.Reservation.Memory)
			text.list("Exclusive", lease.Exclusive)
			text.indent = ""
		}
	case RunnerRecovered:
		fmt.Fprintf(&text.Builder, "Recovered runner lease %s\n", safeInline(result.Recovered))
	case CacheRemoved:
		switch {
		case result.Canceled:
			fmt.Fprintf(&text.Builder, "Canceled removing cache %s\n", safeInline(result.Key))
		case !result.Removed:
			fmt.Fprintf(&text.Builder, "Cache %s not found\n", safeInline(result.Key))
		default:
			fmt.Fprintf(&text.Builder, "Removed cache %s\n", safeInline(result.Key))
		}
	case WorkspacePrune:
		if len(result.RemovedRuns) == 0 {
			text.WriteString("No workspace runs removed\n")
		} else {
			text.list("Removed runs", result.RemovedRuns)
		}
		text.field("Kept workspaces", result.KeptWorkspaces)
	case VersionResult:
		fmt.Fprintf(&text.Builder, "nod %s\n", safeInline(result.ApplicationVersion))
		text.field("Schema version", result.SchemaVersion)
	default:
		return false, nil
	}
	return true, writeFull(reporter.options.Stdout, []byte(text.String()))
}
