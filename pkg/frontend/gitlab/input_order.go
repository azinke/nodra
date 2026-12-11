package gitlab

import (
	"fmt"
	"reflect"
	"sort"

	"gopkg.in/yaml.v3"
)

type orderedInputEntry struct {
	key, value any
}

type orderedInputMap []orderedInputEntry

func inputArrayMappings(root *yaml.Node) map[*yaml.Node]bool {
	allowed := make(map[*yaml.Node]bool)
	visited := make(map[*yaml.Node]bool)
	var mark func(*yaml.Node)
	mark = func(node *yaml.Node) {
		node = resolveYAMLAlias(node)
		if node == nil || visited[node] {
			return
		}
		visited[node] = true
		if node.Kind == yaml.MappingNode {
			allowed[node] = true
		}
		for _, child := range node.Content {
			mark(child)
		}
	}
	markArray := func(node *yaml.Node) {
		node = resolveYAMLAlias(node)
		if node != nil && node.Kind == yaml.SequenceNode {
			mark(node)
		}
	}
	fields := func(node *yaml.Node) map[string]inputMappingNode {
		return inputMappingNodes(node, make(map[*yaml.Node]map[string]inputMappingNode))
	}
	definitions := func(node *yaml.Node) {
		for _, definition := range fields(node) {
			parts := fields(definition.value)
			markArray(parts["default"].value)
			markArray(parts["options"].value)
			rules := resolveYAMLAlias(parts["rules"].value)
			if rules != nil && rules.Kind == yaml.SequenceNode {
				for _, rule := range rules.Content {
					ruleFields := fields(rule)
					markArray(ruleFields["default"].value)
					markArray(ruleFields["options"].value)
				}
			}
		}
	}
	rootFields := fields(root)
	definitions(rootFields["inputs"].value)
	definitions(fields(rootFields["spec"].value)["inputs"].value)
	include := resolveYAMLAlias(rootFields["include"].value)
	if include != nil {
		entries := []*yaml.Node{include}
		if include.Kind == yaml.SequenceNode {
			entries = include.Content
		}
		for _, entry := range entries {
			for _, input := range fields(fields(entry)["inputs"].value) {
				markArray(input.value)
			}
		}
	}
	return allowed
}

func orderedProvidedInputs(inputs map[string]any, source map[string]string) map[string]any {
	result := make(map[string]any, len(inputs))
	for name, value := range inputs {
		result[name] = value
		if _, ok := value.([]any); !ok {
			continue
		}
		var document yaml.Node
		if err := yaml.Unmarshal([]byte(source[name]), &document); err != nil || len(document.Content) != 1 {
			continue
		}
		var decoded any
		if err := document.Content[0].Decode(&decoded); err == nil && reflect.DeepEqual(value, decoded) {
			result[name] = orderedInputValue(value, document.Content[0])
		}
	}
	return result
}

// orderedInputValue retains mapping order only inside input arrays. The normal
// configuration representation remains unchanged.
func orderedInputValue(value any, node *yaml.Node) any {
	node = resolveYAMLAlias(node)
	if node == nil {
		return value
	}
	switch current := value.(type) {
	case []any:
		if node.Kind != yaml.SequenceNode {
			return value
		}
		result := make([]any, len(current))
		for i, child := range current {
			if i < len(node.Content) {
				result[i] = orderedInputValue(child, node.Content[i])
			} else {
				result[i] = child
			}
		}
		return result
	case map[string]any, map[any]any:
		if node.Kind != yaml.MappingNode {
			return value
		}
		entries := orderedYAMLNodes(node, make(map[*yaml.Node]bool))
		result := make(orderedInputMap, 0, len(entries))
		for _, entry := range entries {
			var child any
			var ok bool
			switch m := current.(type) {
			case map[string]any:
				key, isString := entry.key.(string)
				if isString {
					child, ok = m[key]
				}
			case map[any]any:
				child, ok = m[entry.key]
			}
			if ok {
				result = append(result, orderedInputEntry{entry.key, orderedInputValue(child, entry.node)})
			}
		}
		return result
	default:
		return value
	}
}

type orderedYAMLEntry struct {
	key  any
	node *yaml.Node
}

