package gitlab

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

const (
	defaultMaxInputs    = 512
	maxInputValueBytes  = 1_000_000
	maxInputExpression  = 1024
	maxInterpolatedSize = 8 << 20
)

var inputNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

type inputDefinition struct {
	name        string
	kind        string
	defaultVal  any
	hasDefault  bool
	options     []any
	regex       *regexp.Regexp
	description string
	rules       []inputRule
}

type inputRule struct {
	condition  string
	references []string
	options    []any
	defaultVal any
	hasDefault bool
}

var conditionalInputPattern = regexp.MustCompile(`\$\[\[\s*inputs\.([A-Za-z0-9_-]+)\s*\]\]`)

func parseInputDefinitions(value any, maxInputs int) (map[string]inputDefinition, error) {
	raw := configMap(value)
	if value != nil && raw == nil {
		return nil, errors.New("spec:inputs must be a mapping")
	}
	if len(raw) > maxInputs {
		return nil, fmt.Errorf("spec:inputs exceeds the maximum of %d inputs", maxInputs)
	}
	definitions := make(map[string]inputDefinition, len(raw))
	for name, value := range raw {
		if !inputNamePattern.MatchString(name) {
			return nil, fmt.Errorf("input name %q must contain only letters, digits, or underscores", name)
		}
		entry := configMap(value)
		if value != nil && entry == nil {
			return nil, fmt.Errorf("input %q must be a mapping", name)
		}
		for key := range entry {
			if key != "type" && key != "default" && key != "options" && key != "regex" && key != "description" && key != "rules" {
				return nil, fmt.Errorf("input %q keyword %q is not supported", name, key)
			}
		}
		definition := inputDefinition{name: name, kind: "string"}
		if rawKind, exists := entry["type"]; exists {
			kind, ok := rawKind.(string)
			if !ok || (kind != "string" && kind != "number" && kind != "boolean" && kind != "array") {
				return nil, fmt.Errorf("input %q type must be string, number, boolean, or array", name)
			}
			definition.kind = kind
		}
		if rawDefault, exists := entry["default"]; exists {
			definition.defaultVal, definition.hasDefault = rawDefault, true
		}
		if rawOptions, exists := entry["options"]; exists {
			options, ok := rawOptions.([]any)
			if !ok || len(options) == 0 || len(options) > 100 {
				return nil, fmt.Errorf("input %q options must be a non-empty list of at most 100 values", name)
			}
			definition.options = options
		}
		if rawRegex, exists := entry["regex"]; exists {
			pattern, ok := rawRegex.(string)
			if !ok || len(pattern) > 1024 {
				return nil, fmt.Errorf("input %q regex must be a string of at most 1024 bytes", name)
			}
			compiled, err := regexp.Compile(pattern)
			if err != nil {
				return nil, fmt.Errorf("input %q regex is invalid: %w", name, err)
			}
			if definition.kind != "string" {
				return nil, fmt.Errorf("input %q regex is only supported for string inputs", name)
			}
			definition.regex = compiled
		}
		if rawDescription, exists := entry["description"]; exists {
			description, ok := rawDescription.(string)
			if !ok || len(description) > 1024 {
				return nil, fmt.Errorf("input %q description must be a string of at most 1024 bytes", name)
			}
			definition.description = description
		}
		for _, option := range definition.options {
			if !inputOptionMatchesType(definition.kind, option) {
				return nil, fmt.Errorf("input %q options must match the declared %s type", name, definition.kind)
			}
			if definition.regex != nil {
				text, ok := option.(string)
				if !ok || !definition.regex.MatchString(text) {
					return nil, fmt.Errorf("input %q option does not match its declared regex", name)
				}
			}
		}
		if rawRules, exists := entry["rules"]; exists {
			if definition.hasDefault || definition.options != nil {
				return nil, fmt.Errorf("input %q cannot combine rules with default or options", name)
			}
			rules, ok := rawRules.([]any)
			if !ok || len(rules) == 0 || len(rules) > 100 {
				return nil, fmt.Errorf("input %q rules must be a non-empty list of at most 100 rules", name)
			}
			for index, rawRule := range rules {
				rule, err := parseInputRule(name, definition, rawRule, index == len(rules)-1)
				if err != nil {
					return nil, err
				}
				definition.rules = append(definition.rules, rule)
			}
		}
		definitions[name] = definition
	}
	for name, definition := range definitions {
		for _, rule := range definition.rules {
			for _, reference := range rule.references {
				if _, exists := definitions[reference]; !exists {
					return nil, fmt.Errorf("input %q rule references unknown input %q", name, reference)
				}
			}
		}
	}
	return definitions, nil
}

