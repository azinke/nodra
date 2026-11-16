package gitlab

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

var (
	variableNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	topLevelKeywords    = set(
		"$schema", "stages", "variables", "default", "include", "workflow",
		"image", "before_script", "after_script",
	)
	topLevelExtensions               = set("retry", "timeout")
	defaultKeywords                  = set("image", "before_script", "after_script", "retry", "timeout", "variables")
	needKeywords                     = set("job", "optional", "artifacts")
	knownUnsupportedTopLevelKeywords = set("cache", "services", "spec")
	topLevelSpecialJobs              = set("pages")
	jobKeywords                      = set(
		"script", "stage", "extends", "variables", "before_script", "after_script",
		"image", "needs", "when", "allow_failure", "retry", "timeout", "rules", "inherit", "description",
	)
	knownUnsupportedJobKeywords = set(
		"only", "except", "dependencies", "parallel", "environment", "tags", "services",
		"cache", "artifacts", "resource_group", "interruptible", "trigger", "release",
		"coverage", "dast_configuration", "secrets", "id_tokens", "identity",
		"hooks", "start_in", "pages", "manual_confirmation", "run", "inputs", "publish",
	)
)

func set(names ...string) map[string]bool {
	result := make(map[string]bool, len(names))
	for _, name := range names {
		result[name] = true
	}
	return result
}

func hasKey(values map[string]bool, key string) bool { return values[key] }

func isTopLevelKeyword(config map[string]any, key string) bool {
	if topLevelKeywords[key] {
		return true
	}
	if !topLevelExtensions[key] {
		return false
	}
	switch key {
	case "retry":
		if mapping := configMap(config[key]); mapping != nil {
			for name := range mapping {
				if name != "max" && name != "when" {
					return false
				}
			}
		}
		return true
	case "timeout":
		return config[key] == nil || configMap(config[key]) == nil
	default:
		return false
	}
}

type lowerMetadata struct {
	name      string
	variables []workflow.VariableDefinition
}