func orderedYAMLNodes(node *yaml.Node, active map[*yaml.Node]bool) []orderedYAMLEntry {
	node = resolveYAMLAlias(node)
	if node == nil || node.Kind != yaml.MappingNode || active[node] {
		return nil
	}
	active[node] = true
	defer delete(active, node)
	var entries []orderedYAMLEntry
	positions := make(map[any]int)
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Tag == "!!merge" {
			merge := resolveYAMLAlias(value)
			if merge == nil {
				continue
			}
			sources := []*yaml.Node{merge}
			if merge.Kind == yaml.SequenceNode {
				sources = merge.Content
			}
			for _, source := range sources {
				for _, entry := range orderedYAMLNodes(source, active) {
					if _, exists := positions[entry.key]; !exists {
						positions[entry.key] = len(entries)
						entries = append(entries, entry)
					}
				}
			}
			continue
		}
		var decoded any
		if key.Kind != yaml.ScalarNode || key.Decode(&decoded) != nil {
			continue
		}
		if index, exists := positions[decoded]; exists {
			entries[index].node = value
		} else {
			positions[decoded] = len(entries)
			entries = append(entries, orderedYAMLEntry{decoded, value})
		}
	}
	return entries
}

func orderInputDefinitions(definitions map[string]any, node *yaml.Node) {
	nodes := inputMappingNodes(node, make(map[*yaml.Node]map[string]inputMappingNode))
	for name, raw := range definitions {
		definition := configMap(raw)
		parts := inputMappingNodes(nodes[name].value, make(map[*yaml.Node]map[string]inputMappingNode))
		if value, ok := definition["default"].([]any); ok {
			definition["default"] = orderedInputValue(value, parts["default"].value)
		}
		if rules, ok := definition["rules"].([]any); ok {
			ruleNodes := resolveYAMLAlias(parts["rules"].value)
			for i, rawRule := range rules {
				rule := configMap(rawRule)
				if value, ok := rule["default"].([]any); ok && ruleNodes != nil && i < len(ruleNodes.Content) {
					fields := inputMappingNodes(ruleNodes.Content[i], make(map[*yaml.Node]map[string]inputMappingNode))
					rule["default"] = orderedInputValue(value, fields["default"].value)
				}
			}
		}
	}
}

func orderIncludeInputs(value any, node *yaml.Node) {
	node = resolveYAMLAlias(node)
	if list, ok := value.([]any); ok {
		if node != nil && node.Kind == yaml.SequenceNode {
			for i, item := range list {
				if i < len(node.Content) {
					orderIncludeInputs(item, node.Content[i])
				}
			}
		}
		return
	}
	entry := configMap(value)
	if entry == nil {
		return
	}
	fields := inputMappingNodes(node, make(map[*yaml.Node]map[string]inputMappingNode))
	inputs := configMap(entry["inputs"])
	inputNodes := inputMappingNodes(fields["inputs"].value, make(map[*yaml.Node]map[string]inputMappingNode))
	for name, input := range inputs {
		if _, ok := input.([]any); ok {
			inputs[name] = orderedInputValue(input, inputNodes[name].value)
		}
	}
}

func plainInputValue(value any) any {
	switch current := value.(type) {
	case orderedInputMap:
		stringsOnly := true
		for _, entry := range current {
			if _, ok := entry.key.(string); !ok {
				stringsOnly = false
				break
			}
		}
		if stringsOnly {
			result := make(map[string]any, len(current))
			for _, entry := range current {
				result[entry.key.(string)] = plainInputValue(entry.value)
			}
			return result
		}
		result := make(map[any]any, len(current))
		for _, entry := range current {
			result[entry.key] = plainInputValue(entry.value)
		}
		return result
	case []any:
		result := make([]any, len(current))
		for i, child := range current {
			result[i] = plainInputValue(child)
		}
		return result
	case map[string]any:
		result := make(map[string]any, len(current))
		for key, child := range current {
			result[key] = plainInputValue(child)
		}
		return result
	case map[any]any:
		result := make(map[any]any, len(current))
		for key, child := range current {
			result[key] = plainInputValue(child)
		}
		return result
	default:
		return value
	}
}

func sortedMixedInputKeys(value map[any]any) []any {
	keys := make([]any, 0, len(value))
	for key := range value {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		return fmt.Sprintf("%T:%v", keys[i], keys[i]) < fmt.Sprintf("%T:%v", keys[j], keys[j])
	})
	return keys
}
