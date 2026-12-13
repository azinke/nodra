package gitlab

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	maxReferenceDepth   = 10
	maxReferenceValues  = 100_000
	maxYAMLDecodedNodes = 100_000
	maxYAMLAliasBytes   = 8 << 20
)

type referenceValue struct {
	path         []string
	source       string
	line, column int
}

type yamlNodeError struct {
	line, column int
	err          error
}

func (err *yamlNodeError) Error() string { return err.err.Error() }
func (err *yamlNodeError) Unwrap() error { return err.err }

func atYAMLNode(err error, node *yaml.Node) error {
	if err == nil || node == nil {
		return err
	}
	var located *yamlNodeError
	if errors.As(err, &located) {
		return err
	}
	return &yamlNodeError{line: node.Line, column: node.Column, err: err}
}

var yamlErrorLine = regexp.MustCompile(`(?:^| )line ([0-9]+):`)

type sourceSpec struct {
	inputs      map[string]any
	includes    []any
	includeNode *yaml.Node
	component   []string
}

func parseSourceDocuments(data []byte, allowDuplicates bool) (*yaml.Node, *sourceSpec, error) {
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	var documents []*yaml.Node
	for len(documents) < 3 {
		var document yaml.Node
		err := decoder.Decode(&document)
		if err == io.EOF {
			break
		}
		if err != nil {
			if match := yamlErrorLine.FindStringSubmatch(err.Error()); len(match) == 2 {
				line, parseErr := strconv.Atoi(match[1])
				if parseErr == nil {
					err = &yamlNodeError{line: line, err: err}
				}
			}
			return nil, nil, err
		}
		if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
			return nil, nil, atYAMLNode(errors.New("document must contain one mapping"), &document)
		}
		if allowDuplicates {
			if err := deduplicateYAMLNode(document.Content[0], make(map[*yaml.Node]bool)); err != nil {
				return nil, nil, err
			}
		}
		if err := validateYAMLNode(document.Content[0], make(map[*yaml.Node]bool)); err != nil {
			return nil, nil, err
		}
		documents = append(documents, &document)
	}
	if len(documents) == 0 {
		return nil, nil, errors.New("file must contain a YAML mapping")
	}
	if len(documents) == 1 {
		root := documents[0].Content[0]
		if hasRootKey(root, "spec") {
			definitions, err := parseSpecHeader(root)
			if err != nil {
				return nil, nil, err
			}
			if len(root.Content) != 2 {
				return nil, nil, atYAMLNode(errors.New("a spec header with a body must be separated from it by ---"), root)
			}
			return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}, definitions, nil
		}
		return root, nil, nil
	}
	if len(documents) != 2 {
		return nil, nil, errors.New("file must contain either one document or a spec header followed by one body document")
	}
	header := documents[0].Content[0]
	if !hasRootKey(header, "spec") {
		return nil, nil, atYAMLNode(errors.New("multiple YAML documents are supported only for a spec header and body"), header)
	}
	for i := 0; i+1 < len(header.Content); i += 2 {
		key := header.Content[i].Value
		if key != "spec" {
			return nil, nil, atYAMLNode(fmt.Errorf("spec header keyword %q is not supported", key), header.Content[i])
		}
	}
	definitions, err := parseSpecHeader(header)
	if err != nil {
		return nil, nil, err
	}
	return documents[1].Content[0], definitions, nil
}

func parseSpecHeader(header *yaml.Node) (result *sourceSpec, resultErr error) {
	specNode := mappingValue(header, "spec")
	defer func() { resultErr = atYAMLNode(resultErr, specNode) }()
	if specNode != nil && specNode.Kind == yaml.ScalarNode && specNode.Tag == "!!null" {
		return &sourceSpec{}, nil
	}
	if specNode == nil || specNode.Kind != yaml.MappingNode {
		return nil, errors.New("spec header must contain a mapping")
	}
	specValue, err := decodeYAMLNode(specNode, make(map[*yaml.Node]bool))
	if err != nil {
		return nil, fmt.Errorf("decode spec header: %w", err)
	}
	spec := configMap(specValue)
	parsed := &sourceSpec{}
	for key := range spec {
		switch key {
		case "inputs":
			parsed.inputs = configMap(spec[key])
			if parsed.inputs == nil {
				return nil, errors.New("spec:inputs must be a mapping")
			}
			orderInputDefinitions(parsed.inputs, mappingValue(specNode, key))
		case "include":
			var ok bool
			if parsed.includes, ok = spec[key].([]any); !ok || len(parsed.includes) == 0 {
				return nil, errors.New("spec:include must be a non-empty array")
			}
			parsed.includeNode = mappingValue(specNode, key)
		case "component":
			parsed.component, err = componentFields(spec[key])
			if err != nil {
				return nil, err
			}
		default:
			return nil, &unsupportedTopLevelKeywordError{keyword: "spec." + key}
		}
	}
	return parsed, nil
}

