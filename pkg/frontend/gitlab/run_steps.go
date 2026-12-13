package gitlab

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/azinke/nodra/pkg/workflow"
	"gopkg.in/yaml.v3"
)

const (
	maxRunStepDepth     = 10
	maxExpandedRunSteps = 100_000
)

var functionInputExpression = regexp.MustCompile(`\$\{\{\s*inputs\.([A-Za-z_][A-Za-z0-9_]*)\s*\}\}`)

type runStepResolver struct {
	loader     *sourceLoader
	repository *RepositoryContext
}

type runStepExpansion struct {
	resolver *runStepResolver
	image    any
	shell    string
	count    int
}

func (metadata *lowerMetadata) stepResolver(job string) *runStepResolver {
	if metadata.stepLoader == nil {
		return nil
	}
	repository := metadata.stepRepository
	if base := metadata.baseIDs[job]; base != "" {
		job = base
	}
	if mark, exists := metadata.jobMarks[job]["run"]; exists {
		if source, found := metadata.stepLoader.contexts[mark.file]; found {
			repository = source.repository
		}
	}
	return &runStepResolver{loader: metadata.stepLoader, repository: repository}
}

func runSteps(value any, env map[string]string, image any, shell string, resolvers ...*runStepResolver) ([]workflow.Step, bool, error) {
	var resolver *runStepResolver
	if len(resolvers) > 0 {
		resolver = resolvers[0]
	}
	expansion := &runStepExpansion{resolver: resolver, image: image, shell: shell}
	var repository *RepositoryContext
	if resolver != nil {
		repository = resolver.repository
	}
	return expansion.expand(value, env, "", repository, 0)
}

func (expansion *runStepExpansion) expand(value any, env map[string]string, parent string, repository *RepositoryContext, depth int) ([]workflow.Step, bool, error) {
	list, ok := value.([]any)
	if !ok || len(list) == 0 || len(list) > maxKeywordItems {
		return nil, false, errors.New("run requires from 1 to 100 step mappings")
	}
	steps := make([]workflow.Step, 0, len(list))
	seen := make(map[string]bool)
	references := false
	for _, item := range list {
		expansion.count++
		if expansion.count > maxExpandedRunSteps {
			return nil, false, fmt.Errorf("expanded run steps exceed the maximum of %d", maxExpandedRunSteps)
		}
		mapping := configMap(item)
		if mapping == nil {
			return nil, false, errors.New("run entries must be mappings")
		}
		for key := range mapping {
			if !set("name", "script", "env", "step", "func", "inputs")[key] {
				return nil, false, fmt.Errorf("run keyword %q is not supported", key)
			}
		}
		name, ok := mapping["name"].(string)
		if !ok || !stepNamePattern.MatchString(name) || len(name) > 255 || seen[name] {
			return nil, false, errors.New("run step names must be unique identifiers of at most 255 bytes")
		}
		seen[name] = true
		stepName := qualifyStepName(parent, name)
		rawEnv, hasEnv := mapping["env"]
		stepEnv, err := runStepEnvironment(env, rawEnv, hasEnv)
		if err != nil {
			return nil, false, err
		}
		_, hasScript := mapping["script"]
		rawReference, hasStep := mapping["step"]
		rawFunction, hasFunction := mapping["func"]
		if hasStep && hasFunction {
			return nil, false, errors.New("run steps cannot define both step and func")
		}
		hasReference := hasStep || hasFunction
		if hasScript == hasReference {
			return nil, false, errors.New("run steps require exactly one of script or func")
		}
		if hasReference {
			referenceKey, file := "func", "steps/func.yml"
			if hasStep {
				referenceKey, file = "step", "step.yml"
			} else {
				rawReference = rawFunction
			}
			reference, ok := rawReference.(string)
			if !ok || strings.TrimSpace(reference) == "" || len(reference) > 4096 {
				return nil, false, fmt.Errorf("run:%s must be a non-empty reference of at most 4096 bytes", referenceKey)
			}
			rawInputs, hasInputs := mapping["inputs"]
			inputLimit := defaultMaxInputs
			if expansion.resolver != nil && expansion.resolver.loader != nil {
				inputLimit = expansion.resolver.loader.inputLimit()
			}
			inputs, err := runStepInputs(rawInputs, stepEnv, hasInputs, inputLimit)
			if err != nil {
				return nil, false, err
			}
			if expansion.resolver == nil || expansion.resolver.loader == nil || expansion.resolver.loader.resolver == nil {
				references = true
				command := scriptCommand(workflow.Command{}, expansion.shell, []string{"-c", "exit 1"}, stepEnv)
				steps = append(steps, workflow.Step{Name: stepName, Command: command})
				continue
			}
			resolved, children, err := expansion.resolveReference(reference, file, inputs, stepEnv, stepName, repository, depth)
			if err != nil {
				return nil, false, err
			}
			steps = append(steps, children...)
			references = references || resolved
			continue
		}
		if _, exists := mapping["inputs"]; exists {
			return nil, false, errors.New("run:inputs requires a func reference")
		}
		command, err := lowerCommand(map[string]any{"script": mapping["script"], "image": expansion.image}, stepEnv, expansion.shell)
		if err != nil {
			return nil, false, fmt.Errorf("run step %q: %w", name, err)
		}
		if command.Image != "" {
			command.Env["CI_JOB_IMAGE"] = command.Image
		}
		steps = append(steps, workflow.Step{Name: stepName, Command: command})
	}
	return steps, references, nil
}

