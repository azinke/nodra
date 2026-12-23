package gitlab

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/pathglob"
	"github.com/azinke/nodra/pkg/workflow"
)

var (
	variableNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	topLevelKeywords    = set(
		"$schema", "stages", "variables", "default", "include", "workflow",
		"image", "before_script", "after_script", "cache", "services",
	)
	topLevelExtensions               = set("retry", "timeout")
	defaultKeywords                  = set("image", "before_script", "after_script", "retry", "timeout", "variables", "interruptible", "cache", "artifacts", "tags", "hooks", "id_tokens", "services")
	needKeywords                     = set("job", "optional", "artifacts", "pipeline", "parallel", "project", "ref")
	knownUnsupportedTopLevelKeywords = set("spec")
	topLevelSpecialJobs              = set()
	jobKeywords                      = set(
		"script", "stage", "extends", "variables", "before_script", "after_script",
		"image", "needs", "when", "allow_failure", "retry", "timeout", "rules", "inherit", "description", "parallel",
		"resource_group", "interruptible", "start_in", "manual_confirmation",
		"artifacts", "dependencies", "cache",
		"only", "except", "environment", "tags", "trigger", "release",
		"coverage", "dast_configuration", "secrets", "id_tokens", "identity",
		"hooks", "pages", "run", "publish", "services", "inputs",
	)
	knownUnsupportedJobKeywords = set()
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
				if name != "max" && name != "when" && name != "exit_codes" {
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

func validateTopLevelKeywords(config map[string]any, origins map[string]sourceMark) []workflow.Diagnostic {
	for key := range config {
		if isTopLevelKeyword(config, key) {
			if key == "$schema" {
				if _, ok := config[key].(string); !ok {
					return []workflow.Diagnostic{diagnostic("gitlab.schema.invalid", "$schema must be a string", "")}
				}
			}
			continue
		}
		if knownUnsupportedTopLevelKeywords[key] {
			return []workflow.Diagnostic{diagnostic("gitlab.keyword.unsupported", fmt.Sprintf("top-level GitLab keyword %q is not supported", key), "")}
		}
		if topLevelSpecialJobs[key] {
			return []workflow.Diagnostic{diagnostic("gitlab.keyword.unsupported", "top-level pages is a GitLab Pages job whose semantics are not supported", key)}
		}
		if strings.HasPrefix(key, ".") || configMap(config[key]) != nil {
			continue
		}
		item := diagnostic("gitlab.keyword.unknown", fmt.Sprintf("unknown top-level GitLab keyword %q", key), "")
		if mark, ok := origins[key]; ok {
			item.Source, item.Line, item.Column = mark.file, mark.line, mark.column
		}
		return []workflow.Diagnostic{item}
	}
	return nil
}

type resolvedJobs struct {
	raw      map[string]map[string]any
	resolved map[string]map[string]any
	marks    map[string]map[string]sourceMark
	names    []string
}

type workflowLowering struct {
	ruleVariables      map[string]variable
	variables          map[string]variable
	yamlVariables      map[string]variable
	predefinedPipeline map[string]string
	policies           workflow.Policies
}

func resolveJobs(config map[string]any, metadata *lowerMetadata) (*resolvedJobs, []workflow.Diagnostic) {
	rawJobs := make(map[string]map[string]any)
	for name, value := range config {
		if strings.Contains(name, "${{") {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.inputs.invalid", "job inputs cannot be used in job names", name)}
		}
		if isTopLevelKeyword(config, name) {
			if err := validateMatrixExpressionPlacement(value); err != nil {
				return nil, []workflow.Diagnostic{diagnostic("gitlab.matrix.invalid", err.Error(), "")}
			}
			continue
		}
		job := configMap(value)
		if job == nil && !strings.HasPrefix(name, ".") {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.job.invalid", fmt.Sprintf("job %q must be a mapping", name), name)}
		}
		rawJobs[name] = job
	}
	if len(rawJobs) == 0 {
		return nil, []workflow.Diagnostic{diagnostic("gitlab.jobs.empty", "configuration does not define any jobs", "")}
	}

	resolved := make(map[string]map[string]any, len(rawJobs))
	marks := make(map[string]map[string]sourceMark, len(rawJobs))
	resolutionCache := make(map[string]jobResolution, len(rawJobs))
	shared := sharedJobResolutions(rawJobs)
	for name := range rawJobs {
		if strings.HasPrefix(name, ".") {
			continue
		}
		limit := metadata.maxExtendsDepth
		if limit < 1 {
			limit = DefaultMaxExtendsDepth
		}
		job, err := resolveJobWithMarks(name, rawJobs, resolutionCache, shared, make(map[string]bool), 0, limit, metadata.sourceTree)
		if err != nil {
			return nil, []workflow.Diagnostic{diagnosticFromError("gitlab.extends.invalid", err, name)}
		}
		jobMarks := sourceKeywordMarks(job.marks)
		for key := range job.config {
			if !jobKeywords[key] && !knownUnsupportedJobKeywords[key] {
				item := diagnostic("gitlab.keyword.unknown", fmt.Sprintf("unknown keyword %q in job %q", key, name), name)
				return nil, []workflow.Diagnostic{metadata.markKeywordDiagnostic(item, jobMarks, key)}
			}
			if knownUnsupportedJobKeywords[key] {
				item := diagnostic("gitlab.keyword.unsupported", fmt.Sprintf("job keyword %q is not supported in this milestone", key), name)
				return nil, []workflow.Diagnostic{metadata.markKeywordDiagnostic(item, jobMarks, key)}
			}
		}
		if _, err := parseServices(job.config["services"]); err != nil {
			return nil, []workflow.Diagnostic{metadata.markKeywordDiagnostic(diagnostic("gitlab.job.invalid", err.Error(), name), jobMarks, "services")}
		}
		if err := matrixPlacementError(name); err != nil {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.matrix.invalid", err.Error(), name)}
		}
		if err := validateMatrixExpressionPlacement(job.config); err != nil {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.matrix.invalid", err.Error(), name)}
		}
		resolved[name] = job.config
		marks[name] = jobMarks
	}
	names := make([]string, 0, len(rawJobs))
	for name := range rawJobs {
		names = append(names, name)
	}
	sort.Strings(names)

	return &resolvedJobs{raw: rawJobs, resolved: resolved, marks: marks, names: names}, nil
}

func lowerWorkflow(
	config map[string]any,
	globalVariables map[string]variable,
	supplied map[string]variable,
	suppliedVariables map[string]string,
	invocation engine.InvocationContext,
	ruleIndex ruleTreeIndex,
	globChecks *pathglob.Budget,
	metadata *lowerMetadata,
) (*workflowLowering, []workflow.Diagnostic) {
	result := &workflowLowering{
		variables:     cloneVariables(globalVariables),
		yamlVariables: cloneVariables(globalVariables),
	}
	if workflowConfig := configMap(config["workflow"]); workflowConfig != nil {
		if rawAutoCancel, exists := workflowConfig["auto_cancel"]; exists {
			policy, err := autoCancelPolicy(rawAutoCancel, true)
			if err != nil {
				return nil, []workflow.Diagnostic{diagnostic("gitlab.workflow.invalid", err.Error(), "")}
			}
			result.policies.AutoCancel = policy
		}
	}
	for key, value := range supplied {
		result.variables[key] = value
	}
	result.predefinedPipeline = pipelineDefaults(suppliedVariables, metadata.predefined)
	for key, value := range result.predefinedPipeline {
		if _, exists := result.variables[key]; !exists {
			result.variables[key] = variable{value: value, expand: false}
		}
	}
	workflowEnv := rawVariables(result.variables)
	if value := configMap(config["workflow"]); value != nil {
		if rules, exists := value["rules"]; exists {
			var explanation *explanationTrace
			if metadata.explanations != nil {
				explanation = &explanationTrace{JobExplanation: engine.JobExplanation{Source: metadata.origins["workflow"].file}}
			}
			matched, ruleVariables, ruleAutoCancel, err := evaluateRules(rules.([]any), workflowEnv, invocation, ruleIndex, globChecks, explanation)
			if explanation != nil {
				explanation.Included = matched && err == nil
				switch {
				case err != nil:
					explanation.Reason = "workflow eligibility evaluation failed; see diagnostics"
				case len(explanation.Rules) > 0 && explanation.Rules[len(explanation.Rules)-1].Matched:
					rule := explanation.Rules[len(explanation.Rules)-1]
					explanation.Reason = fmt.Sprintf("workflow rule %d matched (when: %s)", rule.Index, rule.When)
				default:
					explanation.Reason = "no workflow rule matched"
				}
				*metadata.explanations = append(*metadata.explanations, explanation.report())
			}
			if err != nil {
				return nil, []workflow.Diagnostic{diagnosticFromError("gitlab.workflow.rules", err, "")}
			}
			if !matched {
				return nil, []workflow.Diagnostic{diagnostic("gitlab.workflow.excluded", "workflow rules exclude this pipeline", "")}
			}
			for key, variable := range ruleVariables {
				result.variables[key] = variable
				result.yamlVariables[key] = variable
			}
			result.ruleVariables = ruleVariables
			for key, variable := range supplied {
				result.variables[key] = variable
			}
			if ruleAutoCancel != nil {
				if result.policies.AutoCancel == (workflow.AutoCancelPolicy{}) {
					result.policies.AutoCancel = workflow.AutoCancelPolicy{
						OnNewCommit:  workflow.AutoCancelConservative,
						OnJobFailure: workflow.AutoCancelOnJobFailureNone,
					}
				}
				if ruleAutoCancel.OnNewCommit != "" {
					result.policies.AutoCancel.OnNewCommit = ruleAutoCancel.OnNewCommit
				}
				if ruleAutoCancel.OnJobFailure != "" {
					result.policies.AutoCancel.OnJobFailure = ruleAutoCancel.OnJobFailure
				}
			}
		}
		if name, ok := value["name"].(string); ok {
			workflowEnv, err := resolveVariables(result.variables, false)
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
	return result, nil
}

type lowerMetadata struct {
	maxExtendsDepth int
	explanations    *[]engine.JobExplanation
	origins         map[string]sourceMark
	sourceTree      *sourceTree
	jobMarks        map[string]map[string]sourceMark
	unlocated       map[string]bool
	name            string
	baseIDs         map[string]string
	variables       []workflow.VariableDefinition
	policies        workflow.Policies
	warnings        []workflow.Diagnostic
	predefined      map[string]string
	jobInputs       map[string]map[string]any
	stepLoader      *sourceLoader
	stepRepository  *RepositoryContext
	remoteRuleIndex func(RepositoryContext) (*repositoryIndex, error)
	localPublish    string
	trigger         func(name string, value any, environment, yamlVariables, pipelineVariables map[string]string) (*workflow.Trigger, error)
	// upstream resolves a needs:pipeline:job reference of job consumer
	// whose pipeline value is already expanded.
	upstream func(consumer string, reference need) (workflow.UpstreamProducer, error)
}

func diagnosticLocationKey(item workflow.Diagnostic) string {
	return item.Code + "\x00" + item.JobID
}

func (metadata *lowerMetadata) markKeywordDiagnostic(item workflow.Diagnostic, marks map[string]sourceMark, keyword string) workflow.Diagnostic {
	if item.Source == "" {
		if mark, ok := marks[keyword]; ok {
			if mark.file == "" {
				if metadata.unlocated == nil {
					metadata.unlocated = make(map[string]bool)
				}
				metadata.unlocated[diagnosticLocationKey(item)] = true
			} else {
				item.Source, item.Line, item.Column = mark.file, mark.line, mark.column
			}
		}
	}
	return item
}

func (metadata *lowerMetadata) jobDiagnostic(code, jobID, keyword string, err error) workflow.Diagnostic {
	item := diagnosticFromError(code, err, jobID)
	var keywordErr *keywordError
	if errors.As(err, &keywordErr) {
		keyword = keywordErr.keyword
	}
	name := jobID
	if base := metadata.baseIDs[jobID]; base != "" {
		name = base
	}
	return metadata.markKeywordDiagnostic(item, metadata.jobMarks[name], keyword)
}

func lower(
	config map[string]any,
	workspace string,
	files fs.FS,
	suppliedVariables map[string]string,
	invocation engine.InvocationContext,
	localIndex func() (*repositoryIndex, error),
	globChecks *pathglob.Budget,
	shell string,
	metadata *lowerMetadata,
) (jobs []workflow.Job, resultDiagnostics []workflow.Diagnostic) {
	var pending []workflow.Diagnostic
	defer func() {
		resultDiagnostics = append(pending, resultDiagnostics...)
	}()
	if diagnostics := validateTopLevelKeywords(config, metadata.origins); len(diagnostics) > 0 {
		return nil, diagnostics
	}

	defaults := configMap(config["default"])
	defaultMarks := sourceKeywordMarks(metadata.sourceTree, "default")
	if defaultMarks == nil {
		defaultMarks = make(map[string]sourceMark)
	}
	if config["default"] != nil && defaults == nil {
		return nil, []workflow.Diagnostic{diagnostic("gitlab.default.invalid", "default must be a mapping", "")}
	}
	if defaults == nil {
		defaults = make(map[string]any)
	}
	if _, err := parseServices(config["services"]); err != nil {
		return nil, []workflow.Diagnostic{diagnostic("gitlab.services.invalid", err.Error(), "")}
	}
	if _, err := parseServices(defaults["services"]); err != nil {
		return nil, []workflow.Diagnostic{metadata.markKeywordDiagnostic(diagnostic("gitlab.default.invalid", err.Error(), ""), defaultMarks, "services")}
	}
	for _, key := range []string{"image", "before_script", "after_script", "retry", "timeout", "interruptible", "cache", "services"} {
		if value, ok := config[key]; ok && isTopLevelKeyword(config, key) {
			if existing, exists := defaults[key]; !exists || key == "services" && existing == nil {
				defaults[key] = value
				if mark, exists := metadata.origins[key]; exists {
					defaultMarks[key] = mark
				} else {
					delete(defaultMarks, key)
				}
			}
		}
	}
	for key := range defaults {
		if !hasKey(defaultKeywords, key) {
			item := diagnostic("gitlab.keyword.default", fmt.Sprintf("default keyword %q is not supported", key), "")
			return nil, []workflow.Diagnostic{metadata.markKeywordDiagnostic(item, defaultMarks, key)}
		}
	}
	if _, err := variables(defaults["variables"], jobScope); err != nil {
		return nil, []workflow.Diagnostic{metadata.markKeywordDiagnostic(diagnostic("gitlab.variables.invalid", err.Error(), ""), defaultMarks, "variables")}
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

	jobSet, diagnostics := resolveJobs(config, metadata)
	if len(diagnostics) > 0 {
		return nil, diagnostics
	}
	rawJobs, resolved, names := jobSet.raw, jobSet.resolved, jobSet.names
	metadata.jobMarks = jobSet.marks
	for name := range metadata.jobInputs {
		if _, exists := resolved[name]; !exists {
			return nil, []workflow.Diagnostic{diagnostic("gitlab.inputs.invalid", fmt.Sprintf("unknown job %q in job input overrides", name), name)}
		}
	}

	ruleIndex := func(project, ref string) (*repositoryIndex, error) {
		if project == "" {
			return localIndex()
		}
		if metadata.remoteRuleIndex == nil {
			return nil, errors.New("rules:exists requires a configured GitLab repository tree resolver")
		}
		return metadata.remoteRuleIndex(RepositoryContext{Project: project, Ref: ref})
	}
	workflowState, diagnostics := lowerWorkflow(
		config, globalVariables, supplied, suppliedVariables,
		invocation, ruleIndex, globChecks, metadata,
	)
	if len(diagnostics) > 0 {
		return nil, diagnostics
	}
	workflowVariables := workflowState.variables
	yamlWorkflowVariables := workflowState.yamlVariables
	predefinedPipeline := workflowState.predefinedPipeline
	workflowPolicies := workflowState.policies

	stageIndex := make(map[string]int, len(stages))
	for i, name := range stages {
		stageIndex[name] = i
	}
	var included []workflow.Job
	baseIDs := make(map[string]string)
	metadata.baseIDs = baseIDs
	jobRules := make(map[string]ruleResult)
	matrixJobs := make(map[string]*MatrixConfig) // track which jobs have matrix, for needs expansion
	matrixEntries := make(map[string]MatrixEntry)
	environments := make(map[string]map[string]string)

	for _, name := range names {
		if strings.HasPrefix(name, ".") {
			continue
		}
		resolvedJob := resolved[name]
		if err := validateInheritance(resolvedJob["inherit"]); err != nil {
			return nil, []workflow.Diagnostic{metadata.jobDiagnostic("gitlab.inherit.invalid", name, "inherit", err)}
		}
		metadata.jobMarks[name] = applyDefaultsWithSourceMarks(resolvedJob, defaults, resolvedJob["inherit"], metadata.jobMarks[name], defaultMarks)
		resolvedJob, err = resolveJobInputs(resolvedJob, metadata.jobInputs[name], metadata.stepLoader.inputLimit())
		if err != nil {
			return nil, []workflow.Diagnostic{metadata.jobDiagnostic("gitlab.inputs.invalid", name, "", err)}
		}
		resolved[name] = resolvedJob

		// Parse and expand matrix for this job
		expansions, err := expandMatrixJobs(name, resolvedJob, workflowVariables)
		if err != nil {
			return nil, []workflow.Diagnostic{metadata.jobDiagnostic("gitlab.parallel.invalid", name, "parallel", err)}
		}

		// Record every expansion, including rule-excluded ones, so exact needs
		// references resolve to their base job and report exclusion correctly.
		for _, expansion := range expansions {
			if previous, exists := baseIDs[expansion.ID]; exists {
				return nil, []workflow.Diagnostic{diagnostic("gitlab.parallel.invalid", fmt.Sprintf("job name %q is produced by both %q and %q", expansion.ID, previous, name), name)}
			}
			baseIDs[expansion.ID] = name
		}
		if expansions[0].MatrixConfig != nil {
			// This is a matrix job
			matrixJobs[name] = expansions[0].MatrixConfig
			for _, expansion := range expansions {
				matrixEntries[expansion.ID] = expansion.MatrixEntry
			}
		}

		// Process each expansion (usually just one for non-matrix jobs)
		for _, expansion := range expansions {
			jobID := expansion.ID
			jobVariables, err := variables(resolvedJob["variables"], jobScope)
			if err != nil {
				return nil, []workflow.Diagnostic{metadata.jobDiagnostic("gitlab.variables.invalid", jobID, "variables", err)}
			}
			description := ""
			if raw, exists := resolvedJob["description"]; exists {
				var ok bool
				description, ok = raw.(string)
				if !ok || utf8.RuneCountInString(description) > 128 {
					return nil, []workflow.Diagnostic{metadata.jobDiagnostic("gitlab.job.invalid", jobID, "description", errors.New("description must be a string of at most 128 characters"))}
				}
				if strings.TrimSpace(description) == "" {
					description = ""
				}
			}

			// Build job definitions with proper inheritance
			jobDefinitions := cloneVariables(workflowVariables)
			if !inheritsVariables(resolvedJob["inherit"]) {
				jobDefinitions = make(map[string]variable)
			} else if inherited, ok := inheritedNames(resolvedJob["inherit"], "variables"); ok {
				filtered := make(map[string]variable, len(inherited))
				for key := range inherited {
					if value, exists := jobDefinitions[key]; exists {
						filtered[key] = value
					}
				}
				jobDefinitions = filtered
			}
			// Add job-specific variables
			for key, value := range jobVariables {
				jobDefinitions[key] = value
			}
			yamlDefinitions := cloneVariables(yamlWorkflowVariables)
			if !inheritsVariables(resolvedJob["inherit"]) {
				yamlDefinitions = make(map[string]variable)
			} else if inherited, restricted := inheritedNames(resolvedJob["inherit"], "variables"); restricted {
				for key := range yamlDefinitions {
					if !inherited[key] {
						delete(yamlDefinitions, key)
					}
				}
			}
			for key, value := range jobVariables {
				yamlDefinitions[key] = value
			}
			// Add supplied variables
			for key, value := range supplied {
				jobDefinitions[key] = value
			}
			// Finally add matrix-generated variables and named axes.
			for key, value := range expansion.Variables {
				jobDefinitions[key] = value
				yamlDefinitions[key] = value
			}

			stage := "test"
			if value, ok := resolvedJob["stage"].(string); ok {
				stage = value
			}
			if _, ok := stageIndex[stage]; !ok {
				return nil, []workflow.Diagnostic{metadata.jobDiagnostic("gitlab.stage.unknown", jobID, "stage", fmt.Errorf("job uses undefined stage %q", stage))}
			}
			if _, exists := jobDefinitions["CI_JOB_NAME"]; !exists {
				jobDefinitions["CI_JOB_NAME"] = variable{value: jobID, expand: false}
			}
			if _, exists := jobDefinitions["CI_JOB_STAGE"]; !exists {
				jobDefinitions["CI_JOB_STAGE"] = variable{value: stage, expand: false}
			}
			setDefault := func(key, value string) {
				if _, exists := jobDefinitions[key]; !exists {
					jobDefinitions[key] = variable{value: value, expand: false}
				}
			}
			// Pipeline defaults are usually inherited already; this covers
			// jobs that filter inherited variables.
			for key, value := range predefinedPipeline {
				setDefault(key, value)
			}
			setDefault("CI_JOB_NAME_SLUG", slugify(jobID))
			setDefault("CI_JOB_GROUP_NAME", jobGroupName(jobID))
			setDefault("CI_NODE_TOTAL", "1")
			if metadata.name != "" {
				setDefault("CI_PIPELINE_NAME", metadata.name)
			}
			env := rawVariables(jobDefinitions)
			var explanation *explanationTrace
			var explanationIndex int
			if metadata.explanations != nil {
				explanation = &explanationTrace{JobExplanation: engine.JobExplanation{JobID: jobID, Source: metadata.origins[name].file}}
				explanationIndex = len(*metadata.explanations)
			}
			policy, err := jobPolicy(resolvedJob, env, invocation, ruleIndex, globChecks, explanation)
			if explanation != nil {
				explanation.recordJobPolicy(resolvedJob, policy, err)
				if !explanation.Included {
					explanation.recordImageVariables(resolvedJob["image"], env, policy.variables)
					explanation.recordVariableOrigins(jobDefinitions, predefinedPipeline, resolvedJob["inherit"],
						globalVariables, workflowState.ruleVariables, jobVariables, expansion.Variables, nil, supplied)
				}
				*metadata.explanations = append(*metadata.explanations, explanation.report())
			}
			if err != nil {
				item := metadata.jobDiagnostic("gitlab.rules.invalid", jobID, "", err)
				pending = append(pending, item)
				continue
			}
			if !policy.included || policy.when == "never" {
				continue
			}
			if len(policy.variables) > 0 {
				for key, value := range policy.variables {
					jobDefinitions[key] = value
					yamlDefinitions[key] = value
				}
				for key, value := range supplied {
					jobDefinitions[key] = value
				}
			}
			if _, exists := jobDefinitions["CI_PROJECT_DIR"]; !exists || resolvedJob["image"] != nil {
				jobDefinitions["CI_PROJECT_DIR"] = variable{value: workflow.WorkspacePlaceholder, expand: false}
			}
			// These exist only while the job runs, so its rules cannot use them.
			setDefault("CI_JOB_ID", workflow.AttemptIDPlaceholder)
			setDefault("CI_JOB_STARTED_AT", workflow.AttemptStartPlaceholder)
			setDefault("CI_BUILDS_DIR", workflow.WorkspaceParentPlaceholder)
			// Resolve the environment first so job variables and keywords can
			// reference CI_ENVIRONMENT_* like predefined variables in GitLab.
			if raw := resolvedJob["environment"]; raw != nil {
				preliminary, err := expandVariables(jobDefinitions)
				if err != nil {
					return nil, []workflow.Diagnostic{diagnostic("gitlab.variables.invalid", err.Error(), jobID)}
				}
				environment, err := environmentValue(raw, preliminary)
				if err != nil {
					return nil, []workflow.Diagnostic{metadata.jobDiagnostic("gitlab.job.invalid", jobID, "environment", err)}
				}
				// The keyword is authoritative for these bindings, matching lowerKeywords.
				jobDefinitions["CI_ENVIRONMENT_NAME"] = variable{value: environment.Name, expand: false}
				jobDefinitions["CI_ENVIRONMENT_URL"] = variable{value: environment.URL, expand: false}
				jobDefinitions["CI_ENVIRONMENT_ACTION"] = variable{value: environment.Action, expand: false}
				if environment.DeploymentTier != "" {
					jobDefinitions["CI_ENVIRONMENT_TIER"] = variable{value: environment.DeploymentTier, expand: false}
				}
				if _, exists := jobDefinitions["CI_ENVIRONMENT_SLUG"]; !exists {
					jobDefinitions["CI_ENVIRONMENT_SLUG"] = variable{value: environmentSlug(environment.Name), expand: false}
				}
			}
			env, err = expandVariables(jobDefinitions)
			if err != nil {
				return nil, []workflow.Diagnostic{diagnostic("gitlab.variables.invalid", err.Error(), jobID)}
			}
			if explanation != nil {
				if resolvedJob["image"] != nil {
					explanation.recordImageVariables(resolvedJob["image"], env, nil)
				}
				explanation.recordVariableOrigins(jobDefinitions, predefinedPipeline, resolvedJob["inherit"],
					globalVariables, workflowState.ruleVariables, jobVariables, expansion.Variables, policy.variables, supplied)
				(*metadata.explanations)[explanationIndex] = explanation.report()
			}
			if policy.when != "on_success" && policy.when != "on_failure" && policy.when != "always" && policy.when != "manual" && policy.when != "delayed" {
				return nil, []workflow.Diagnostic{diagnostic("gitlab.when.unsupported", fmt.Sprintf("when: %q is not supported", policy.when), jobID)}
			}
			delay := time.Duration(0)
			if policy.when == "delayed" {
				if !policy.startInSet {
					return nil, []workflow.Diagnostic{diagnostic("gitlab.start_in.invalid", "when: delayed requires start_in", jobID)}
				}
				delay, err = startInValue(policy.startIn, env)
				if err != nil {
					return nil, []workflow.Diagnostic{diagnostic("gitlab.start_in.invalid", err.Error(), jobID)}
				}
			} else if policy.startInSet {
				return nil, []workflow.Diagnostic{diagnostic("gitlab.start_in.invalid", "start_in requires when: delayed", jobID)}
			}
			manualConfirmation := ""
			if raw, exists := resolvedJob["manual_confirmation"]; exists {
				value, ok := raw.(string)
				if !ok || strings.TrimSpace(value) == "" {
					return nil, []workflow.Diagnostic{diagnostic("gitlab.manual_confirmation.invalid", "manual_confirmation must be a non-empty string", jobID)}
				}
				if policy.when != "manual" {
					return nil, []workflow.Diagnostic{diagnostic("gitlab.manual_confirmation.invalid", "manual_confirmation requires when: manual", jobID)}
				}
				manualConfirmation = value
			}
			resourceGroup := ""
			if raw, exists := resolvedJob["resource_group"]; exists {
				resourceGroup, err = resourceGroupValue(raw, env)
				if err != nil {
					return nil, []workflow.Diagnostic{metadata.jobDiagnostic("gitlab.resource_group.invalid", jobID, "resource_group", err)}
				}
			}
			forwarding := triggerVariables{}
			if _, isTrigger := resolvedJob["trigger"]; isTrigger {
				forwarding.YAML, err = expandForwardVariables(yamlDefinitions, env)
				if err != nil {
					return nil, []workflow.Diagnostic{diagnostic("gitlab.variables.invalid", err.Error(), jobID)}
				}
				forwarding.Pipeline, err = expandForwardVariables(supplied, env)
				if err != nil {
					return nil, []workflow.Diagnostic{diagnostic("gitlab.variables.invalid", err.Error(), jobID)}
				}
			}
			keywords := resolvedJob
			if _, exists := resolvedJob["pages"]; !exists && name == "pages" && jobID != name {
				// A parallel legacy pages job keeps its Pages intent after renaming.
				keywords = maps.Clone(resolvedJob)
				keywords["pages"] = true
			}
			status, err := lowerPipelineStatus(keywords["needs"], env)
			if err != nil || status != nil && policy.needsSet {
				if err == nil {
					err = errors.New("rules:needs cannot override a pipeline status mirror")
				}
				return nil, []workflow.Diagnostic{metadata.jobDiagnostic("gitlab.needs.invalid", jobID, "needs", err)}
			}
			var extras workflow.Job
			var keywordWarnings []workflow.Diagnostic
			if status != nil {
				extras = workflow.Job{PipelineStatus: status, Action: workflow.Command{Env: env}}
				if err := checkPipelineStatusKeywords(keywords); err != nil {
					return nil, []workflow.Diagnostic{metadata.jobDiagnostic("gitlab.job.invalid", jobID, "", err)}
				}
			} else {
				extras, keywordWarnings, err = lowerKeywords(jobID, keywords, env, jobDefinitions, shell, metadata, forwarding)
			}
			metadata.warnings = append(metadata.warnings, keywordWarnings...)
			if err != nil {
				return nil, []workflow.Diagnostic{metadata.jobDiagnostic("gitlab.job.invalid", jobID, "", err)}
			}
			command := extras.Action
			if _, exists := command.Env["CI_JOB_NAME"]; !exists {
				command.Env["CI_JOB_NAME"] = jobID
			}
			if _, exists := command.Env["CI_JOB_STAGE"]; !exists {
				command.Env["CI_JOB_STAGE"] = stage
			}
			// Preserve CI_NODE_* and CI_MATRIX_* variables in final environment
			for key := range jobDefinitions {
				if strings.HasPrefix(key, "CI_NODE_") || strings.HasPrefix(key, "CI_MATRIX_") {
					if val, exists := jobDefinitions[key]; exists {
						command.Env[key] = val.value
					}
				}
			}
			if command.Image != "" {
				command.Env["CI_JOB_IMAGE"] = command.Image
			}
			if extras.Pages != nil && extras.Pages.PathPrefix != "" {
				if baseURL := env["CI_PAGES_URL"]; baseURL != "" {
					command.Env["CI_PAGES_URL"] = strings.TrimRight(baseURL, "/") + "/" + extras.Pages.PathPrefix + "/"
				}
			}
			artifacts, artifactWarnings, err := artifactOutput(resolvedJob["artifacts"], env)
			if err != nil {
				return nil, []workflow.Diagnostic{metadata.jobDiagnostic("gitlab.artifacts.invalid", jobID, "artifacts", err)}
			}
			for _, message := range artifactWarnings {
				metadata.warnings = append(metadata.warnings, warning("gitlab.artifacts.ignored", message, jobID))
			}
			if artifacts, err = pagesArtifacts(extras.Pages, artifacts); err != nil {
				return nil, []workflow.Diagnostic{diagnostic("gitlab.pages.invalid", err.Error(), jobID)}
			}
			caches, err := cacheSpecs(resolvedJob["cache"], env, files)
			if err != nil {
				return nil, []workflow.Diagnostic{metadata.jobDiagnostic("gitlab.cache.invalid", jobID, "cache", err)}
			}
			retries := 0
			var retry *workflow.RetryPolicy
			if rawRetry, exists := resolvedJob["retry"]; exists {
				var ignored []string
				retries, retry, ignored, err = retryPolicy(rawRetry)
				if err != nil {
					return nil, []workflow.Diagnostic{metadata.jobDiagnostic("gitlab.retry.invalid", jobID, "retry", err)}
				}
				for _, reason := range ignored {
					item := metadata.jobDiagnostic("gitlab.retry.ignored", jobID, "retry",
						fmt.Errorf("retry:when %q is unsupported and will not trigger retries locally", reason))
					item.Severity = workflow.SeverityWarning
					metadata.warnings = append(metadata.warnings, item)
				}
			}
			timeout, err := timeoutValue(resolvedJob["timeout"])
			if err != nil {
				return nil, []workflow.Diagnostic{metadata.jobDiagnostic("gitlab.timeout.invalid", jobID, "timeout", err)}
			}
			command.Timeout = timeout
			if extras.Trigger != nil || extras.PipelineStatus != nil {
				command.Env = nil
			}
			extras.ID, extras.Action, extras.Group = jobID, command, &workflow.Group{Name: stage, Order: stageIndex[stage]}
			extras.Description = description
			extras.AllowFailure, extras.AllowFailureExitCodes = policy.allowFailure, policy.allowFailureExitCodes
			extras.Manual, extras.ManualConfirmation = policy.when == "manual", manualConfirmation
			extras.Retries, extras.RetryPolicy, extras.Delay, extras.ResourceGroup = retries, retry, delay, resourceGroup
			extras.Interruptible, extras.Artifacts, extras.Caches = policy.interruptible, artifacts, caches
			included = append(included, extras)
			environments[jobID] = env
			jobRules[jobID] = ruleResult{when: policy.when, needs: policy.needs, needsSet: policy.needsSet}
		}
	}

	if len(pending) > 0 {
		return nil, nil
	}
	hasRegularStageJob := false
	for _, job := range included {
		stage := "test"
		if value, ok := resolved[baseIDs[job.ID]]["stage"].(string); ok {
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

	linker := dependencyLinker{
		included: included, resolved: resolved, rawJobs: rawJobs, baseIDs: baseIDs,
		jobRules: jobRules, stageIndex: stageIndex, matrixJobs: matrixJobs,
		matrixEntries: matrixEntries, environments: environments, metadata: metadata,
		suppliedVariables: suppliedVariables,
	}
	if diagnostics := linker.link(); len(diagnostics) > 0 {
		for i := range diagnostics {
			item := &diagnostics[i]
			keyword := ""
			switch {
			case strings.HasPrefix(item.Code, "gitlab.needs."):
				keyword = "needs"
				if jobRules[item.JobID].needsSet {
					keyword = "rules"
				}
			case strings.HasPrefix(item.Code, "gitlab.dependencies."):
				keyword = "dependencies"
			}
			name := baseIDs[item.JobID]
			if name == "" {
				name = item.JobID
			}
			*item = metadata.markKeywordDiagnostic(*item, metadata.jobMarks[name], keyword)
		}
		return nil, diagnostics
	}
	metadata.policies = workflowPolicies
	return included, nil
}

type dependencyLinker struct {
	included          []workflow.Job
	resolved          map[string]map[string]any
	rawJobs           map[string]map[string]any
	baseIDs           map[string]string
	jobRules          map[string]ruleResult
	stageIndex        map[string]int
	matrixJobs        map[string]*MatrixConfig
	matrixEntries     map[string]MatrixEntry
	environments      map[string]map[string]string
	suppliedVariables map[string]string
	metadata          *lowerMetadata
}

func (l *dependencyLinker) link() []workflow.Diagnostic {
	for i := range l.included {
		job := &l.included[i]
		when := l.jobRules[job.ID].when

		raw := l.resolved[l.baseIDs[job.ID]]
		needsValue := raw["needs"]
		if job.PipelineStatus != nil {
			needsValue = nil
		}
		if rawNeeds, exists := raw["needs"]; exists && rawNeeds == nil {
			return []workflow.Diagnostic{diagnostic("gitlab.needs.invalid", "needs must be a list", job.ID)}
		}
		if rule := l.jobRules[job.ID]; rule.needsSet {
			needsValue = rule.needs
		}
		if job.Trigger != nil {
			if list, ok := needsValue.([]any); ok {
				for _, value := range list {
					mapping := configMap(value)
					if _, project := mapping["project"]; project {
						return []workflow.Diagnostic{diagnostic("gitlab.needs.invalid", "needs:project cannot be used in trigger jobs", job.ID)}
					}
					if mapping["artifacts"] == true {
						return []workflow.Diagnostic{diagnostic("gitlab.needs.invalid", "trigger needs:artifacts: true requires unsupported cross-pipeline artifact transfer", job.ID)}
					}
				}
			}
		}
		needs, present, err := needs(needsValue)
		if err != nil {
			return []workflow.Diagnostic{diagnostic("gitlab.needs.invalid", err.Error(), job.ID)}
		}
		noArtifacts := make(map[string]bool)
		var upstream []need
		if present {
			for _, need := range needs {
				if need.project != "" {
					if err := linkProjectArtifact(job, need, l.environments[job.ID]); err != nil {
						return []workflow.Diagnostic{diagnostic("gitlab.needs.invalid", err.Error(), job.ID)}
					}
					continue
				}
				if need.pipeline != "" {
					upstream = append(upstream, need)
					continue
				}
				matchedJobs := make([]string, 0)
				baseNeedJob := need.job
				if need.matrix != nil {
					var code string
					matchedJobs, code, err = matrixNeedJobs(job.ID, need, l.rawJobs, l.matrixJobs, l.matrixEntries, l.included, l.baseIDs)
					if err != nil {
						return []workflow.Diagnostic{diagnostic(code, err.Error(), job.ID)}
					}
					if len(matchedJobs) == 0 {
						continue
					}
				} else {
					selector := parseMatrixSelector(need.job)
					exactJob := l.baseIDs[need.job]
					if _, exists := l.rawJobs[need.job]; exists || exactJob != "" {
						selector = nil
					}

					if selector != nil {
						baseNeedJob = selector.Job
					} else if exactJob != "" {
						baseNeedJob = exactJob
					}

					if _, exists := l.rawJobs[baseNeedJob]; !exists {
						if need.optional {
							continue
						}
						return []workflow.Diagnostic{diagnostic("gitlab.needs.missing", fmt.Sprintf("needed job %q does not exist", baseNeedJob), job.ID)}
					}

					for _, candidate := range l.included {
						candidateBase := l.baseIDs[candidate.ID]
						if candidateBase != baseNeedJob {
							continue
						}

						if selector != nil {
							if matrixConfig, hasMatrix := l.matrixJobs[baseNeedJob]; hasMatrix {
								if selector.Matches(l.matrixEntries[candidate.ID], matrixConfig) {
									matchedJobs = append(matchedJobs, candidate.ID)
								}
							} else if candidate.ID == need.job {
								matchedJobs = append(matchedJobs, candidate.ID)
							}
						} else if candidate.ID == need.job || exactJob == "" {
							matchedJobs = append(matchedJobs, candidate.ID)
						}
					}

					if len(matchedJobs) == 0 {
						if !need.optional {
							return []workflow.Diagnostic{diagnostic("gitlab.needs.excluded", fmt.Sprintf("needed job %q is excluded by its rules or matches no matrix entries; mark the need optional to continue", need.job), job.ID)}
						}
						continue
					}
				}

				for _, matchedID := range matchedJobs {
					targetStage := "test"
					if value, ok := l.resolved[baseNeedJob]["stage"].(string); ok {
						targetStage = value
					}
					jobStage := "test"
					if value, ok := raw["stage"].(string); ok {
						jobStage = value
					}
					if l.stageIndex[targetStage] > l.stageIndex[jobStage] {
						return []workflow.Diagnostic{diagnostic("gitlab.needs.stage", fmt.Sprintf("job cannot need later-stage job %q", matchedID), job.ID)}
					}
					job.Dependencies = append(job.Dependencies, workflow.Dependency{
						JobID: matchedID, Condition: conditionFor(when), Optional: need.optional,
						AnyOf: when == "on_failure",
					})
					if !need.artifacts {
						noArtifacts[matchedID] = true
					}
				}
			}
		} else {
			jobStage := "test"
			if value, ok := raw["stage"].(string); ok {
				jobStage = value
			}
			jobStageIndex := l.stageIndex[jobStage]
			condition := conditionFor(when)
			if condition == workflow.OnSuccess {
				// Unlike needs, stage order lets skipped jobs pass.
				condition = workflow.OnSuccessOrSkipped
			}
			for _, earlier := range l.included {
				if earlier.ID == job.ID {
					continue
				}
				earlierStage := "test"
				if earlier.Group != nil {
					earlierStage = earlier.Group.Name
				}
				if l.stageIndex[earlierStage] < jobStageIndex {
					job.Dependencies = append(job.Dependencies, workflow.Dependency{
						JobID: earlier.ID, Condition: condition, AnyOf: when == "on_failure",
					})
				}
			}
		}
		if when == "on_failure" && len(job.Dependencies) == 0 {
			job.SkipReason = "when: on_failure has no earlier job that can fail"
		}
		if job.Trigger == nil && job.PipelineStatus == nil {
			if err := linkArtifacts(job, raw, present, noArtifacts, l.included, l.baseIDs, l.rawJobs); err != nil {
				return []workflow.Diagnostic{diagnostic("gitlab.dependencies.invalid", err.Error(), job.ID)}
			}
		}
		if job.Artifacts != nil && (len(job.Artifacts.DotenvInputs) > 0 || len(job.Artifacts.Projects) > 0) {
			for name := range l.suppliedVariables {
				job.Artifacts.DotenvProtected = append(job.Artifacts.DotenvProtected, name)
			}
			sort.Strings(job.Artifacts.DotenvProtected)
		}
		if len(upstream) > 0 {
			if item, failed := linkUpstreamArtifacts(job, raw, upstream, l.environments[job.ID], l.metadata); failed {
				return []workflow.Diagnostic{item}
			}
		}
	}
	return nil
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
	job       string
	optional  bool
	artifacts bool
	// pipeline is the unexpanded needs:pipeline value of a reference to a
	// job of another pipeline; empty for jobs of the current pipeline.
	pipeline string
	project  string
	ref      string
	// matrix is the unresolved needs:parallel:matrix selection, if any.
	matrix [][]needMatrixAxis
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
	projects := 0
	for _, item := range items {
		switch value := item.(type) {
		case string:
			result = append(result, need{job: value, artifacts: true})
		case map[string]any:
			for key := range value {
				if !hasKey(needKeywords, key) {
					return nil, false, fmt.Errorf("needs keyword %q is not supported", key)
				}
			}
			if _, exists := value["project"]; exists {
				projects++
				if projects > maxProjectArtifacts {
					return nil, false, fmt.Errorf("needs can contain up to %d project artifact references", maxProjectArtifacts)
				}
				project, err := needsProject(value)
				if err != nil {
					return nil, false, err
				}
				result = append(result, project)
				continue
			}
			if _, exists := value["ref"]; exists {
				return nil, false, errors.New("needs:ref requires needs:project")
			}
			pipeline, err := needsPipeline(value)
			if err != nil {
				return nil, false, err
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
			artifacts := true
			if raw, exists := value["artifacts"]; exists {
				var ok bool
				artifacts, ok = raw.(bool)
				if !ok {
					return nil, false, errors.New("needs:artifacts must be a boolean")
				}
			}
			if pipeline != "" && !artifacts {
				return nil, false, errors.New("needs:pipeline:job downloads artifacts; needs:artifacts: false is not supported with it")
			}
			var matrix [][]needMatrixAxis
			if raw, exists := value["parallel"]; exists {
				if pipeline != "" {
					return nil, false, errors.New("needs:parallel cannot be combined with needs:pipeline")
				}
				if matrix, err = needsParallelMatrix(raw); err != nil {
					return nil, false, err
				}
			}
			result = append(result, need{job: name, optional: optional, artifacts: artifacts, pipeline: pipeline, matrix: matrix})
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

// expandJobMatrix processes a job and returns either one job (normal) or multiple jobs (matrix expanded).
// If the job has parallel:matrix, it returns one entry per matrix combination with updated names and variables.
// Otherwise returns a single entry for the base job.
type jobExpansion struct {
	ID           string              // job ID (possibly with matrix suffix)
	BaseID       string              // original job ID before matrix expansion
	MatrixConfig *MatrixConfig       // non-nil if this is a matrix-expanded job
	MatrixEntry  MatrixEntry         // which combination this represents
	Variables    map[string]variable // job-specific variables generated by parallel expansion
	OriginalVars map[string]any      // parallel config from original job
}

func expandMatrixJobs(
	name string,
	resolvedJob map[string]any,
	workflowVariables map[string]variable,
) ([]jobExpansion, error) {
	// Parse the parallel keyword
	matrixConfig, err := parseParallel(resolvedJob["parallel"])
	if err != nil {
		return nil, err
	}

	// If no matrix or no axes, return single job
	if matrixConfig == nil || len(matrixConfig.Axes) == 0 {
		return []jobExpansion{{
			ID:           name,
			BaseID:       name,
			MatrixConfig: nil,
			Variables:    make(map[string]variable), // empty - no matrix variables
		}}, nil
	}

	// Expand matrix
	entries := matrixConfig.Expand()
	if len(entries) == 0 {
		return nil, errors.New("parallel:matrix produces no entries")
	}

	if len(entries) > 128 {
		return nil, fmt.Errorf("parallel:matrix expands to %d jobs, maximum is 128", len(entries))
	}

	result := make([]jobExpansion, len(entries))
	for i, entry := range entries {
		// Generate job ID with matrix suffix
		jobID := name + entry.NameSuffix(matrixConfig)
		if jobID == "" {
			return nil, fmt.Errorf("failed to generate ID for matrix entry %d", i)
		}

		// Create variables map with ONLY matrix-specific ones
		vars := make(map[string]variable)

		// Add CI_NODE_* variables
		ciNodeVars := entry.CINodeVariables(matrixConfig)
		for key, value := range ciNodeVars {
			vars[key] = variable{value: value, expand: false}
		}

		// Export named axes and their CI_MATRIX_* aliases.
		for _, axis := range matrixConfig.Axes {
			if axis.Name == "" {
				continue // Skip synthetic numeric parallel axis
			}
			if val, exists := entry.Vars[axis.Name]; exists {
				valStr := valueToString(val)
				vars[axis.Name] = variable{value: valStr, expand: false}
				vars[fmt.Sprintf("CI_MATRIX_%s", strings.ToUpper(axis.Name))] = variable{value: valStr, expand: false}
			}
		}

		result[i] = jobExpansion{
			ID:           jobID,
			BaseID:       name,
			MatrixConfig: matrixConfig,
			MatrixEntry:  entry,
			Variables:    vars,
			OriginalVars: resolvedJob,
		}
	}

	return result, nil
}