func mappingValue(mapping *yaml.Node, name string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Kind == yaml.ScalarNode && mapping.Content[i].Value == name {
			return mapping.Content[i+1]
		}
	}
	return nil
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

func validateYAMLNode(node *yaml.Node, visited map[*yaml.Node]bool) (resultErr error) {
	return validateYAMLNodeInArray(node, visited, inputArrayMappings(node))
}

func validateYAMLNodeInArray(node *yaml.Node, visited map[*yaml.Node]bool, allowed map[*yaml.Node]bool) (resultErr error) {
	if node == nil || visited[node] {
		return nil
	}
	defer func() { resultErr = atYAMLNode(resultErr, node) }()
	visited[node] = true
	if node.Tag == "!reference" {
		if node.Kind != yaml.SequenceNode {
			return errors.New("YAML !reference must contain a sequence path")
		}
		for _, part := range node.Content {
			if part.Kind != yaml.ScalarNode || part.Tag != "!!str" {
				return atYAMLNode(errors.New("YAML !reference path entries must be strings"), part)
			}
		}
		return nil
	}
	if !supportedYAMLTag(node.Tag) {
		return fmt.Errorf("YAML tag %q is not supported in this milestone", node.Tag)
	}
	if node.Kind == yaml.AliasNode {
		return validateYAMLNodeInArray(node.Alias, visited, allowed)
	}
	if node.Kind == yaml.MappingNode {
		seen := make(map[any]bool)
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			if key.Tag == "!!merge" {
				if err := validateYAMLNodeInArray(value, visited, allowed); err != nil {
					return err
				}
				continue
			}
			if key.Kind != yaml.ScalarNode || (!allowed[node] && key.Tag != "!!str") {
				return atYAMLNode(errors.New("mapping keys must be strings"), key)
			}
			var decodedKey any
			if err := key.Decode(&decodedKey); err != nil {
				return atYAMLNode(err, key)
			}
			if seen[decodedKey] {
				return atYAMLNode(fmt.Errorf("duplicate YAML key %q", key.Value), key)
			}
			seen[decodedKey] = true
			if err := validateYAMLNodeInArray(value, visited, allowed); err != nil {
				return err
			}
		}
		return nil
	}
	for _, child := range node.Content {
		if err := validateYAMLNodeInArray(child, visited, allowed); err != nil {
			return err
		}
	}
	return nil
}