func (expansion *runStepExpansion) resolveReference(reference, file string, provided map[string]any, env map[string]string, name string, repository *RepositoryContext, depth int) (bool, []workflow.Step, error) {
	if depth >= maxRunStepDepth {
		return false, nil, fmt.Errorf("run step nesting exceeds %d levels", maxRunStepDepth)
	}
	loader := expansion.resolver.loader
	request, err := runStepSourceRequest(reference, file, env, repository)
	if err != nil {
		return false, nil, err
	}
	// A repeated step may resolve to an already-counted identity even when the
	// budget is full; addSource enforces both limits for new identities.
	source, err := loader.fetchSource(request)
	if err != nil {
		return false, nil, fmt.Errorf("resolve run step %q: %w", reference, err)
	}
	if loader.stack[source.Identity] {
		return false, nil, fmt.Errorf("run step reference cycle at %q", source.Identity)
	}
	digest := sourceDigest(source.Data)
	if existing, exists := loader.sources[source.Identity]; exists {
		if existing.Digest != digest {
			return false, nil, fmt.Errorf("run step resolver reused source identity %q for different content", source.Identity)
		}
	} else if err := loader.addSource(source.Identity, source.Data); err != nil {
		return false, nil, err
	}
	loader.stack[source.Identity] = true
	defer delete(loader.stack, source.Identity)

	bodyNode, spec, err := parseSourceDocuments(source.Data, loader.allowDuplicateKeys)
	if err != nil {
		return false, nil, fmt.Errorf("parse run step %q: %w", reference, err)
	}
	previousRepository, previousRemote := loader.repository, loader.remote
	loader.repository, loader.remote = source.Repository, true
	defer func() {
		loader.repository, loader.remote = previousRepository, previousRemote
	}()
	if spec != nil && len(spec.component) > 0 {
		return false, nil, fmt.Errorf("run step %q cannot declare spec:component", reference)
	}
	definitions, err := loader.inputDefinitions(source.Identity, spec, nil, false)
	if err != nil {
		return false, nil, fmt.Errorf("read run step inputs %q: %w", reference, err)
	}
	values, err := resolveInputs(definitions, provided)
	if err != nil {
		return false, nil, fmt.Errorf("resolve run step inputs %q: %w", reference, err)
	}
	if request.File == "steps/func.yml" {
		if err := interpolateFunctionInputExpressions(bodyNode, values); err != nil {
			return false, nil, fmt.Errorf("interpolate function inputs %q: %w", reference, err)
		}
	}
	decoded, err := decodeYAMLNodeFromSource(bodyNode, make(map[*yaml.Node]bool), source.Identity)
	if err != nil {
		return false, nil, fmt.Errorf("decode run step %q: %w", reference, err)
	}
	body := configMap(decoded)
	if body == nil {
		return false, nil, fmt.Errorf("run step %q must contain a mapping", reference)
	}
	interpolated, err := interpolateInputsWithNode(body, bodyNode, values, env)
	if err != nil {
		return false, nil, fmt.Errorf("interpolate run step %q: %w", reference, err)
	}
	body = configMap(interpolated)
	for key := range body {
		if !set("script", "run", "exec", "env")[key] {
			return false, nil, fmt.Errorf("run step %q keyword %q is not supported", reference, key)
		}
	}
	_, hasScript := body["script"]
	_, hasRun := body["run"]
	rawExec, hasExec := body["exec"]
	if countPresent(hasScript, hasRun, hasExec) != 1 {
		return false, nil, fmt.Errorf("run step %q must define exactly one of script, run, or exec", reference)
	}
	rawEnv, hasEnv := body["env"]
	stepEnv, err := runStepEnvironment(env, rawEnv, hasEnv)
	if err != nil {
		return false, nil, fmt.Errorf("run step %q environment: %w", reference, err)
	}
	if hasScript {
		command, err := lowerCommand(map[string]any{"script": body["script"], "image": expansion.image}, stepEnv, expansion.shell)
		if err != nil {
			return false, nil, fmt.Errorf("run step %q: %w", reference, err)
		}
		if command.Image != "" {
			command.Env["CI_JOB_IMAGE"] = command.Image
		}
		return false, []workflow.Step{{Name: name, Command: command}}, nil
	}
	if hasExec {
		command, err := runStepExecCommand(rawExec, expansion.image, stepEnv)
		if err != nil {
			return false, nil, fmt.Errorf("run step %q: %w", reference, err)
		}
		return false, []workflow.Step{{Name: name, Command: command}}, nil
	}
	run := body["run"]
	stepRepository := source.Repository
	if stepRepository == nil {
		stepRepository = &RepositoryContext{Host: request.Host, Project: request.Project, Ref: request.Ref}
	}
	steps, references, err := expansion.expand(run, stepEnv, name, stepRepository, depth+1)
	if err != nil {
		return false, nil, fmt.Errorf("expand run step %q: %w", reference, err)
	}
	return references, steps, nil
}