func lower(
	config map[string]any,
	workspace string,
	suppliedVariables map[string]string,
	invocation engine.InvocationContext,
	repositoryIndex func() (*repositoryIndex, error),
	globChecks *globCheckBudget,
	shell string,
	metadata *lowerMetadata,
) ([]workflow.Job, []workflow.Diagnostic) {
	for key := range config {
		if isTopLevelKeyword(config, key) {
			if key == "$schema" {
				if _, ok := config[key].(string); !ok {
					return nil, []workflow.Diagnostic{diagnostic("gitlab.schema.invalid", "$schema must be a string", "")}
				}
			}
			continue
		}
		if knownUnsupportedTopLevelKeywords[key] {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.keyword.unsupported", fmt.Sprintf("top-level GitLab keyword %q is not supported", key), "")}
		}
		if topLevelSpecialJobs[key] {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.keyword.unsupported", "top-level pages is a GitLab Pages job whose semantics are not supported", key)}
		}
		if strings.HasPrefix(key, ".") || configMap(config[key]) != nil {
			continue
		}
		return nil, []workflow.Diagnostic{diagnostic("gitlab.keyword.unknown", fmt.Sprintf("unknown top-level GitLab keyword %q", key), "")}
	}

	defaults := configMap(config["default"])
	if config["default"] != nil && defaults == nil {
		return nil, []workflow.Diagnostic{diagnostic("gitlab.default.invalid", "default must be a mapping", "")}
	}
	if defaults == nil {
		defaults = make(map[string]any)
	}
	for _, key := range []string{"image", "before_script", "after_script", "retry", "timeout"} {
		if value, ok := config[key]; ok && isTopLevelKeyword(config, key) {
			if _, exists := defaults[key]; !exists {
				defaults[key] = value
			}
		}
	}
	for key := range defaults {
		if !hasKey(defaultKeywords, key) {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.keyword.default", fmt.Sprintf("default keyword %q is not supported", key), "")}
		}
	}
	if _, err := variables(defaults["variables"], jobScope); err != nil {
		return nil, []workflow.Diagnostic{diagnostic("gitlab.variables.invalid", err.Error(), "")}
	}
	globalVariables, err := variables(config["variables"], globalScope)
	if err != nil {
		return nil, []workflow.Diagnostic{diagnostic("gitlab.variables.invalid", err.Error(), "")}
	}
	for name, entry := range globalVariables {
		if entry.description == "" && len(entry.options) == 0 && !entry.expandSet {
			continue
		}
		definition := workflow.VariableDefinition{Name: name, Description: entry.description, Options: entry.options}
		if entry.expandSet {
			enabled := entry.expand
			definition.Expand = &enabled
		}
		metadata.variables = append(metadata.variables, definition)
	}
	sort.Slice(metadata.variables, func(i, j int) bool { return metadata.variables[i].Name < metadata.variables[j].Name })
	supplied := make(map[string]variable, len(suppliedVariables))
	for key, value := range suppliedVariables {
		supplied[key] = variable{value: value, expand: true}
	}
	stages, err := stages(config["stages"])
	if err != nil {
		return nil, []workflow.Diagnostic{diagnostic("gitlab.stages.invalid", err.Error(), "")}
	}
	if err := validateWorkflow(config["workflow"]); err != nil {
		return nil, []workflow.Diagnostic{diagnostic("gitlab.workflow.invalid", err.Error(), "")}
	}

	rawJobs := make(map[string]map[string]any)
	for name, value := range config {
		if isTopLevelKeyword(config, name) {
			continue
		}
		job := configMap(value)
		if job == nil {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.job.invalid", fmt.Sprintf("job %q must be a mapping", name), name)}
		}
		for key := range job {
			if !jobKeywords[key] && !knownUnsupportedJobKeywords[key] {
				return nil, []workflow.Diagnostic{diagnostic("gitlab.keyword.unknown", fmt.Sprintf("unknown keyword %q in job %q", key, name), name)}
			}
			if knownUnsupportedJobKeywords[key] {
				return nil, []workflow.Diagnostic{diagnostic("gitlab.keyword.unsupported", fmt.Sprintf("job keyword %q is not supported in this milestone", key), name)}
			}
		}
		rawJobs[name] = job
	}
	if len(rawJobs) == 0 {
		return nil, []workflow.Diagnostic{diagnostic("gitlab.jobs.empty", "configuration does not define any jobs", "")}
	}

	resolved := make(map[string]map[string]any, len(rawJobs))
	for name := range rawJobs {
		job, err := resolveJob(name, rawJobs, resolved, make(map[string]bool), 0)
		if err != nil {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.extends.invalid", err.Error(), name)}
		}
		resolved[name] = job
	}
	names := make([]string, 0, len(rawJobs))
	for name := range rawJobs {
		names = append(names, name)
	}
	sort.Strings(names)

	workflowVariables := cloneVariables(globalVariables)
	for key, value := range supplied {
		workflowVariables[key] = value
	}
	workflowEnv := rawVariables(workflowVariables)
	if value := configMap(config["workflow"]); value != nil {
		if rules, exists := value["rules"]; exists {
			matched, ruleVariables, err := evaluateRules(rules.([]any), workflowEnv, workspace, invocation, repositoryIndex, globChecks)
			if err != nil {
				return nil, []workflow.Diagnostic{diagnostic("gitlab.workflow.rules", err.Error(), "")}
			}
			if !matched {
				return nil, []workflow.Diagnostic{diagnostic("gitlab.workflow.excluded", "workflow rules exclude this pipeline", "")}
			}
			for key, variable := range ruleVariables {
				workflowVariables[key] = variable
			}
			for key, variable := range supplied {
				workflowVariables[key] = variable
			}
		}
		if name, ok := value["name"].(string); ok {
			workflowEnv, err = resolveVariables(workflowVariables, false)
			if err != nil {
				return nil, []workflow.Diagnostic{diagnostic("gitlab.variables.invalid", err.Error(), "")}
			}
			expanded, err := expandWorkflowName(name, workflowEnv)
			if err != nil {
				return nil, []workflow.Diagnostic{diagnostic("gitlab.workflow.invalid", err.Error(), "")}
			}
			name = strings.TrimSpace(expanded)
			for index, offset := 0, 0; offset < len(name); index++ {
				if index == 255 {
					name = name[:offset]
					break
				}
				_, width := utf8.DecodeRuneInString(name[offset:])
				offset += width
			}
			metadata.name = name
		}
	}

	stageIndex := make(map[string]int, len(stages))
	for i, name := range stages {
		stageIndex[name] = i
	}
	var included []workflow.Job
	includedNames := make(map[string]bool)
	jobRules := make(map[string]ruleResult)
	for _, name := range names {
		if strings.HasPrefix(name, ".") {
			continue
		}
		resolvedJob := resolved[name]
		if err := validateInheritance(resolvedJob["inherit"]); err != nil {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.inherit.invalid", err.Error(), name)}
		}
		applyDefaults(resolvedJob, defaults, resolvedJob["inherit"])
		jobVariables, err := variables(resolvedJob["variables"], jobScope)
		if err != nil {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.variables.invalid", err.Error(), name)}
		}
		description := ""
		if raw, exists := resolvedJob["description"]; exists {
			var ok bool
			description, ok = raw.(string)
			if !ok || utf8.RuneCountInString(description) > 128 {
				return nil, []workflow.Diagnostic{diagnostic("gitlab.job.invalid", "description must be a string of at most 128 characters", name)}
			}
			if strings.TrimSpace(description) == "" {
				description = ""
			}
		}
		jobDefinitions := cloneVariables(workflowVariables)
		if !inheritsVariables(resolvedJob["inherit"]) {
			jobDefinitions = make(map[string]variable)
		} else if inherited, ok := inheritedVariableNames(resolvedJob["inherit"]); ok {
			filtered := make(map[string]variable, len(inherited))
			for key := range inherited {
				if value, exists := jobDefinitions[key]; exists {
					filtered[key] = value
				}
			}
			jobDefinitions = filtered
		}
		for key, value := range jobVariables {
			jobDefinitions[key] = value
		}
		for key, value := range supplied {
			jobDefinitions[key] = value
		}
		stage := "test"
		if value, ok := resolvedJob["stage"].(string); ok {
			stage = value
		}
		if _, ok := stageIndex[stage]; !ok {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.stage.unknown", fmt.Sprintf("job uses undefined stage %q", stage), name)}
		}
		if _, exists := jobDefinitions["CI_JOB_NAME"]; !exists {
			jobDefinitions["CI_JOB_NAME"] = variable{value: name, expand: false}
		}
		if _, exists := jobDefinitions["CI_JOB_STAGE"]; !exists {
			jobDefinitions["CI_JOB_STAGE"] = variable{value: stage, expand: false}
		}
		env := rawVariables(jobDefinitions)
		when, allowFailure, includedByRules, ruleVars, ruleNeeds, ruleNeedsSet, err := jobPolicy(resolvedJob, env, workspace, invocation, repositoryIndex, globChecks)
		if err != nil {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.rules.invalid", err.Error(), name)}
		}
		if !includedByRules || when == "never" {
			continue
		}
		if len(ruleVars) > 0 {
			for key, value := range ruleVars {
				jobDefinitions[key] = value
			}
			for key, value := range supplied {
				jobDefinitions[key] = value
			}
		}
		if resolvedJob["image"] != nil {
			jobDefinitions["CI_PROJECT_DIR"] = variable{value: "/workspace", expand: false}
		} else if _, exists := jobDefinitions["CI_PROJECT_DIR"]; !exists {
			jobDefinitions["CI_PROJECT_DIR"] = variable{value: workspace, expand: false}
		}
		env, err = expandVariables(jobDefinitions)
		if err != nil {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.variables.invalid", err.Error(), name)}
		}
		if when != "on_success" && when != "on_failure" && when != "always" && when != "manual" {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.when.unsupported", fmt.Sprintf("when: %q is not supported", when), name)}
		}
		command, err := lowerCommand(resolvedJob, defaults, env, workspace, shell)
		if err != nil {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.job.invalid", err.Error(), name)}
		}
		if _, exists := command.Env["CI_PROJECT_DIR"]; !exists {
			command.Env["CI_PROJECT_DIR"] = workspace
		}
		if _, exists := command.Env["CI_JOB_NAME"]; !exists {
			command.Env["CI_JOB_NAME"] = name
		}
		if _, exists := command.Env["CI_JOB_STAGE"]; !exists {
			command.Env["CI_JOB_STAGE"] = stage
		}
		if command.Image != "" {
			command.Env["CI_PROJECT_DIR"] = "/workspace"
			command.Env["CI_JOB_IMAGE"] = command.Image
		}
		retries, err := retryCount(resolvedJob["retry"])
		if err != nil {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.retry.invalid", err.Error(), name)}
		}
		timeout, err := timeoutValue(resolvedJob["timeout"])
		if err != nil {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.timeout.invalid", err.Error(), name)}
		}
		command.Timeout = timeout
		included = append(included, workflow.Job{
			ID: name, Action: command, Group: &workflow.Group{Name: stage, Order: stageIndex[stage]},
			Description:  description,
			AllowFailure: allowFailure, Manual: when == "manual",
			Retries: retries,
		})
		includedNames[name] = true
		jobRules[name] = ruleResult{when: when, needs: ruleNeeds, needsSet: ruleNeedsSet}
	}

	hasRegularStageJob := false
	for _, job := range included {
		stage := "test"
		if value, ok := resolved[job.ID]["stage"].(string); ok {
			stage = value
		}
		if stage != ".pre" && stage != ".post" {
			hasRegularStageJob = true
			break
		}
	}
	if len(included) > 0 && !hasRegularStageJob {
		return nil, []workflow.Diagnostic{diagnostic("gitlab.stages.edge_only", "pipelines containing only .pre or .post jobs do not run", "")}
	}

	for i := range included {
		job := &included[i]
		when := jobRules[job.ID].when
		raw := resolved[job.ID]
		needsValue := raw["needs"]
		if rawNeeds, exists := raw["needs"]; exists && rawNeeds == nil {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.needs.invalid", "needs must be a list", job.ID)}
		}
		if rule := jobRules[job.ID]; rule.needsSet {
			needsValue = rule.needs
		}
		needs, present, err := needs(needsValue)
		if err != nil {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.needs.invalid", err.Error(), job.ID)}
		}
		if present {
			for _, need := range needs {
				if _, exists := rawJobs[need.job]; !exists {
					if need.optional {
						continue
					}
					return nil, []workflow.Diagnostic{diagnostic("gitlab.needs.missing", fmt.Sprintf("needed job %q does not exist", need.job), job.ID)}
				}
				if !includedNames[need.job] {
					if !need.optional {
						return nil, []workflow.Diagnostic{diagnostic("gitlab.needs.excluded", fmt.Sprintf("needed job %q is excluded by its rules; mark the need optional to continue", need.job), job.ID)}
					}
					continue
				}
				targetStage := "test"
				if value, ok := resolved[need.job]["stage"].(string); ok {
					targetStage = value
				}
				jobStage := "test"
				if value, ok := raw["stage"].(string); ok {
					jobStage = value
				}
				if stageIndex[targetStage] > stageIndex[jobStage] {
					return nil, []workflow.Diagnostic{diagnostic("gitlab.needs.stage", fmt.Sprintf("job cannot need later-stage job %q", need.job), job.ID)}
				}
				job.Dependencies = append(job.Dependencies, workflow.Dependency{
					JobID: need.job, Condition: conditionFor(when), Optional: need.optional,
					AnyOf: when == "on_failure",
				})
			}
			if when == "on_failure" && len(job.Dependencies) == 0 {
				return nil, []workflow.Diagnostic{diagnostic("gitlab.when.dependencies", "when: on_failure requires at least one dependency", job.ID)}
			}
			continue
		}
		jobStage := "test"
		if value, ok := raw["stage"].(string); ok {
			jobStage = value
		}
		jobStageIndex := stageIndex[jobStage]
		for _, earlier := range included {
			if earlier.ID == job.ID {
				continue
			}
			earlierStage := "test"
			if value, ok := resolved[earlier.ID]["stage"].(string); ok {
				earlierStage = value
			}
			if stageIndex[earlierStage] < jobStageIndex {
				job.Dependencies = append(job.Dependencies, workflow.Dependency{
					JobID: earlier.ID, Condition: conditionFor(when), AnyOf: when == "on_failure",
				})
			}
		}
		if when == "on_failure" && len(job.Dependencies) == 0 {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.when.dependencies", "when: on_failure requires an earlier-stage job", job.ID)}
		}
	}
	return included, nil
}