func deduplicateYAMLNode(node *yaml.Node, visited map[*yaml.Node]bool) error {
	if node == nil || visited[node] {
		return nil
	}
	visited[node] = true
	if node.Kind == yaml.AliasNode {
		return deduplicateYAMLNode(node.Alias, visited)
	}
	for _, child := range node.Content {
		if err := deduplicateYAMLNode(child, visited); err != nil {
			return err
		}
	}
	if node.Kind != yaml.MappingNode {
		return nil
	}
	seen := make(map[any]bool)
	keep := make([]bool, len(node.Content)/2)
	for i := len(node.Content) - 2; i >= 0; i -= 2 {
		key := node.Content[i]
		if key.Tag == "!!merge" || key.Kind != yaml.ScalarNode {
			keep[i/2] = true
			continue
		}
		var decoded any
		if err := key.Decode(&decoded); err != nil {
			return atYAMLNode(err, key)
		}
		if !seen[decoded] {
			seen[decoded] = true
			keep[i/2] = true
		}
	}
	content := node.Content[:0]
	for i, retained := range keep {
		if retained {
			content = append(content, node.Content[2*i], node.Content[2*i+1])
		}
	}
	node.Content = content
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

func decodeYAMLNode(node *yaml.Node, active map[*yaml.Node]bool) (any, error) {
	budget := yamlDecodeBudget{}
	return decodeYAMLNodeWithBudget(node, active, "", &budget, false)
}

func decodeYAMLNodeFromSource(node *yaml.Node, active map[*yaml.Node]bool, source string) (any, error) {
	budget := yamlDecodeBudget{}
	return decodeYAMLNodeWithBudget(node, active, source, &budget, false)
}

type yamlDecodeBudget struct {
	nodes      int
	aliasBytes int
}

func decodeYAMLNodeWithBudget(node *yaml.Node, active map[*yaml.Node]bool, source string, budget *yamlDecodeBudget, aliasExpansion bool) (result any, resultErr error) {
	if node == nil {
		return nil, nil
	}
	defer func() { resultErr = atYAMLNode(resultErr, node) }()
	budget.nodes++
	if budget.nodes > maxYAMLDecodedNodes {
		return nil, fmt.Errorf("YAML alias expansion exceeds %d decoded nodes", maxYAMLDecodedNodes)
	}
	if aliasExpansion && node.Kind == yaml.ScalarNode {
		budget.aliasBytes += len(node.Value)
		if budget.aliasBytes > maxYAMLAliasBytes {
			return nil, fmt.Errorf("YAML alias expansion exceeds %d bytes", maxYAMLAliasBytes)
		}
	}
	if active[node] {
		return nil, errors.New("YAML alias cycle")
	}
	if node.Kind == yaml.AliasNode {
		if node.Alias == nil {
			return nil, errors.New("YAML alias has no target")
		}
		return decodeYAMLNodeWithBudget(node.Alias, active, source, budget, true)
	}
	if node.Tag == "!reference" {
		path := make([]string, len(node.Content))
		for i, part := range node.Content {
			path[i] = part.Value
		}
		if len(path) == 0 {
			return nil, errors.New("YAML !reference path must not be empty")
		}
		return referenceValue{path: path, source: source, line: node.Line, column: node.Column}, nil
	}
	if node.Kind == yaml.ScalarNode {
		var value any
		if err := node.Decode(&value); err != nil {
			return nil, err
		}
		return value, nil
	}
	active[node] = true
	defer delete(active, node)
	switch node.Kind {
	case yaml.SequenceNode:
		result := make([]any, 0, len(node.Content))
		for _, child := range node.Content {
			value, err := decodeYAMLNodeWithBudget(child, active, source, budget, aliasExpansion)
			if err != nil {
				return nil, err
			}
			result = append(result, value)
		}
		return result, nil
	case yaml.MappingNode:
		result := make(map[string]any, len(node.Content)/2)
		var mixed map[any]any
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i]
			if key.Tag != "!!merge" && (key.Kind != yaml.ScalarNode || key.Tag != "!!str") {
				mixed = make(map[any]any, len(node.Content)/2)
				break
			}
		}
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			if key.Tag == "!!merge" {
				merged, err := decodeYAMLNodeWithBudget(value, active, source, budget, aliasExpansion)
				if err != nil {
					return nil, err
				}
				if mixed == nil && yamlMergeHasMixedKeys(merged) {
					mixed = make(map[any]any, len(result))
					for key, child := range result {
						mixed[key] = child
					}
				}
				if mixed != nil {
					if err := mergeYAMLMixedDefaults(mixed, merged); err != nil {
						return nil, err
					}
				} else if err := mergeYAMLDefaults(result, merged); err != nil {
					return nil, err
				}
				continue
			}
			if key.Kind != yaml.ScalarNode {
				return nil, errors.New("mapping keys must be strings")
			}
			if aliasExpansion {
				budget.aliasBytes += len(key.Value)
				if budget.aliasBytes > maxYAMLAliasBytes {
					return nil, fmt.Errorf("YAML alias expansion exceeds %d bytes", maxYAMLAliasBytes)
				}
			}
			decoded, err := decodeYAMLNodeWithBudget(value, active, source, budget, aliasExpansion)
			if err != nil {
				return nil, err
			}
			if mixed != nil {
				var decodedKey any
				if err := key.Decode(&decodedKey); err != nil {
					return nil, err
				}
				mixed[decodedKey] = decoded
			} else {
				result[key.Value] = decoded
			}
			if key.Value == "parallel" {
				annotateMatrixKeyOrder(decoded, value)
			}
		}
		if mixed != nil {
			return mixed, nil
		}
		return result, nil
	default:
		return nil, fmt.Errorf("unsupported YAML node kind %d", node.Kind)
	}
}