func runStepExecCommand(value, image any, env map[string]string) (workflow.Command, error) {
	exec := configMap(value)
	if exec == nil || len(exec) != 1 {
		return workflow.Command{}, errors.New("func:exec must contain only command")
	}
	rawCommand, exists := exec["command"]
	if !exists {
		return workflow.Command{}, errors.New("func:exec requires command")
	}
	var args []string
	switch command := rawCommand.(type) {
	case []any:
		if len(command) == 0 || len(command) > maxKeywordItems {
			return workflow.Command{}, errors.New("func:exec:command must contain from 1 to 100 strings")
		}
		args = make([]string, len(command))
		for index, value := range command {
			text, ok := value.(string)
			if !ok {
				return workflow.Command{}, errors.New("func:exec:command entries must be strings")
			}
			args[index] = text
		}
	case []string:
		if len(command) == 0 || len(command) > maxKeywordItems {
			return workflow.Command{}, errors.New("func:exec:command must contain from 1 to 100 strings")
		}
		args = append([]string(nil), command...)
	default:
		return workflow.Command{}, errors.New("func:exec:command must be an array of strings")
	}
	command, err := imageValue(image, env)
	if err != nil {
		return workflow.Command{}, err
	}
	command.Path, command.Args, command.Env = args[0], args[1:], env
	if command.Image != "" {
		command.Env["CI_JOB_IMAGE"] = command.Image
	}
	return command, nil
}

func interpolateFunctionInputExpressions(node *yaml.Node, values map[string]any) error {
	if node == nil {
		return nil
	}
	if node.Kind == yaml.ScalarNode && node.Tag == "!!str" {
		var interpolationErr error
		node.Value = functionInputExpression.ReplaceAllStringFunc(node.Value, func(expression string) string {
			match := functionInputExpression.FindStringSubmatch(expression)
			value, exists := values[match[1]]
			if !exists {
				interpolationErr = fmt.Errorf("unknown input %q", match[1])
				return expression
			}
			switch value.(type) {
			case string, bool:
				return fmt.Sprint(value)
			}
			if _, ok := inputNumber(value); ok {
				return fmt.Sprint(value)
			}
			interpolationErr = fmt.Errorf("input %q must be scalar in a runtime expression", match[1])
			return expression
		})
		if interpolationErr != nil {
			return interpolationErr
		}
	}
	for _, child := range node.Content {
		if err := interpolateFunctionInputExpressions(child, values); err != nil {
			return err
		}
	}
	return nil
}

func countPresent(values ...bool) int {
	count := 0
	for _, present := range values {
		if present {
			count++
		}
	}
	return count
}

