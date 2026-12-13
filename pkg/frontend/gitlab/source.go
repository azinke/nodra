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
	ctx                context.Context
	root               string
	rootFS             *os.Root
	variables          map[string]string
	invocation         engine.InvocationContext
	bytesRead          int64
	filesRead          int
	stack              map[string]bool
	sources            map[string]engine.Source
	origins            map[string]sourceMark
	sourceTree         *sourceTree
	capture            *[]markedSource
	index              *repositoryIndex
	ruleTrees          map[RepositoryContext]*repositoryIndex
	ruleTreeLookups    int
	globChecks         pathglob.Budget
	resolver           SourceResolver
	repository         *RepositoryContext
	remote             bool
	contexts           map[string]sourceContext
	offline            bool
	maxInputs          int
	maxSourceFiles     int
	allowDuplicateKeys bool
}

func (loader *sourceLoader) sourceFileLimit() int {
	if loader.maxSourceFiles < 1 {
		return DefaultMaxSourceFiles
	}
	return loader.maxSourceFiles
}

func (loader *sourceLoader) checkSourceFileLimit() error {
	limit := loader.sourceFileLimit()
	if loader.filesRead >= limit {
		return fmt.Errorf("GitLab configuration exceeds %d source files; increase gitlab.max_source_files or use --gitlab-max-source-files", limit)
	}
	return nil
}

func (loader *sourceLoader) inputLimit() int {
	if loader == nil || loader.maxInputs < 1 {
		return defaultMaxInputs
	}
	return loader.maxInputs
}

type sourceMark struct {
	file   string
	line   int
	column int
}

type sourceTree struct {
	mark      sourceMark
	children  map[string]*sourceTree
	ambiguous bool
}

type markedSource struct {
	config map[string]any
	tree   *sourceTree
}

type sourceError struct {
	mark sourceMark
	err  error
}

func (err *sourceError) Error() string { return err.err.Error() }
func (err *sourceError) Unwrap() error { return err.err }

func withSource(err error, file string, node *yaml.Node) error {
	var existing *sourceError
	if errors.As(err, &existing) {
		return err
	}
	mark := sourceMark{file: file}
	var located *yamlNodeError
	if errors.As(err, &located) {
		mark.line, mark.column = located.line, located.column
	} else if node != nil {
		mark.line, mark.column = node.Line, node.Column
	}
	return &sourceError{mark: mark, err: err}
}

func (loader *sourceLoader) load(path string, providedInputs map[string]any) (map[string]any, error) {
	resolved, data, err := loader.readLocalSource(path)
	if err != nil {
		return nil, err
	}
	return loader.loadData(resolved, data, providedInputs, nil, false)
}

func (loader *sourceLoader) readLocalSource(path string) (string, []byte, error) {
	if err := loader.ctx.Err(); err != nil {
		return "", nil, err
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return "", nil, fmt.Errorf("resolve included workflow: %w", err)
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return "", nil, fmt.Errorf("resolve GitLab CI source: %w", err)
	}
	if !within(loader.root, path) {
		return "", nil, invalidConfig(fmt.Errorf("GitLab CI source %q escapes the workspace", path))
	}
	relativePath, err := filepath.Rel(loader.root, path)
	if err != nil {
		return "", nil, invalidConfig(fmt.Errorf("GitLab CI source %q escapes the workspace", path))
	}
	if loader.stack[path] {
		return "", nil, invalidConfig(fmt.Errorf("GitLab include cycle at %q", path))
	}
	if err := loader.checkSourceFileLimit(); err != nil {
		return "", nil, invalidConfig(err)
	}
	info, err := loader.rootFS.Stat(relativePath)
	if err != nil {
		return "", nil, fmt.Errorf("inspect GitLab CI source %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return "", nil, invalidConfig(fmt.Errorf("GitLab CI source %q must be a regular file", path))
	}
	if info.Size() > MaxSourceBytes || loader.bytesRead+info.Size() > MaxSourceBytes {
		return "", nil, invalidConfig(errors.New("GitLab configuration exceeds 8 MiB"))
	}
	file, err := loader.rootFS.Open(relativePath)
	if err != nil {
		return "", nil, fmt.Errorf("open GitLab CI source %q: %w", path, err)
	}
	remaining := int64(MaxSourceBytes) - loader.bytesRead
	data, readErr := io.ReadAll(io.LimitReader(file, remaining+1))
	closeErr := file.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return "", nil, fmt.Errorf("read GitLab CI source %q: %w", path, err)
	}
	if int64(len(data)) > remaining {
		return "", nil, invalidConfig(errors.New("GitLab configuration exceeds 8 MiB"))
	}
	return path, data, nil
}

