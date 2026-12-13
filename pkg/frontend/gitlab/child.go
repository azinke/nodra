package gitlab

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

const (
	maxChildDepth     = 8
	maxChildPipelines = 128
)

type pipelineCompiler struct {
	maxExtendsDepth int
	explain         bool
	explanations    []engine.JobExplanation
	projects        map[string]ProjectWorkspace
	checkoutProject ProjectCheckout
	remoteWorkspace bool
	history         GitHistory
	deferred        *childLoader
	jobInputs       map[string]map[string]any
	localPublish    string
	loader          *sourceLoader
	files           fs.FS
	shell           string
	root            string
	active          map[string]bool
	depth           int
	children        int
	diagnostics     []workflow.Diagnostic
	sourceErr       error
	// pipelineIDs assigns each child its own run ID, exposed as CI_PIPELINE_ID
	// unless an explicitly supplied value is forwarded. generatedIDs tells
	// those generated values apart from supplied ones.
	pipelineIDs  bool
	generatedIDs map[string]bool
	// predefined holds caller-derived predefined variables shared by the
	// parent and child pipelines.
	predefined map[string]string
	// frames is the ancestry of the pipeline being compiled, root first.
	frames []*pipelineFrame
}

func (compiler *pipelineCompiler) compile(config map[string]any, variables map[string]string, invocation engine.InvocationContext, origin string, frame *pipelineFrame) (workflow.Workflow, []workflow.Diagnostic, error) {
	value, err := resolveReferences(config)
	if err != nil {
		return workflow.Workflow{}, []workflow.Diagnostic{diagnosticFromError("gitlab.reference.invalid", err, "")}, nil
	}
	config = value.(map[string]any)
	compiler.frames = append(compiler.frames, frame)
	defer func() { compiler.frames = compiler.frames[:len(compiler.frames)-1] }()
	origins := compiler.loader.origins
	var metadata lowerMetadata
	metadata.maxExtendsDepth = compiler.maxExtendsDepth
	if compiler.explain {
		metadata.explanations = &compiler.explanations
	}
	metadata.origins = origins
	metadata.sourceTree = compiler.loader.sourceTree
	metadata.stepLoader = compiler.loader
	metadata.stepRepository = compiler.loader.contexts[origin].repository
	locate := func(jobID string) sourceMark {
		mark := origins[jobID]
		if mark.file == "" {
			mark = origins[metadata.baseIDs[jobID]]
		}
		if mark.file == "" {
			mark = sourceMark{file: origin, line: 1}
		}
		return mark
	}
	metadata.predefined = compiler.predefined
	metadata.jobInputs = compiler.jobInputs
	metadata.remoteRuleIndex = compiler.loader.remoteRuleIndex
	metadata.localPublish = compiler.localPublish
	metadata.trigger = func(name string, raw any, env map[string]string, yamlVariables, pipelineVariables map[string]string) (*workflow.Trigger, error) {
		return compiler.loadChild(name, raw, env, yamlVariables, pipelineVariables, invocation, locate(name).file)
	}
	metadata.upstream = func(consumer string, reference need) (workflow.UpstreamProducer, error) {
		return compiler.resolveUpstream(consumer, reference, locate(consumer))
	}
	jobs, diagnostics := lower(
		config, compiler.root, compiler.files, variables, invocation,
		compiler.loader.repositoryIndex, &compiler.loader.globChecks, compiler.shell, &metadata,
	)
	diagnostics = append(metadata.warnings, diagnostics...)
	frame.jobs, frame.baseIDs = jobs, metadata.baseIDs
	diagnostics = append(diagnostics, checkChildSources(jobs)...)
	attachSourceMarks(diagnostics, origins, origin, metadata.unlocated)
	if !hasDiagnosticErrors(diagnostics) {
		// Located at their consumers in descendant sources, not here.
		diagnostics = append(diagnostics, frame.checkReferences(jobs, metadata.baseIDs)...)
	}
	if compiler.sourceErr != nil {
		return workflow.Workflow{}, diagnostics, compiler.sourceErr
	}
	if hasDiagnosticErrors(diagnostics) {
		return workflow.Workflow{}, diagnostics, nil
	}
	if len(jobs) == 0 {
		diagnostics = append(diagnostics, diagnostic("gitlab.jobs.empty", "configuration does not define any runnable jobs", ""))
		attachSourceMarks(diagnostics, origins, origin, metadata.unlocated)
		return workflow.Workflow{}, diagnostics, nil
	}
	graph, err := workflow.NewWithPolicies(jobs, metadata.name, metadata.variables, metadata.policies)
	if err != nil {
		var validation *workflow.ValidationError
		if !errors.As(err, &validation) {
			return workflow.Workflow{}, diagnostics, err
		}
		items := validation.Diagnostics()
		attachSourceMarks(items, origins, origin, nil)
		return workflow.Workflow{}, append(diagnostics, items...), nil
	}
	return graph, diagnostics, nil
}