func runStepSourceRequest(reference, file string, env map[string]string, repository *RepositoryContext) (SourceRequest, error) {
	expanded, err := expandStringBounded(reference, env)
	if err != nil {
		return SourceRequest{}, err
	}
	if len(expanded) > 4096 || strings.TrimSpace(expanded) != expanded || strings.IndexByte(expanded, 0) >= 0 {
		return SourceRequest{}, errors.New("run reference must be trimmed, NUL-free, and at most 4096 bytes")
	}
	address, ref, found := strings.Cut(expanded, "@")
	if !found || strings.TrimSpace(ref) == "" || strings.Contains(ref, "@") || len(ref) > 1024 || strings.IndexByte(ref, 0) >= 0 {
		return SourceRequest{}, errors.New("run reference must use a project reference ending in @REF")
	}
	parts := strings.Split(address, "/")
	if len(parts) < 2 {
		return SourceRequest{}, errors.New("run reference must identify a GitLab project")
	}
	host, project := "", address
	first := parts[0]
	if len(parts) >= 3 && (strings.ContainsAny(first, ".:") || first == "localhost") {
		host = first
		project = strings.Join(parts[1:], "/")
	} else if repository != nil {
		host = repository.Host
	}
	if strings.ContainsAny(host, "/@?#\x00\r\n ") {
		return SourceRequest{}, errors.New("run reference host must be a hostname")
	}
	if !strings.Contains(project, "/") || !validRepositoryPath(project) {
		return SourceRequest{}, errors.New("run reference must identify a confined GitLab project path")
	}
	return SourceRequest{Host: host, Project: project, Ref: ref, File: file}, nil
}

func runStepInputs(value any, env map[string]string, present bool, maxInputs int) (map[string]any, error) {
	if !present {
		return nil, nil
	}
	mapping := configMap(value)
	if mapping == nil || len(mapping) > maxInputs {
		return nil, fmt.Errorf("run:inputs must be a mapping of at most %d values", maxInputs)
	}
	result := make(map[string]any, len(mapping))
	total := 0
	for name, value := range mapping {
		if !inputNamePattern.MatchString(name) {
			return nil, fmt.Errorf("run:inputs name %q is invalid", name)
		}
		expanded, err := expandRunStepInput(value, env, 0)
		if err != nil {
			return nil, fmt.Errorf("run:inputs %q: %w", name, err)
		}
		size := estimatedValueSize(expanded, 0)
		if size >= maxInputValueBytes {
			return nil, fmt.Errorf("run:inputs %q must be smaller than %d bytes", name, maxInputValueBytes)
		}
		total += size
		if total > maxInterpolatedSize {
			return nil, errors.New("run:inputs exceed the 8 MiB per-step limit")
		}
		result[name] = expanded
	}
	return result, nil
}

func expandRunStepInput(value any, env map[string]string, depth int) (any, error) {
	if depth > 16 {
		return nil, errors.New("run:inputs nesting exceeds 16 levels")
	}
	switch current := value.(type) {
	case string:
		return expandStringBounded(current, env)
	case []any:
		result := make([]any, len(current))
		for index, item := range current {
			expanded, err := expandRunStepInput(item, env, depth+1)
			if err != nil {
				return nil, err
			}
			result[index] = expanded
		}
		return result, nil
	case map[string]any:
		result := make(map[string]any, len(current))
		for key, item := range current {
			expanded, err := expandRunStepInput(item, env, depth+1)
			if err != nil {
				return nil, err
			}
			result[key] = expanded
		}
		return result, nil
	default:
		return value, nil
	}
}

func runStepEnvironment(parent map[string]string, raw any, present bool) (map[string]string, error) {
	result := make(map[string]string, len(parent))
	for key, value := range parent {
		result[key] = value
	}
	if !present {
		return result, nil
	}
	values := configMap(raw)
	if values == nil || len(values) > maxKeywordItems {
		return nil, errors.New("run:env must be a mapping of at most 100 string values")
	}
	total := 0
	for key, value := range values {
		text, ok := value.(string)
		if !ok || !variableNamePattern.MatchString(key) {
			return nil, errors.New("run:env requires valid environment names and string values")
		}
		expanded, err := expandStringBounded(text, parent)
		if err != nil {
			return nil, err
		}
		total += len(expanded)
		if total > MaxSourceBytes {
			return nil, errors.New("run:env expansion exceeds the 8 MiB per-step limit")
		}
		result[key] = expanded
	}
	return result, nil
}

func qualifyStepName(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "/" + name
}