func (loader *sourceLoader) addSource(path string, data []byte) error {
	if err := loader.ctx.Err(); err != nil {
		return err
	}
	if loader.stack[path] {
		return invalidConfig(fmt.Errorf("GitLab include cycle at %q", path))
	}
	if err := loader.checkSourceFileLimit(); err != nil {
		return invalidConfig(err)
	}
	if int64(len(data)) > int64(MaxSourceBytes)-loader.bytesRead {
		return invalidConfig(errors.New("GitLab configuration exceeds 8 MiB"))
	}
	loader.bytesRead += int64(len(data))
	loader.filesRead++
	sum := sha256.Sum256(data)
	loader.sources[path] = engine.Source{Identity: path, Digest: hex.EncodeToString(sum[:])}
	return nil
}

func (loader *sourceLoader) loadData(path string, data []byte, providedInputs map[string]any, repository *RepositoryContext, remote bool) (map[string]any, error) {
	return loader.loadSource(path, data, providedInputs, sourceContext{repository: repository, remote: remote}, nil)
}

func (loader *sourceLoader) loadSource(path string, data []byte, providedInputs map[string]any, origin sourceContext, component *componentContext) (map[string]any, error) {
	if err := loader.addSource(path, data); err != nil {
		return nil, err
	}
	if loader.contexts == nil {
		loader.contexts = make(map[string]sourceContext)
	}
	loader.contexts[path] = origin

	bodyNode, spec, err := parseSourceDocuments(data, loader.allowDuplicateKeys)
	if err != nil {
		return nil, invalidConfig(withSource(fmt.Errorf("parse GitLab CI source %q: %w", path, err), path, nil))
	}
	loader.stack[path] = true
	defer delete(loader.stack, path)
	previousRepository, previousRemote := loader.repository, loader.remote
	loader.repository, loader.remote = origin.repository, origin.remote
	defer func() { loader.repository, loader.remote = previousRepository, previousRemote }()
	definitions, err := loader.inputDefinitions(path, spec, component, origin.template)
	if err != nil {
		return nil, err
	}
	inputs, err := resolveInputs(definitions, providedInputs)
	if err != nil {
		return nil, invalidConfig(withSource(fmt.Errorf("resolve inputs in %q: %w", path, err), path, nil))
	}
	componentValues, err := componentInterpolationValues(component, spec)
	if err != nil {
		return nil, invalidConfig(withSource(err, path, nil))
	}
	for key, value := range componentValues {
		inputs[key] = value
	}
	value, err := decodeYAMLNodeFromSource(bodyNode, make(map[*yaml.Node]bool), path)
	if err != nil {
		return nil, invalidConfig(withSource(fmt.Errorf("decode GitLab CI source %q: %w", path, err), path, nil))
	}
	mapping, ok := value.(map[string]any)
	if !ok {
		return nil, invalidConfig(fmt.Errorf("GitLab CI source %q must contain a mapping", path))
	}
	orderIncludeInputs(mapping["include"], mappingValue(bodyNode, "include"))
	value, err = interpolateInputsWithNode(mapping, bodyNode, inputs, loader.variables)
	if err != nil {
		return nil, invalidConfig(withSource(fmt.Errorf("interpolate GitLab CI source %q: %w", path, err), path, nil))
	}
	mapping = value.(map[string]any)

	merged, marks, err := loader.loadIncludesWithMarks(mapping["include"])
	if err != nil {
		return nil, sourceIncludeError(withSource(fmt.Errorf("GitLab include in %q: %w", path, err), path, mappingValue(bodyNode, "include")))
	}
	delete(mapping, "include")
	mapping = plainInputValue(mapping).(map[string]any)
	bodyMarks := sourceMarkTree(bodyNode, inputs, loader.variables, path)
	delete(bodyMarks.children, "include")
	deepMergeWithMarks(merged, mapping, marks, bodyMarks)
	loader.sourceTree = marks
	loader.origins = sourceTreeMarks(marks)
	if loader.capture != nil {
		*loader.capture = append(*loader.capture, markedSource{config: merged, tree: marks})
	}
	return merged, nil
}