func parseInputRule(name string, definition inputDefinition, value any, last bool) (inputRule, error) {
	entry := configMap(value)
	if entry == nil {
		return inputRule{}, fmt.Errorf("input %q rule must be a mapping", name)
	}
	for key := range entry {
		if key != "if" && key != "default" && key != "options" {
			return inputRule{}, fmt.Errorf("input %q rule keyword %q is not supported", name, key)
		}
	}
	var rule inputRule
	if rawCondition, exists := entry["if"]; exists {
		condition, ok := rawCondition.(string)
		if !ok || strings.TrimSpace(condition) == "" {
			return rule, fmt.Errorf("input %q rule if must be a non-empty string", name)
		}
		rule.condition = conditionalInputPattern.ReplaceAllStringFunc(condition, func(match string) string {
			reference := conditionalInputPattern.FindStringSubmatch(match)[1]
			rule.references = append(rule.references, reference)
			return fmt.Sprintf("$INPUT_%d", len(rule.references)-1)
		})
		if strings.Contains(rule.condition, "$[[") || len(rule.references) == 0 {
			return rule, fmt.Errorf("input %q rule if must reference inputs with $[[ inputs.NAME ]]", name)
		}
		if err := validateExpression(rule.condition); err != nil {
			return rule, fmt.Errorf("input %q rule: %w", name, err)
		}
		tokens, _ := tokenizeExpression(rule.condition)
		for _, token := range tokens {
			if token.kind == "variable" && !strings.HasPrefix(token.text, "INPUT_") {
				return rule, fmt.Errorf("input %q rule cannot reference CI/CD variables", name)
			}
		}
	} else if !last {
		return rule, fmt.Errorf("input %q fallback rule must be last", name)
	}
	if options, exists := entry["options"]; exists {
		var ok bool
		rule.options, ok = options.([]any)
		if !ok || len(rule.options) == 0 || len(rule.options) > 100 {
			return rule, fmt.Errorf("input %q rule options must contain 1 to 100 values", name)
		}
		for _, option := range rule.options {
			if !inputOptionMatchesType(definition.kind, option) {
				return rule, fmt.Errorf("input %q rule options must match the declared %s type", name, definition.kind)
			}
			if definition.regex != nil && !definition.regex.MatchString(option.(string)) {
				return rule, fmt.Errorf("input %q rule option does not match its declared regex", name)
			}
		}
	}
	rule.defaultVal, rule.hasDefault = entry["default"]
	if rule.condition == "" && len(rule.options) == 0 && !rule.hasDefault {
		return rule, fmt.Errorf("input %q fallback rule must define a default or options", name)
	}
	if len(rule.options) > 0 && (!rule.hasDefault || rule.defaultVal == nil) {
		return rule, fmt.Errorf("input %q rule options require a default listed in the options", name)
	}
	if rule.hasDefault && rule.defaultVal != nil {
		definition.options = rule.options
		if _, err := validateInputValue(definition, rule.defaultVal); err != nil {
			return rule, err
		}
	}
	return rule, nil
}

