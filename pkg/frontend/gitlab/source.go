package gitlab

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/pathglob"
	"gopkg.in/yaml.v3"
)

type configError struct{ err error }

func (err configError) Error() string { return err.err.Error() }

func (err configError) Unwrap() error { return err.err }

type unsupportedTopLevelKeywordError struct{ keyword string }

func (err *unsupportedTopLevelKeywordError) Error() string {
	return fmt.Sprintf("top-level GitLab keyword %q is not supported", err.keyword)
}

func invalidConfig(err error) error {
	return configError{err: err}
}

type sourceLoader struct {
	ctx        context.Context
	root       string
	rootFS     *os.Root
	variables  map[string]string
	invocation engine.InvocationContext
	bytesRead  int64
	filesRead  int
	stack      map[string]bool
	sources    map[string]engine.Source
	origins    map[string]sourceMark
	index      *repositoryIndex
	globChecks pathglob.Budget
	resolver   SourceResolver
	repository *RepositoryContext
	remote     bool
	contexts   map[string]sourceContext
	offline    bool
}

type sourceMark struct {
	file   string
	line   int
	column int
}

func (loader *sourceLoader) load(path string, providedInputs map[string]any) (map[string]any, error) {
	if err := loader.ctx.Err(); err != nil {
		return nil, err
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve included workflow: %w", err)
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("resolve GitLab CI source: %w", err)
	}
	if !within(loader.root, path) {
		return nil, invalidConfig(fmt.Errorf("GitLab CI source %q escapes the workspace", path))
	}
	relativePath, err := filepath.Rel(loader.root, path)
	if err != nil {
		return nil, invalidConfig(fmt.Errorf("GitLab CI source %q escapes the workspace", path))
	}
	if loader.stack[path] {
		return nil, invalidConfig(fmt.Errorf("GitLab include cycle at %q", path))
	}
	if loader.filesRead >= maxIncludeFiles {
		return nil, invalidConfig(fmt.Errorf("GitLab configuration exceeds %d source files", maxIncludeFiles))
	}
	info, err := loader.rootFS.Stat(relativePath)
	if err != nil {
		return nil, fmt.Errorf("inspect GitLab CI source %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, invalidConfig(fmt.Errorf("GitLab CI source %q must be a regular file", path))
	}
	if info.Size() > MaxSourceBytes || loader.bytesRead+info.Size() > MaxSourceBytes {
		return nil, invalidConfig(errors.New("GitLab configuration exceeds 8 MiB"))
	}
	file, err := loader.rootFS.Open(relativePath)
	if err != nil {
		return nil, fmt.Errorf("open GitLab CI source %q: %w", path, err)
	}
	remaining := int64(MaxSourceBytes) - loader.bytesRead
	data, readErr := io.ReadAll(io.LimitReader(file, remaining+1))
	closeErr := file.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return nil, fmt.Errorf("read GitLab CI source %q: %w", path, err)
	}
	if int64(len(data)) > remaining {
		return nil, invalidConfig(errors.New("GitLab configuration exceeds 8 MiB"))
	}
	return loader.loadData(path, data, providedInputs, nil, false)
}

func (loader *sourceLoader) loadData(path string, data []byte, providedInputs map[string]any, repository *RepositoryContext, remote bool) (map[string]any, error) {
	if err := loader.ctx.Err(); err != nil {
		return nil, err
	}
	if loader.stack[path] {
		return nil, invalidConfig(fmt.Errorf("GitLab include cycle at %q", path))
	}
	if loader.filesRead >= maxIncludeFiles {
		return nil, invalidConfig(fmt.Errorf("GitLab configuration exceeds %d source files", maxIncludeFiles))
	}
	if int64(len(data)) > int64(MaxSourceBytes)-loader.bytesRead {
		return nil, invalidConfig(errors.New("GitLab configuration exceeds 8 MiB"))
	}
	loader.bytesRead += int64(len(data))
	loader.filesRead++
	sum := sha256.Sum256(data)
	loader.sources[path] = engine.Source{Identity: path, Digest: hex.EncodeToString(sum[:])}
	if loader.contexts == nil {
		loader.contexts = make(map[string]sourceContext)
	}
	loader.contexts[path] = sourceContext{repository: repository, remote: remote}

	bodyNode, definitions, err := parseSourceDocuments(data)
	if err != nil {
		return nil, invalidConfig(fmt.Errorf("parse GitLab CI source %q: %w", path, err))
	}
	inputs, err := resolveInputs(definitions, providedInputs)
	if err != nil {
		return nil, invalidConfig(fmt.Errorf("resolve inputs in %q: %w", path, err))
	}
	value, err := decodeYAMLNodeFromSource(bodyNode, make(map[*yaml.Node]bool), path)
	if err != nil {
		return nil, invalidConfig(fmt.Errorf("decode GitLab CI source %q: %w", path, err))
	}
	mapping, ok := value.(map[string]any)
	if !ok {
		return nil, invalidConfig(fmt.Errorf("GitLab CI source %q must contain a mapping", path))
	}
	value, err = interpolateInputs(mapping, inputs, loader.variables)
	if err != nil {
		return nil, invalidConfig(fmt.Errorf("interpolate GitLab CI source %q: %w", path, err))
	}
	mapping = value.(map[string]any)
	loader.stack[path] = true
	defer delete(loader.stack, path)
	previousRepository, previousRemote := loader.repository, loader.remote
	loader.repository, loader.remote = repository, remote
	defer func() { loader.repository, loader.remote = previousRepository, previousRemote }()

	merged, err := loader.loadIncludes(mapping["include"])
	if err != nil {
		return nil, sourceIncludeError(fmt.Errorf("GitLab include in %q: %w", path, err))
	}
	delete(mapping, "include")
	for key, mark := range sourceMarks(bodyNode, inputs, loader.variables, path) {
		loader.origins[key] = mark
	}
	deepMerge(merged, mapping)
	return merged, nil
}

func within(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func deepMerge(destination, source map[string]any) {
	deepMergeAt(destination, source, "")
}

func deepMergeAt(destination, source map[string]any, parent string) {
	for key, value := range source {
		sourceMap, sourceIsMap := value.(map[string]any)
		if sourceIsMap {
			target, ok := destination[key].(map[string]any)
			if !ok {
				target = make(map[string]any)
				destination[key] = target
			}
			deepMergeAt(target, sourceMap, key)
			continue
		}
		if value == nil {
			// A null service list removes an extended list before defaults apply.
			if key == "services" && parent != "variables" {
				destination[key] = nil
				continue
			}
			delete(destination, key)
			continue
		}
		destination[key] = value
	}
}