type ruleResult struct {
	when     string
	needs    any
	needsSet bool
}

func stages(value any) ([]string, error) {
	if value == nil {
		return []string{".pre", "build", "test", "deploy", ".post"}, nil
	}
	names, err := flattenNestedStringList(value, "stages", maxNestedScriptDepth)
	if err != nil {
		return nil, err
	}
	regular := make([]string, 0, len(names))
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if name == ".pre" || name == ".post" {
			continue
		}
		if name == "" || seen[name] {
			return nil, fmt.Errorf("stage names must be non-empty and unique")
		}
		seen[name] = true
		regular = append(regular, name)
	}
	return append(append([]string{".pre"}, regular...), ".post"), nil
}

type need struct {
	job      string
	optional bool
}

func needs(value any) ([]need, bool, error) {
	if value == nil {
		return nil, false, nil
	}
	items, ok := value.([]any)
	if !ok {
		return nil, false, errors.New("needs must be a list")
	}
	if len(items) > 50 {
		return nil, false, errors.New("needs must contain no more than 50 jobs")
	}
	result := make([]need, 0, len(items))
	for _, item := range items {
		switch value := item.(type) {
		case string:
			result = append(result, need{job: value})
		case map[string]any:
			for key := range value {
				if !hasKey(needKeywords, key) {
					return nil, false, fmt.Errorf("needs keyword %q is not supported", key)
				}
			}
			name, ok := value["job"].(string)
			if !ok || name == "" {
				return nil, false, errors.New("needs mapping requires a job name")
			}
			optional := false
			if raw, exists := value["optional"]; exists {
				var ok bool
				optional, ok = raw.(bool)
				if !ok {
					return nil, false, errors.New("needs:optional must be a boolean")
				}
			}
			if artifacts, exists := value["artifacts"]; exists {
				enabled, ok := artifacts.(bool)
				if !ok {
					return nil, false, errors.New("needs:artifacts must be a boolean")
				}
				if enabled {
					return nil, false, errors.New("needs:artifacts requires artifact transfer, which is not yet available")
				}
			}
			result = append(result, need{job: name, optional: optional})
		default:
			return nil, false, errors.New("needs entries must be job names or mappings")
		}
	}
	return result, true, nil
}

func conditionFor(when string) workflow.Condition {
	switch when {
	case "on_failure":
		return workflow.OnFailure
	case "always":
		return workflow.Always
	default:
		return workflow.OnSuccess
	}
}