func (compiler *pipelineCompiler) loadChild(trigger string, raw any, environment, yamlVariables, pipelineVariables map[string]string, invocation engine.InvocationContext, origin string) (*workflow.Trigger, error) {
	if err := compiler.loader.ctx.Err(); err != nil {
		return nil, err
	}
	spec, err := parseTrigger(raw)
	if err != nil {
		return nil, err
	}
	parentJobInputs := compiler.jobInputs
	compiler.jobInputs = nil
	defer func() { compiler.jobInputs = parentJobInputs }()
	if compiler.depth >= maxChildDepth || compiler.children >= maxChildPipelines {
		return nil, errors.New("local child pipelines exceed the limit of 8 levels or 128 pipelines")
	}
	workspace := ""
	var checkout ProjectWorkspace
	if spec.Project != "" {
		spec.Project, err = expandStringBounded(spec.Project, environment)
		if err != nil {
			return nil, err
		}
		spec.Branch, err = expandStringBounded(spec.Branch, environment)
		if err != nil {
			return nil, err
		}
		binding, project, restore, err := compiler.useProject(spec.Project, spec.Branch)
		if err != nil {
			return nil, err
		}
		defer restore()
		workspace, checkout = binding, project
		origin = filepath.Join(project.Directory, filepath.FromSlash(project.ConfigPath()))
	}
	forwarded := make(map[string]string)
	if spec.YAMLVariables {
		for key, value := range yamlVariables {
			forwarded[key] = value
		}
	}
	if spec.PipelineVariables {
		for key, value := range pipelineVariables {
			forwarded[key] = value
		}
	}
	delete(forwarded, "CI_JOB_NAME")
	delete(forwarded, "CI_JOB_STAGE")
	forwarded["CI_PIPELINE_SOURCE"] = "parent_pipeline"
	if workspace != "" {
		forwarded["CI_PIPELINE_SOURCE"] = "pipeline"
	}
	var runID string
	if compiler.pipelineIDs {
		runID, err = engine.NewRunID()
		if err != nil {
			return nil, fmt.Errorf("create child pipeline ID: %w", err)
		}
		compiler.generatedIDs[runID] = true
		if current, exists := forwarded["CI_PIPELINE_ID"]; !exists || compiler.generatedIDs[current] {
			forwarded["CI_PIPELINE_ID"] = runID
		}
	}
	invocation.Event = forwarded["CI_PIPELINE_SOURCE"]
	if workspace != "" {
		invocation.Ref = checkout.Predefined["CI_COMMIT_REF_NAME"]
		invocation.ChangedPaths, invocation.ChangesByRef = nil, nil
		invocation.ResolveChanges = nil
	}
	childVariables := gitLabVariables(forwarded, invocation)
	childVariables["CI_PROJECT_DIR"] = workflow.WorkspacePlaceholder
	previousOrigins, previousTree, previousVariables, previousInvocation := compiler.loader.origins, compiler.loader.sourceTree, compiler.loader.variables, compiler.loader.invocation
	compiler.loader.origins = make(map[string]sourceMark)
	compiler.loader.sourceTree = nil
	compiler.loader.variables = withPipelineDefaults(gitLabVariables(forwarded, invocation), compiler.predefined)
	compiler.loader.variables["CI_PROJECT_DIR"] = compiler.root
	compiler.loader.invocation = invocation
	defer func() {
		compiler.loader.origins, compiler.loader.sourceTree, compiler.loader.variables, compiler.loader.invocation = previousOrigins, previousTree, previousVariables, previousInvocation
	}()
	if artifacts := childSourceArtifacts(spec.Includes); len(artifacts) > 0 {
		if compiler.deferred == nil {
			compiler.deferred = newChildLoader()
		}
		source := compiler.deferred.register(compiler, trigger, spec, forwarded, invocation, origin, artifacts)
		return &workflow.Trigger{Source: &source, Strategy: spec.Strategy, RunID: runID, Workspace: workspace}, nil
	}
	var config map[string]any
	if workspace != "" {
		config, err = compiler.loader.load(origin, spec.Inputs)
	} else {
		config, err = compiler.loader.loadPipelineIncludes(spec.Includes, origin)
	}
	if err != nil {
		var invalid configError
		if !errors.As(err, &invalid) && compiler.sourceErr == nil {
			compiler.sourceErr = fmt.Errorf("load local child pipeline: %w", err)
		}
		return nil, fmt.Errorf("load local child pipeline: %w", err)
	}
	identities := make([]string, 0, len(compiler.loader.origins))
	for _, mark := range compiler.loader.origins {
		identities = append(identities, mark.file)
	}
	sort.Strings(identities)
	key := strings.Join(identities, "\x00")
	if compiler.active[key] {
		return nil, errors.New("local child pipeline source cycle detected")
	}
	compiler.active[key] = true
	defer delete(compiler.active, key)
	compiler.depth++
	compiler.children++
	defer func() { compiler.depth-- }()
	frame := &pipelineFrame{runID: runID, pipelineID: forwarded["CI_PIPELINE_ID"], trigger: trigger}
	graph, diagnostics, err := compiler.compile(config, childVariables, invocation, origin, frame)
	compiler.diagnostics = append(compiler.diagnostics, diagnostics...)
	if err != nil {
		return nil, err
	}
	if first, ok := firstDiagnosticError(diagnostics); ok {
		subject := first.Message
		if first.JobID != "" {
			subject = first.JobID + ": " + subject
		}
		return nil, fmt.Errorf("local child pipeline is invalid: %s", subject)
	}
	return &workflow.Trigger{Workflow: &graph, Strategy: spec.Strategy, RunID: runID, Workspace: workspace}, nil
}

func hasDiagnosticErrors(diagnostics []workflow.Diagnostic) bool {
	_, found := firstDiagnosticError(diagnostics)
	return found
}

func firstDiagnosticError(diagnostics []workflow.Diagnostic) (workflow.Diagnostic, bool) {
	for _, item := range diagnostics {
		if item.Severity == workflow.SeverityError {
			return item, true
		}
	}
	return workflow.Diagnostic{}, false
}