func yamlMergeHasMixedKeys(value any) bool {
	switch value := value.(type) {
	case map[any]any:
		return true
	case []any:
		for _, child := range value {
			if yamlMergeHasMixedKeys(child) {
				return true
			}
		}
	}
	return false
}

// annotateMatrixKeyOrder records the declared key order of each decoded
// parallel:matrix entry, because decoded mappings are unordered.
func annotateMatrixKeyOrder(decoded any, node *yaml.Node) {
	parallel, ok := decoded.(map[string]any)
	if !ok {
		return
	}
	entries, ok := parallel["matrix"].([]any)
	if !ok {
		return
	}
	sequence := mappingValue(resolveYAMLAlias(node), "matrix")
	sequence = resolveYAMLAlias(sequence)
	if sequence == nil || sequence.Kind != yaml.SequenceNode || len(sequence.Content) != len(entries) {
		return
	}
	for i, item := range sequence.Content {
		entry, ok := entries[i].(map[string]any)
		item = resolveYAMLAlias(item)
		if !ok || item == nil || item.Kind != yaml.MappingNode {
			continue
		}
		order := make([]any, 0, len(item.Content)/2)
		for j := 0; j+1 < len(item.Content); j += 2 {
			if key := item.Content[j]; key.Kind == yaml.ScalarNode && key.Tag == "!!str" {
				order = append(order, key.Value)
			}
		}
		entry[matrixKeyOrderKey] = order
	}
}

func resolveYAMLAlias(node *yaml.Node) *yaml.Node {
	for depth := 0; node != nil && node.Kind == yaml.AliasNode && depth < 100; depth++ {
		node = node.Alias
	}
	return node
}

func mergeYAMLDefaults(destination map[string]any, value any) error {
	switch source := value.(type) {
	case map[string]any:
		for key, child := range source {
			if _, exists := destination[key]; !exists {
				destination[key] = child
			}
		}
	case []any:
		for _, item := range source {
			mapping, ok := item.(map[string]any)
			if !ok {
				return errors.New("YAML merge sequence entries must be mappings")
			}
			if err := mergeYAMLDefaults(destination, mapping); err != nil {
				return err
			}
		}
	default:
		return errors.New("YAML merge value must be a mapping or sequence of mappings")
	}
	return nil
}

func mergeYAMLMixedDefaults(destination map[any]any, value any) error {
	switch source := value.(type) {
	case map[string]any:
		for key, child := range source {
			if _, exists := destination[key]; !exists {
				destination[key] = child
			}
		}
	case map[any]any:
		for key, child := range source {
			if _, exists := destination[key]; !exists {
				destination[key] = child
			}
		}
	case []any:
		for _, child := range source {
			if err := mergeYAMLMixedDefaults(destination, child); err != nil {
				return err
			}
		}
	default:
		return errors.New("YAML merge value must be a mapping or sequence of mappings")
	}
	return nil
}