func resolveInputs(definitions map[string]inputDefinition, provided map[string]any) (map[string]any, error) {
	for name := range provided {
		if _, exists := definitions[name]; !exists {
			return nil, fmt.Errorf("unknown input %q", name)
		}
	}
	values := make(map[string]any, len(definitions))
	active := make(map[string]bool)
	var resolve func(string) (any, error)
	resolve = func(name string) (any, error) {
		if value, exists := values[name]; exists {
			return value, nil
		}
		if active[name] {
			return nil, fmt.Errorf("conditional input dependency cycle at %q", name)
		}
		active[name] = true
		defer delete(active, name)
		definition := definitions[name]
		if len(definition.rules) > 0 {
			for _, rule := range definition.rules {
				inputs := make(map[string]expressionToken, len(rule.references))
				for index, reference := range rule.references {
					value, err := resolve(reference)
					if err != nil {
						return nil, err
					}
					if _, array := value.([]any); array {
						return nil, fmt.Errorf("input %q rule cannot compare array input %q", name, reference)
					}
					token := expressionToken{kind: "string", text: fmt.Sprint(value)}
					if _, boolean := value.(bool); boolean {
						token.kind = "literal"
					}
					inputs[fmt.Sprintf("INPUT_%d", index)] = token
				}
				matched := rule.condition == ""
				if !matched {
					tokens, _ := tokenizeExpression(rule.condition)
					for index, token := range tokens {
						if input, exists := inputs[token.text]; exists && token.kind == "variable" {
							tokens[index] = input
						}
					}
					var err error
					matched, err = evaluateExpressionTokens(tokens, nil)
					if err != nil {
						return nil, fmt.Errorf("input %q rule: %w", name, err)
					}
				}
				if matched {
					definition.defaultVal = rule.defaultVal
					definition.hasDefault = rule.hasDefault && rule.defaultVal != nil
					definition.options = rule.options
					break
				}
			}
		}
		value, exists := provided[name]
		if !exists {
			if !definition.hasDefault {
				return nil, fmt.Errorf("required input %q was not provided", name)
			}
			value = definition.defaultVal
		}
		converted, err := validateInputValue(definition, value)
		if err != nil {
			return nil, err
		}
		values[name] = converted
		return converted, nil
	}
	for name := range definitions {
		if _, err := resolve(name); err != nil {
			return nil, err
		}
	}
	return values, nil
}

func validateInputValue(definition inputDefinition, value any) (any, error) {
	if text, ok := value.(string); ok {
		switch definition.kind {
		case "number":
			if integer, err := strconv.ParseInt(text, 10, 64); err == nil {
				value = integer
			} else if decimal, parseErr := strconv.ParseFloat(text, 64); parseErr == nil && !math.IsInf(decimal, 0) && !math.IsNaN(decimal) {
				value = decimal
			}
		case "boolean":
			if parsed, err := strconv.ParseBool(text); err == nil {
				value = parsed
			}
		case "array":
			var document yaml.Node
			if err := yaml.Unmarshal([]byte(text), &document); err == nil && len(document.Content) == 1 {
				var parsed any
				if err := document.Content[0].Decode(&parsed); err == nil {
					value = orderedInputValue(parsed, document.Content[0])
				}
			}
		}
	}
	switch definition.kind {
	case "string":
		if _, ok := value.(string); !ok {
			return nil, fmt.Errorf("input %q must be a string", definition.name)
		}
	case "number":
		if _, ok := inputNumber(value); !ok {
			return nil, fmt.Errorf("input %q must be a number", definition.name)
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return nil, fmt.Errorf("input %q must be a boolean", definition.name)
		}
	case "array":
		if _, ok := value.([]any); !ok {
			return nil, fmt.Errorf("input %q must be an array", definition.name)
		}
	}
	if size := estimatedValueSize(value, 0); size >= maxInputValueBytes {
		return nil, fmt.Errorf("input %q must be smaller than %d bytes", definition.name, maxInputValueBytes)
	}
	if len(definition.options) > 0 {
		values := []any{value}
		if definition.kind == "array" {
			values = value.([]any)
		}
		for _, selected := range values {
			valid := false
			for _, option := range definition.options {
				if (definition.kind == "number" && numericInputsEqual(selected, option)) ||
					(definition.kind != "number" && reflect.DeepEqual(plainInputValue(selected), plainInputValue(option))) {
					valid = true
					break
				}
			}
			if !valid {
				return nil, fmt.Errorf("input %q contains a value not listed in its declared options", definition.name)
			}
		}
	}
	if definition.regex != nil {
		text := value.(string)
		if !definition.regex.MatchString(text) {
			return nil, fmt.Errorf("input %q does not match its declared regex", definition.name)
		}
	}
	return value, nil
}

