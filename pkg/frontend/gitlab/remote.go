package gitlab

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
)

// SourceResolver is the only transport boundary used by configuration loading.
// Implementations must return bounded data and an immutable canonical identity.
type SourceResolver interface {
	Resolve(context.Context, SourceRequest) (ResolvedSource, error)
}

// SessionSourceResolver isolates mutable ref snapshots to one loaded graph.
type SessionSourceResolver interface {
	NewSession() SourceResolver
}

// OfflineSourceResolver guarantees cache-only resolution without transport.
// Offline loads reject injected resolvers that do not implement this port.
type OfflineSourceResolver interface {
	ResolveCached(context.Context, SourceRequest) (ResolvedSource, error)
}

type SourceRequest struct {
	URL, Host, Project, Ref, File, Template string
	// Component names the CI/CD component when File is a component template.
	Component string
	Offline   bool
}

// RepositoryContext keeps nested local includes at the same immutable revision.
type RepositoryContext struct {
	Host, Project, Ref string
}

type ResolvedSource struct {
	Identity   string
	Data       []byte
	Digest     string
	Repository *RepositoryContext
	// ComponentVersion is the resolved Catalog release, when applicable.
	ComponentVersion string
}

type sourceContext struct {
	repository *RepositoryContext
	remote     bool
	template   bool
}

type remoteTransportError struct{ err error }

func (err remoteTransportError) Error() string { return err.err.Error() }
func (err remoteTransportError) Unwrap() error { return err.err }

func sourceIncludeError(err error) error {
	var transport remoteTransportError
	if errors.As(err, &transport) {
		return err
	}
	return invalidConfig(err)
}

// loadPipelineIncludes resolves a child graph in the declaring source's repository.
func (loader *sourceLoader) loadPipelineIncludes(value any, originIdentity string) (map[string]any, error) {
	previousRepository, previousRemote := loader.repository, loader.remote
	if originIdentity != "" {
		origin, exists := loader.contexts[originIdentity]
		if !exists {
			return nil, fmt.Errorf("unknown declaring GitLab source %q", originIdentity)
		}
		loader.repository, loader.remote = origin.repository, origin.remote
	}
	defer func() { loader.repository, loader.remote = previousRepository, previousRemote }()
	config, err := loader.loadIncludes(value)
	if err != nil {
		return nil, sourceIncludeError(err)
	}
	return config, nil
}

func (loader *sourceLoader) loadIncludes(value any) (map[string]any, error) {
	config, marks, err := loader.loadIncludesWithMarks(value)
	if err != nil {
		return nil, err
	}
	loader.sourceTree = marks
	loader.origins = sourceTreeMarks(marks)
	return config, nil
}

func (loader *sourceLoader) loadInclude(value any) (map[string]any, error) {
	entry, ok := value.(map[string]any)
	if text, isString := value.(string); isString {
		key := "local"
		if strings.Contains(text, "://") {
			key = "remote"
		}
		entry, ok = map[string]any{key: text}, true
	}
	if !ok {
		return nil, errors.New("include entries must be path strings or mappings")
	}
	if rules, exists := entry["rules"]; exists {
		enabled, err := loader.evaluateIncludeRules(rules)
		if err != nil || !enabled {
			return map[string]any{}, err
		}
	}
	var inputs map[string]any
	if raw, exists := entry["inputs"]; exists {
		inputs = configMap(raw)
		if inputs == nil {
			return nil, errors.New("include:inputs must be a mapping")
		}
	}
	kind := ""
	for _, key := range []string{"local", "remote", "project", "template", "component"} {
		if _, exists := entry[key]; exists {
			if kind != "" {
				return nil, errors.New("include must specify exactly one source kind")
			}
			kind = key
		}
	}
	if kind == "" {
		return nil, errors.New("include must specify local, remote, project, template, or component")
	}
	for key := range entry {
		if key != kind && key != "rules" && key != "inputs" && !(kind == "project" && (key == "file" || key == "ref")) {
			return nil, fmt.Errorf("include keyword %q is not supported", key)
		}
	}
	text, ok := entry[kind].(string)
	if !ok || text == "" {
		return nil, fmt.Errorf("include:%s must be a non-empty string", kind)
	}
	if kind == "local" && !loader.remote {
		matches, _, err := loader.includeMatches(text, inputs)
		if err != nil {
			return nil, err
		}
		merged := make(map[string]any)
		for _, match := range matches {
			child, err := loader.load(match, inputs)
			if err != nil {
				return nil, err
			}
			deepMerge(merged, child)
		}
		return merged, nil
	}
	request, files, err := loader.includeSourceRequest(kind, text, entry)
	if err != nil {
		return nil, err
	}
	merged := make(map[string]any)
	for _, file := range files {
		request.File = file
		source, err := loader.resolveSource(request)
		if kind == "component" && errors.Is(err, ErrSourceNotFound) {
			request.File = strings.TrimSuffix(file, ".yml") + "/template.yml"
			source, err = loader.resolveSource(request)
		}
		if err != nil {
			return nil, fmt.Errorf("include:%s: %w", kind, err)
		}
		var component *componentContext
		if kind == "component" {
			component = &componentContext{
				name: request.Component, reference: request.Ref, version: source.ComponentVersion,
			}
			if source.Repository != nil {
				component.sha = source.Repository.Ref
			}
		}
		origin := sourceContext{repository: source.Repository, remote: true, template: kind == "template"}
		child, err := loader.loadSource(source.Identity, source.Data, inputs, origin, component)
		if err != nil {
			return nil, err
		}
		deepMerge(merged, child)
	}
	return merged, nil
}