func resolveReferences(value any) (any, error) {
	expanded := 0
	expandedBytes := 0
	var resolve func(any, map[string]bool, int) (any, error)
	var lookup func([]string) (any, error)
	root := value
	lookup = func(path []string) (any, error) {
		current := root
		for _, part := range path {
			mapping, ok := current.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("YAML !reference path %q traverses a non-mapping value", strings.Join(path, "."))
			}
			var exists bool
			current, exists = mapping[part]
			if !exists {
				return nil, fmt.Errorf("YAML !reference path %q does not exist", strings.Join(path, "."))
			}
		}
		return current, nil
	}
	resolve = func(current any, visiting map[string]bool, depth int) (any, error) {
		if depth > maxReferenceDepth {
			return nil, fmt.Errorf("YAML !reference exceeds depth %d", maxReferenceDepth)
		}
		switch child := current.(type) {
		case referenceValue:
			key := strings.Join(child.path, "\x00")
			if visiting[key] {
				err := fmt.Errorf("YAML !reference cycle at %s:%d: %s", sourceLocation(child.source), child.line, strings.Join(child.path, "."))
				return nil, &sourceError{mark: sourceMark{file: child.source, line: child.line, column: child.column}, err: err}
			}
			visiting[key] = true
			target, err := lookup(child.path)
			if err != nil {
				err = fmt.Errorf("%w (at %s:%d)", err, sourceLocation(child.source), child.line)
				return nil, &sourceError{mark: sourceMark{file: child.source, line: child.line, column: child.column}, err: err}
			}
			expanded++
			if expanded > maxReferenceValues {
				return nil, fmt.Errorf("YAML !reference expansion exceeds %d values", maxReferenceValues)
			}
			expandedBytes += estimatedValueSize(target, 0)
			if expandedBytes > maxInterpolatedSize {
				return nil, fmt.Errorf("YAML !reference expansion exceeds %d bytes", maxInterpolatedSize)
			}
			result, err := resolve(target, visiting, depth+1)
			delete(visiting, key)
			return result, err
		case []any:
			result := make([]any, 0, len(child))
			for _, item := range child {
				if _, isReference := item.(referenceValue); isReference {
					referenced, err := resolve(item, visiting, depth)
					if err != nil {
						return nil, err
					}
					if values, ok := referenced.([]any); ok {
						expanded += len(values)
						if expanded > maxReferenceValues {
							return nil, fmt.Errorf("YAML !reference expansion exceeds %d values", maxReferenceValues)
						}
						result = append(result, values...)
						continue
					}
					result = append(result, referenced)
					continue
				}
				resolved, err := resolve(item, visiting, depth)
				if err != nil {
					return nil, err
				}
				result = append(result, resolved)
			}
			return result, nil
		case map[string]any:
			result := make(map[string]any, len(child))
			for key, item := range child {
				resolved, err := resolve(item, visiting, depth)
				if err != nil {
					return nil, err
				}
				result[key] = resolved
			}
			return result, nil
		default:
			return current, nil
		}
	}
	return resolve(value, make(map[string]bool), 0)
}

func sourceLocation(source string) string {
	if source == "" {
		return "configuration"
	}
	return source
}

// sourceMarkTree follows the decoder's YAML merge semantics before renaming
// interpolated keys, so aliases and explicit overrides retain their real marks.
func sourceMarkTree(root *yaml.Node, inputs map[string]any, variables map[string]string, source string) *sourceTree {
	var build func(*yaml.Node) *sourceTree
	nodes := make(map[*yaml.Node]map[string]inputMappingNode)
	build = func(node *yaml.Node) *sourceTree {
		node = resolveYAMLAlias(node)
		result := &sourceTree{}
		if node == nil || node.Kind != yaml.MappingNode {
			return result
		}
		result.children = make(map[string]*sourceTree)
		for name, entry := range inputMappingNodes(node, nodes) {
			key := entry.key
			if key == nil || key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
				continue
			}
			child := build(entry.value)
			child.mark = sourceMark{file: source, line: key.Line, column: key.Column}
			result.children[name] = child
		}
		return result
	}
	var interpolateKeys func(*sourceTree)
	interpolateKeys = func(tree *sourceTree) {
		if tree == nil || tree.children == nil {
			return
		}
		children := make(map[string]*sourceTree, len(tree.children))
		for key, child := range tree.children {
			interpolateKeys(child)
			final, err := interpolateInputString(key, inputs, variables)
			name, ok := final.(string)
			if err == nil && ok {
				children[name] = child
			}
		}
		tree.children = children
	}
	tree := build(root)
	interpolateKeys(tree)
	return tree
}

func sourceTreeMarks(tree *sourceTree, path ...string) map[string]sourceMark {
	for _, key := range path {
		if tree == nil {
			return nil
		}
		tree = tree.children[key]
	}
	marks := make(map[string]sourceMark)
	if tree != nil {
		for key, child := range tree.children {
			if child != nil && child.mark.file != "" {
				marks[key] = child.mark
			}
		}
	}
	return marks
}

func sourceKeywordMarks(tree *sourceTree, path ...string) map[string]sourceMark {
	for _, key := range path {
		if tree == nil {
			return nil
		}
		tree = tree.children[key]
	}
	marks := make(map[string]sourceMark)
	if tree != nil {
		for key, child := range tree.children {
			if child != nil {
				if child.ambiguous {
					marks[key] = sourceMark{}
				} else if child.mark.file != "" {
					marks[key] = child.mark
				}
			}
		}
	}
	return marks
}