func inputOptionMatchesType(kind string, value any) bool {
	switch kind {
	case "string":
		_, ok := value.(string)
		return ok
	case "number":
		_, ok := inputNumber(value)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "array":
		return true
	default:
		return false
	}
}

func inputNumber(value any) (*big.Rat, bool) {
	number := new(big.Rat)
	switch value := value.(type) {
	case int:
		number.SetInt64(int64(value))
	case int8:
		number.SetInt64(int64(value))
	case int16:
		number.SetInt64(int64(value))
	case int32:
		number.SetInt64(int64(value))
	case int64:
		number.SetInt64(value)
	case uint:
		number.SetUint64(uint64(value))
	case uint8:
		number.SetUint64(uint64(value))
	case uint16:
		number.SetUint64(uint64(value))
	case uint32:
		number.SetUint64(uint64(value))
	case uint64:
		number.SetUint64(value)
	case float32:
		return inputFloatNumber(float64(value))
	case float64:
		return inputFloatNumber(value)
	default:
		return nil, false
	}
	return number, true
}

func inputFloatNumber(value float64) (*big.Rat, bool) {
	if math.IsInf(value, 0) || math.IsNaN(value) {
		return nil, false
	}
	return new(big.Rat).SetFloat64(value), true
}

func numericInputsEqual(left, right any) bool {
	leftNumber, leftOK := inputNumber(left)
	rightNumber, rightOK := inputNumber(right)
	return leftOK && rightOK && leftNumber.Cmp(rightNumber) == 0
}

func estimatedValueSize(value any, depth int) int {
	if depth > 16 {
		return maxInputValueBytes + 1
	}
	switch current := value.(type) {
	case string:
		return len(current)
	case []any:
		size := 0
		for _, item := range current {
			size += estimatedValueSize(item, depth+1)
			if size > maxInputValueBytes {
				return size
			}
		}
		return size
	case map[string]any:
		size := 0
		for key, item := range current {
			size += len(key) + estimatedValueSize(item, depth+1)
			if size > maxInputValueBytes {
				return size
			}
		}
		return size
	case map[any]any:
		size := 0
		for key, item := range current {
			size += estimatedValueSize(key, depth+1) + estimatedValueSize(item, depth+1)
			if size > maxInputValueBytes {
				return size
			}
		}
		return size
	case orderedInputMap:
		size := 0
		for _, entry := range current {
			size += estimatedValueSize(entry.key, depth+1) + estimatedValueSize(entry.value, depth+1)
			if size > maxInputValueBytes {
				return size
			}
		}
		return size
	default:
		return 16
	}
}

func interpolateInputs(value any, inputs map[string]any, variables map[string]string) (any, error) {
	return interpolateInputsWithNode(value, nil, inputs, variables)
}

func interpolateInputsWithNode(value any, node *yaml.Node, inputs map[string]any, variables map[string]string) (any, error) {
	budget := 0
	nodes := make(map[*yaml.Node]map[string]inputMappingNode)
	return interpolateInputsAtNode(value, node, inputs, variables, &budget, nodes)
}

type inputMappingNode struct {
	key, value *yaml.Node
}

// inputMappingNodes follows the same merge precedence as decodeYAMLNodeWithBudget.
func inputMappingNodes(node *yaml.Node, cache map[*yaml.Node]map[string]inputMappingNode) map[string]inputMappingNode {
	node = resolveYAMLAlias(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	if entries, ok := cache[node]; ok {
		return entries
	}
	entries := make(map[string]inputMappingNode)
	cache[node] = entries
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
				for name, entry := range inputMappingNodes(source, cache) {
					if _, exists := entries[name]; !exists {
						entries[name] = entry
					}
				}
			}
		} else {
			entries[key.Value] = inputMappingNode{key: key, value: value}
		}
	}
	return entries
}