func (loader *sourceLoader) includeSourceRequest(kind, text string, entry map[string]any) (SourceRequest, []string, error) {
	request := SourceRequest{}
	var ok bool
	switch kind {
	case "local":
		if loader.repository == nil {
			return request, nil, errors.New("include:local in a remote URL has no repository context")
		}
		request.Host, request.Project, request.Ref = loader.repository.Host, loader.repository.Project, loader.repository.Ref
		request.File = text
	case "remote":
		request.URL = text
	case "project":
		request.Project = text
		if loader.repository != nil {
			request.Host = loader.repository.Host
		}
		if ref, exists := entry["ref"]; exists {
			request.Ref, ok = ref.(string)
			if !ok || request.Ref == "" {
				return request, nil, errors.New("include:ref must be a non-empty string")
			}
		}
	case "template":
		request.Template = text
		if loader.repository != nil {
			request.Host = loader.repository.Host
		}
	case "component":
		expanded, err := expandStringBounded(text, loader.variables)
		if err != nil {
			return request, nil, err
		}
		address, ref, found := strings.Cut(expanded, "@")
		parts := strings.Split(address, "/")
		if !found || ref == "" || len(parts) < 4 || strings.Contains(ref, "@") {
			return request, nil, errors.New("include:component requires host/project/component@ref")
		}
		request.Host, request.Project, request.Ref = parts[0], strings.Join(parts[1:len(parts)-1], "/"), ref
		name := parts[len(parts)-1]
		if name == "" || name == "." || name == ".." {
			return request, nil, errors.New("invalid component name")
		}
		request.Component = name
		request.File = "templates/" + name + ".yml"
	}
	files := []string{request.File}
	if kind == "project" {
		switch raw := entry["file"].(type) {
		case string:
			files = []string{raw}
		case []any:
			files = nil
			for _, item := range raw {
				file, ok := item.(string)
				if !ok {
					return request, nil, errors.New("include:file entries must be strings")
				}
				files = append(files, file)
			}
		default:
			return request, nil, errors.New("include:project requires file string or list")
		}
		if len(files) == 0 {
			return request, nil, errors.New("include:file must not be empty")
		}
	}
	return request, files, nil
}

func (loader *sourceLoader) resolveSource(request SourceRequest) (ResolvedSource, error) {
	if loader.resolver == nil {
		return ResolvedSource{}, errors.New("remote configuration requires an explicitly configured source resolver")
	}
	if err := loader.checkSourceFileLimit(); err != nil {
		return ResolvedSource{}, err
	}
	if loader.bytesRead >= MaxSourceBytes {
		return ResolvedSource{}, errors.New("GitLab configuration exceeds 8 MiB")
	}
	return loader.fetchSource(request)
}

func (loader *sourceLoader) fetchSource(request SourceRequest) (ResolvedSource, error) {
	if loader.resolver == nil {
		return ResolvedSource{}, errors.New("remote configuration requires an explicitly configured source resolver")
	}
	if request.File != "" {
		file := strings.TrimPrefix(request.File, "/")
		if file == "" || path.Clean(file) != file || strings.ContainsAny(file, "*?[{\\") || strings.HasPrefix(file, "../") {
			return ResolvedSource{}, errors.New("repository include file must be a literal confined repository path")
		}
		request.File = file
	}
	request.Offline = loader.offline
	var source ResolvedSource
	var err error
	if loader.offline {
		cached, ok := loader.resolver.(OfflineSourceResolver)
		if !ok {
			return ResolvedSource{}, errors.New("offline remote configuration requires a cache-only source resolver")
		}
		source, err = cached.ResolveCached(loader.ctx, request)
	} else {
		source, err = loader.resolver.Resolve(loader.ctx, request)
	}
	if err != nil {
		var config configError
		if errors.As(err, &config) {
			return ResolvedSource{}, err
		}
		return ResolvedSource{}, remoteTransportError{err: err}
	}
	if source.Identity == "" {
		return ResolvedSource{}, errors.New("resolver returned an empty source identity")
	}
	if source.Digest != "" && source.Digest != sourceDigest(source.Data) {
		return ResolvedSource{}, errors.New("resolver returned an invalid source digest")
	}
	return source, nil
}
