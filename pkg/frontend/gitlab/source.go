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
	"sort"
	"strings"

	"github.com/azinke/nodra/pkg/engine"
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
	ctx       context.Context
	root      string
	bytesRead int64
	filesRead int
	stack     map[string]bool
	sources   map[string]engine.Source
}

func (loader *sourceLoader) load(path string) (map[string]any, error) {
	if err := loader.ctx.Err(); err != nil {
		return nil, err
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve included workflow: %w", err)
	}
	if loader.stack[path] {
		return nil, invalidConfig(fmt.Errorf("GitLab include cycle at %q", path))
	}
	if loader.filesRead >= maxIncludeFiles {
		return nil, invalidConfig(fmt.Errorf("GitLab configuration exceeds %d source files", maxIncludeFiles))
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("inspect GitLab CI source %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, invalidConfig(fmt.Errorf("GitLab CI source %q must be a regular file", path))
	}
	if info.Size() > MaxSourceBytes || loader.bytesRead+info.Size() > MaxSourceBytes {
		return nil, invalidConfig(errors.New("GitLab configuration exceeds 8 MiB"))
	}
	file, err := os.Open(path)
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
	loader.bytesRead += int64(len(data))
	loader.filesRead++
	sum := sha256.Sum256(data)
	loader.sources[path] = engine.Source{Identity: path, Digest: hex.EncodeToString(sum[:])}

	document, err := parseDocument(data)
	if err != nil {
		return nil, invalidConfig(fmt.Errorf("parse GitLab CI source %q: %w", path, err))
	}
	value, err := nodeMapping(document)
	if err != nil {
		return nil, invalidConfig(fmt.Errorf("parse GitLab CI source %q: %w", path, err))
	}
	loader.stack[path] = true
	defer delete(loader.stack, path)

	merged := make(map[string]any)
	includes, err := includeList(value["include"])
	if err != nil {
		return nil, invalidConfig(fmt.Errorf("GitLab include in %q: %w", path, err))
	}
	for _, include := range includes {
		matches, err := loader.localIncludes(include)
		if err != nil {
			return nil, invalidConfig(fmt.Errorf("GitLab include in %q: %w", path, err))
		}
		for _, match := range matches {
			included, err := loader.load(match)
			if err != nil {
				return nil, err
			}
			deepMerge(merged, included)
		}
	}
	delete(value, "include")
	deepMerge(merged, value)
	return merged, nil
}

func (loader *sourceLoader) localIncludes(value any) ([]string, error) {
	local := ""
	switch include := value.(type) {
	case string:
		local = include
	case map[string]any:
		if len(include) != 1 {
			return nil, errors.New("only unconditional include:local is supported in this milestone")
		}
		var ok bool
		local, ok = include["local"].(string)
		if !ok {
			return nil, errors.New("only include:local is supported; remote, project, template, and component includes are not available")
		}
	default:
		return nil, errors.New("include entries must be local path strings or {local: PATH}")
	}
	if strings.Contains(local, "://") {
		return nil, errors.New("remote includes are not supported in this milestone")
	}
	local = strings.TrimLeft(filepath.FromSlash(local), string(filepath.Separator))
	pattern := filepath.Join(loader.root, filepath.FromSlash(local))
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, fmt.Errorf("invalid include:local pattern %q: %w", local, err)
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("include:local %q matched no files", local)
	}
	for i, match := range matches {
		resolved, err := filepath.EvalSymlinks(match)
		if err != nil {
			return nil, fmt.Errorf("resolve include:local %q: %w", local, err)
		}
		if !within(loader.root, resolved) {
			return nil, fmt.Errorf("include:local %q escapes the workspace", local)
		}
		matches[i] = resolved
	}
	sort.Strings(matches)
	return matches, nil
}

func within(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func includeList(value any) ([]any, error) {
	if value == nil {
		return nil, nil
	}
	switch include := value.(type) {
	case string, map[string]any:
		return []any{include}, nil
	case []any:
		return include, nil
	default:
		return nil, errors.New("include must be a path, mapping, or list")
	}
}

func parseDocument(data []byte) (*yaml.Node, error) {
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	var document yaml.Node
	if err := decoder.Decode(&document); err != nil {
		return nil, err
	}
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("document must contain one mapping")
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			if hasRootKey(document.Content[0], "spec") {
				return nil, &unsupportedTopLevelKeywordError{keyword: "spec"}
			}
			return nil, errors.New("file must contain exactly one YAML document")
		}
		return nil, err
	}
	if err := validateYAMLNode(document.Content[0], make(map[*yaml.Node]bool)); err != nil {
		return nil, err
	}
	return &document, nil
}

func hasRootKey(node *yaml.Node, name string) bool {
	if node == nil || node.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i]
		if key.Kind == yaml.ScalarNode && key.Tag == "!!str" && key.Value == name {
			return true
		}
	}
	return false
}

func validateYAMLNode(node *yaml.Node, visited map[*yaml.Node]bool) error {
	if node == nil || visited[node] {
		return nil
	}
	visited[node] = true
	if node.Tag == "!reference" {
		return errors.New("YAML !reference tags are not supported in this milestone")
	}
	if !supportedYAMLTag(node.Tag) {
		return fmt.Errorf("YAML tag %q is not supported in this milestone", node.Tag)
	}
	if node.Kind == yaml.AliasNode {
		return validateYAMLNode(node.Alias, visited)
	}
	if node.Kind == yaml.MappingNode {
		seen := make(map[string]bool)
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			if key.Tag == "!!merge" {
				if err := validateYAMLNode(value, visited); err != nil {
					return err
				}
				continue
			}
			if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
				return errors.New("mapping keys must be strings")
			}
			if seen[key.Value] {
				return fmt.Errorf("duplicate YAML key %q", key.Value)
			}
			seen[key.Value] = true
			if err := validateYAMLNode(value, visited); err != nil {
				return err
			}
		}
		return nil
	}
	for _, child := range node.Content {
		if err := validateYAMLNode(child, visited); err != nil {
			return err
		}
	}
	return nil
}

func supportedYAMLTag(tag string) bool {
	if strings.HasPrefix(tag, "tag:yaml.org,2002:") {
		tag = "!!" + strings.TrimPrefix(tag, "tag:yaml.org,2002:")
	}
	switch tag {
	case "", "!!null", "!!bool", "!!str", "!!int", "!!float", "!!timestamp",
		"!!binary", "!!seq", "!!map", "!!merge":
		return true
	default:
		return false
	}
}

func nodeMapping(node *yaml.Node) (map[string]any, error) {
	var value map[string]any
	if err := node.Decode(&value); err != nil {
		return nil, err
	}
	if value == nil {
		return nil, errors.New("document must be a mapping")
	}
	return value, nil
}

func deepMerge(destination, source map[string]any) {
	for key, value := range source {
		sourceMap, sourceIsMap := value.(map[string]any)
		if sourceIsMap {
			target, ok := destination[key].(map[string]any)
			if !ok {
				target = make(map[string]any)
				destination[key] = target
			}
			deepMerge(target, sourceMap)
			continue
		}
		if value == nil {
			delete(destination, key)
			continue
		}
		destination[key] = value
	}
}