func interpolateInputsAtNode(value any, node *yaml.Node, inputs map[string]any, variables map[string]string, budget *int, nodes map[*yaml.Node]map[string]inputMappingNode) (any, error) {
	node = resolveYAMLAlias(node)
	switch current := value.(type) {
	case string:
		interpolated, err := interpolateInputString(current, inputs, variables)
		if err != nil {
			return nil, atYAMLNode(err, node)
		}
		if strings.Contains(current, "$[[") {
			*budget += estimatedValueSize(interpolated, 0)
			if *budget > maxInterpolatedSize {
				return nil, atYAMLNode(errors.New("input interpolation exceeds the 8 MiB per-source limit"), node)
			}
		}
		return interpolated, nil
	case []any:
		result := make([]any, 0, len(current))
		for i, child := range current {
			var childNode *yaml.Node
			if node != nil && node.Kind == yaml.SequenceNode && i < len(node.Content) {
				childNode = node.Content[i]
			}
			interpolated, err := interpolateInputsAtNode(child, childNode, inputs, variables, budget, nodes)
			if err != nil {
				return nil, err
			}
			original, isExpression := child.(string)
			if values, ok := interpolated.([]any); isExpression && wholeInputExpression(original) && ok {
				result = append(result, values...)
			} else {
				result = append(result, interpolated)
			}
		}
		return result, nil
	case orderedInputMap:
		result := make(orderedInputMap, len(current))
		seen := make(map[any]bool, len(current))
		for i, entry := range current {
			key, err := interpolateInputsAtNode(entry.key, nil, inputs, variables, budget, nodes)
			if err != nil {
				return nil, err
			}
			if key != nil && !reflect.TypeOf(key).Comparable() {
				return nil, errors.New("input interpolation in mapping keys must produce scalar values")
			}
			if seen[key] {
				return nil, fmt.Errorf("input interpolation produces duplicate mapping key %v", key)
			}
			seen[key] = true
			child, err := interpolateInputsAtNode(entry.value, nil, inputs, variables, budget, nodes)
			if err != nil {
				return nil, err
			}
			result[i] = orderedInputEntry{key, child}
		}
		return result, nil
	case map[string]any:
		result := make(map[string]any, len(current))
		entries := inputMappingNodes(node, nodes)
		for key, child := range current {
			entry := entries[key]
			if key == matrixKeyOrderKey && entry.value == nil && node != nil && node.Kind == yaml.MappingNode {
				// The decoder's synthetic matrix order contains copies of these keys.
				order := &yaml.Node{Kind: yaml.SequenceNode}
				for i := 0; i+1 < len(node.Content); i += 2 {
					keyNode := node.Content[i]
					if keyNode.Kind == yaml.ScalarNode && keyNode.Tag == "!!str" {
						order.Content = append(order.Content, keyNode)
					}
				}
				entry.value = order
			}
			interpolatedKey, err := interpolateInputString(key, inputs, variables)
			if err != nil {
				return nil, atYAMLNode(err, entry.key)
			}
			finalKey, ok := interpolatedKey.(string)
			if !ok {
				return nil, atYAMLNode(errors.New("input interpolation in mapping keys must produce strings"), entry.key)
			}
			if _, duplicate := result[finalKey]; duplicate {
				return nil, atYAMLNode(fmt.Errorf("input interpolation produces duplicate mapping key %q", finalKey), entry.key)
			}
			if strings.Contains(key, "$[[") {
				*budget += len(finalKey)
				if *budget > maxInterpolatedSize {
					return nil, atYAMLNode(errors.New("input interpolation exceeds the 8 MiB per-source limit"), entry.key)
				}
			}
			interpolated, err := interpolateInputsAtNode(child, entry.value, inputs, variables, budget, nodes)
			if err != nil {
				return nil, err
			}
			result[finalKey] = interpolated
		}
		return result, nil
	default:
		return value, nil
	}
}

func wholeInputExpression(value string) bool {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "$[[") || !strings.HasSuffix(value, "]]") {
		return false
	}
	return strings.Index(value[len("$[["):], "]]") == len(value)-len("$[[")-2
}