// loadIncludesWithMarks mirrors the include grouping performed by loadInclude,
// so that intermediate deletions and replacements have the same precedence.
func (loader *sourceLoader) loadIncludesWithMarks(value any) (map[string]any, *sourceTree, error) {
	includes, err := includeList(value)
	if err != nil {
		return nil, nil, err
	}
	merged := make(map[string]any)
	marks := &sourceTree{children: make(map[string]*sourceTree)}
	for _, include := range includes {
		var captured []markedSource
		previous := loader.capture
		loader.capture = &captured
		child, err := loader.loadInclude(include)
		loader.capture = previous
		if err != nil {
			return nil, nil, err
		}
		group := make(map[string]any)
		groupMarks := &sourceTree{children: make(map[string]*sourceTree)}
		for _, item := range captured {
			deepMergeWithMarks(group, item.config, groupMarks, item.tree)
		}
		deepMergeWithMarks(merged, child, marks, groupMarks)
	}
	return merged, marks, nil
}

func cloneSourceTree(tree *sourceTree) *sourceTree {
	if tree == nil {
		return nil
	}
	copy := &sourceTree{mark: tree.mark, ambiguous: tree.ambiguous}
	if tree.children != nil {
		copy.children = make(map[string]*sourceTree, len(tree.children))
		for key, child := range tree.children {
			copy.children[key] = cloneSourceTree(child)
		}
	}
	return copy
}

func deepMergeWithMarks(destination, source map[string]any, dst, src *sourceTree) {
	deepMergeWithMarksAt(destination, source, dst, src, "")
}

func deepMergeWithMarksAt(destination, source map[string]any, dst, src *sourceTree, parent string) {
	if dst.children == nil {
		dst.children = make(map[string]*sourceTree)
	}
	for key, value := range source {
		var incoming *sourceTree
		if src != nil {
			incoming = src.children[key]
		}
		if sourceMap, ok := value.(map[string]any); ok {
			target, exists := destination[key].(map[string]any)
			if !exists {
				target = make(map[string]any)
				destination[key] = target
				delete(dst.children, key)
			}
			child := dst.children[key]
			if child == nil {
				child = &sourceTree{}
				dst.children[key] = child
			}
			if exists && len(target) > 0 && len(sourceMap) > 0 &&
				(incoming == nil || child.mark != incoming.mark) {
				child.ambiguous = true
			}
			child.mark = sourceMark{}
			if incoming != nil {
				child.mark = incoming.mark
				child.ambiguous = child.ambiguous || incoming.ambiguous
			}
			deepMergeWithMarksAt(target, sourceMap, child, incoming, key)
			continue
		}
		if value == nil && !(key == "services" && parent != "variables") {
			delete(destination, key)
			delete(dst.children, key)
			continue
		}
		destination[key] = value
		if incoming == nil {
			delete(dst.children, key)
		} else {
			dst.children[key] = cloneSourceTree(incoming)
		}
	}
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