func interpolateInputString(value string, inputs map[string]any, variables map[string]string) (any, error) {
	const marker = "$[["
	if !strings.Contains(value, marker) {
		return value, nil
	}
	wholeValue := wholeInputExpression(value)
	var result strings.Builder
	result.Grow(len(value))
	for len(value) > 0 {
		start := strings.Index(value, marker)
		if start < 0 {
			result.WriteString(value)
			break
		}
		result.WriteString(value[:start])
		end := strings.Index(value[start+len(marker):], "]]")
		if end < 0 {
			return nil, errors.New("unterminated input interpolation")
		}
		end += start + len(marker)
		expression := strings.TrimSpace(value[start+len(marker) : end])
		if len(expression) >= maxInputExpression {
			return nil, fmt.Errorf("input interpolation expression exceeds %d bytes", maxInputExpression-1)
		}
		if isMatrixExpression(expression) {
			// Matrix expressions are resolved per expanded job when needs are lowered.
			result.WriteString(value[start : end+2])
			value = value[end+2:]
			continue
		}
		name, selectors, functions, err := parseInputExpression(expression)
		if err != nil {
			return nil, err
		}
		input, exists := inputs[name]
		if !exists {
			if strings.HasPrefix(name, "component.") {
				return nil, fmt.Errorf("component field %q is unavailable or was not declared in spec:component", name)
			}
			return nil, fmt.Errorf("input %q is not defined", name)
		}
		for _, selector := range selectors {
			if selector.index == nil {
				if ordered, ok := input.(orderedInputMap); ok {
					found := false
					for _, entry := range ordered {
						if entry.key == selector.key {
							input, found = entry.value, true
							break
						}
					}
					if !found {
						return nil, fmt.Errorf("input %q has no field %q", name, selector.key)
					}
					continue
				}
				if mapping, ok := input.(map[any]any); ok {
					var exists bool
					input, exists = mapping[selector.key]
					if !exists {
						return nil, fmt.Errorf("input %q has no field %q", name, selector.key)
					}
					continue
				}
				mapping, ok := input.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("input %q selector %q requires a mapping", name, selector.key)
				}
				var exists bool
				input, exists = mapping[selector.key]
				if !exists {
					return nil, fmt.Errorf("input %q has no field %q", name, selector.key)
				}
				continue
			}
			array, ok := input.([]any)
			if !ok {
				return nil, fmt.Errorf("input %q selector [%d] requires an array", name, *selector.index)
			}
			if *selector.index >= len(array) {
				return nil, fmt.Errorf("input %q index %d is out of range", name, *selector.index)
			}
			input = array[*selector.index]
		}
		if wholeValue && len(functions) == 0 {
			return input, nil
		}
		if input == nil && len(functions) == 0 && strings.HasPrefix(name, "component.") {
			value = value[end+2:]
			continue
		}
		text, ok := input.(string)
		if !ok && len(functions) > 0 {
			return nil, fmt.Errorf("input %q: interpolation functions require a string input", name)
		}
		if !ok {
			switch typed := input.(type) {
			case bool, int, int64, float64:
				text = fmt.Sprint(typed)
				ok = true
			case []any, map[string]any, map[any]any, orderedInputMap:
				var output strings.Builder
				if err := writeRubyInput(&output, typed); err != nil {
					return nil, fmt.Errorf("input %q: %w", name, err)
				}
				text, ok = output.String(), true
			}
		}
		if !ok {
			return nil, fmt.Errorf("input %q must be a string or scalar when embedded in text", name)
		}
		for _, function := range functions {
			text, err = applyInputFunction(function, text, variables)
			if err != nil {
				return nil, fmt.Errorf("input %q: %w", name, err)
			}
		}
		result.WriteString(text)
		if result.Len() >= maxInputValueBytes {
			return nil, fmt.Errorf("interpolated string must be shorter than %d bytes", maxInputValueBytes)
		}
		value = value[end+2:]
		if result.Len() > maxInterpolatedSize {
			return nil, errors.New("interpolated configuration exceeds the maximum size")
		}
	}
	if result.Len() >= maxInputValueBytes {
		return nil, fmt.Errorf("interpolated string must be shorter than %d bytes", maxInputValueBytes)
	}
	return result.String(), nil
}

func writeRubyInput(output *strings.Builder, value any) error {
	switch value := value.(type) {
	case nil:
		output.WriteString("nil")
	case string:
		output.WriteByte('"')
		for i, r := range value {
			switch r {
			case '\\', '"':
				output.WriteByte('\\')
				output.WriteRune(r)
			case '#':
				if i+1 < len(value) && strings.ContainsRune("{$@", rune(value[i+1])) {
					output.WriteByte('\\')
				}
				output.WriteRune(r)
			case '\a', '\b', '\t', '\n', '\v', '\f', '\r', '\x1b':
				output.WriteByte('\\')
				output.WriteByte(map[rune]byte{'\a': 'a', '\b': 'b', '\t': 't', '\n': 'n', '\v': 'v', '\f': 'f', '\r': 'r', '\x1b': 'e'}[r])
			default:
				if !unicode.IsPrint(r) {
					if r <= 0xffff {
						fmt.Fprintf(output, "\\u%04X", r)
					} else {
						fmt.Fprintf(output, "\\u{%X}", r)
					}
				} else {
					output.WriteRune(r)
				}
			}
		}
		output.WriteByte('"')
	case []any:
		output.WriteByte('[')
		for i, item := range value {
			if i > 0 {
				output.WriteString(", ")
			}
			if err := writeRubyInput(output, item); err != nil {
				return err
			}
		}
		output.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		output.WriteByte('{')
		for i, key := range keys {
			if i > 0 {
				output.WriteString(", ")
			}
			if err := writeRubyInput(output, key); err != nil {
				return err
			}
			output.WriteString("=>")
			if err := writeRubyInput(output, value[key]); err != nil {
				return err
			}
		}
		output.WriteByte('}')
	case orderedInputMap:
		output.WriteByte('{')
		for i, entry := range value {
			if i > 0 {
				output.WriteString(", ")
			}
			if err := writeRubyInput(output, entry.key); err != nil {
				return err
			}
			output.WriteString("=>")
			if err := writeRubyInput(output, entry.value); err != nil {
				return err
			}
		}
		output.WriteByte('}')
	case map[any]any:
		output.WriteByte('{')
		for i, key := range sortedMixedInputKeys(value) {
			if i > 0 {
				output.WriteString(", ")
			}
			if err := writeRubyInput(output, key); err != nil {
				return err
			}
			output.WriteString("=>")
			if err := writeRubyInput(output, value[key]); err != nil {
				return err
			}
		}
		output.WriteByte('}')
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		fmt.Fprint(output, value)
	case float64:
		var text string
		switch {
		case math.IsInf(value, 1):
			text = "Infinity"
		case math.IsInf(value, -1):
			text = "-Infinity"
		case math.IsNaN(value):
			text = "NaN"
		default:
			scientific := strconv.FormatFloat(value, 'e', -1, 64)
			mantissa, exponent, _ := strings.Cut(scientific, "e")
			exp, err := strconv.Atoi(exponent)
			if err != nil {
				return fmt.Errorf("format input number: %w", err)
			}
			digits := len(strings.TrimPrefix(strings.ReplaceAll(mantissa, ".", ""), "-"))
			decpt := exp + 1
			if value == 0 || (decpt > 0 && (decpt < digits || decpt <= 15)) || (decpt > -4 && decpt <= 0) {
				text = strconv.FormatFloat(value, 'f', -1, 64)
				if !strings.Contains(text, ".") {
					text += ".0"
				}
			} else {
				if !strings.Contains(mantissa, ".") {
					mantissa += ".0"
				}
				text = mantissa + "e" + exponent
			}
		}
		output.WriteString(text)
	default:
		return fmt.Errorf("cannot stringify input value of type %T", value)
	}
	if output.Len() >= maxInputValueBytes {
		return fmt.Errorf("interpolated string must be shorter than %d bytes", maxInputValueBytes)
	}
	return nil
}

type inputSelector struct {
	key   string
	index *int
}

func parseInputExpression(expression string) (string, []inputSelector, []string, error) {
	parts := strings.Split(expression, "|")
	input := strings.TrimSpace(parts[0])
	rest, ok := strings.CutPrefix(input, "inputs.")
	component := false
	if !ok {
		rest, component = strings.CutPrefix(input, "component.")
		if !component || !validComponentField(rest) {
			return "", nil, nil, fmt.Errorf("unsupported interpolation expression %q", expression)
		}
	}
	nameEnd := strings.IndexAny(rest, ".[")
	name := rest
	if nameEnd >= 0 {
		name = rest[:nameEnd]
		rest = rest[nameEnd:]
	} else {
		rest = ""
	}
	if !inputNamePattern.MatchString(name) {
		return "", nil, nil, fmt.Errorf("unsupported interpolation expression %q", expression)
	}
	if component {
		name = "component." + name
	}
	var selectors []inputSelector
	for len(rest) > 0 {
		if rest[0] == '.' {
			rest = rest[1:]
			end := strings.IndexAny(rest, ".[")
			key := rest
			if end >= 0 {
				key, rest = rest[:end], rest[end:]
			} else {
				rest = ""
			}
			if !inputNamePattern.MatchString(key) {
				return "", nil, nil, fmt.Errorf("invalid input field selector in %q", expression)
			}
			selectors = append(selectors, inputSelector{key: key})
			continue
		}
		if rest[0] != '[' {
			return "", nil, nil, fmt.Errorf("invalid input selector in %q", expression)
		}
		end := strings.IndexByte(rest, ']')
		if end < 0 {
			return "", nil, nil, fmt.Errorf("unterminated input index in %q", expression)
		}
		index, err := strconv.Atoi(rest[1:end])
		if err != nil || index < 0 {
			return "", nil, nil, fmt.Errorf("input indices must be non-negative integers in %q", expression)
		}
		selectors = append(selectors, inputSelector{index: &index})
		rest = rest[end+1:]
	}
	if countInputIndices(selectors) > 5 {
		return "", nil, nil, errors.New("input expressions support no more than five array indices")
	}
	functions := make([]string, 0, len(parts)-1)
	for _, raw := range parts[1:] {
		function := strings.TrimSpace(raw)
		if function != "expand_vars" && !strings.HasPrefix(function, "truncate(") {
			return "", nil, nil, fmt.Errorf("input interpolation function %q is not supported", function)
		}
		if strings.HasPrefix(function, "truncate(") && !strings.HasSuffix(function, ")") {
			return "", nil, nil, fmt.Errorf("invalid truncate function %q", function)
		}
		functions = append(functions, function)
	}
	return name, selectors, functions, nil
}

func countInputIndices(selectors []inputSelector) int {
	count := 0
	for _, selector := range selectors {
		if selector.index != nil {
			count++
		}
	}
	return count
}

func applyInputFunction(function, value string, variables map[string]string) (string, error) {
	if function == "expand_vars" {
		return expandInputVariables(value, variables), nil
	}
	args := strings.TrimSuffix(strings.TrimPrefix(function, "truncate("), ")")
	parts := strings.Split(args, ",")
	if len(parts) != 2 {
		return "", fmt.Errorf("truncate expects offset and length")
	}
	offset, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || offset < 0 {
		return "", fmt.Errorf("truncate offset must be a non-negative integer")
	}
	length, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil || length < 0 {
		return "", fmt.Errorf("truncate length must be a non-negative integer")
	}
	runes := []rune(value)
	if offset >= len(runes) {
		return "", nil
	}
	end := offset + min(length, len(runes)-offset)
	return string(runes[offset:end]), nil
}

var inputVariablePattern = regexp.MustCompile(`\$\{?([A-Za-z_][A-Za-z0-9_]*)\}?`)

func expandInputVariables(value string, variables map[string]string) string {
	return inputVariablePattern.ReplaceAllStringFunc(value, func(reference string) string {
		match := inputVariablePattern.FindStringSubmatch(reference)
		if replacement, exists := variables[match[1]]; exists {
			return replacement
		}
		return reference
	})
}
