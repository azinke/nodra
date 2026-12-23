package gitlab

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/azinke/nodra/pkg/workflow"
)

type variable struct {
	value       string
	expand      bool
	expandSet   bool
	description string
	options     []string
}

type variableScope int

const (
	globalScope variableScope = iota
	jobScope
	ruleScope
)

func variables(value any, scope variableScope) (map[string]variable, error) {
	if value == nil {
		return map[string]variable{}, nil
	}
	mapping := configMap(value)
	if mapping == nil {
		return nil, errors.New("variables must be a mapping")
	}
	result := make(map[string]variable, len(mapping))
	for name, raw := range mapping {
		if !variableNamePattern.MatchString(name) {
			return nil, fmt.Errorf("invalid variable name %q", name)
		}
		switch data := raw.(type) {
		case map[string]any:
			if scope == ruleScope {
				text, ok := data["value"].(string)
				if len(data) != 1 || !ok {
					return nil, fmt.Errorf("rule variable %q must be a scalar or {value: STRING}", name)
				}
				result[name] = variable{value: text, expand: true}
				continue
			}
			entry := variable{expand: true}
			for key, item := range data {
				switch key {
				case "value":
					text, ok := variableScalar(item)
					if !ok {
						return nil, fmt.Errorf("variable %q value must be a scalar", name)
					}
					entry.value = text
				case "expand":
					if scope == ruleScope {
						return nil, fmt.Errorf("variable %q expand is not supported in rules", name)
					}
					enabled, ok := item.(bool)
					if !ok {
						return nil, fmt.Errorf("variable %q expand must be a boolean", name)
					}
					entry.expand = enabled
					entry.expandSet = true
				case "description":
					if scope != globalScope {
						return nil, fmt.Errorf("variable %q description is only supported globally", name)
					}
					text, ok := variableDescription(item)
					if !ok {
						return nil, fmt.Errorf("variable %q description must be a string", name)
					}
					entry.description = text
				case "options":
					if scope != globalScope {
						return nil, fmt.Errorf("variable %q options are only supported globally", name)
					}
					items, ok := item.([]any)
					if !ok {
						return nil, fmt.Errorf("variable %q options must be a list of strings", name)
					}
					for _, option := range items {
						text, ok := option.(string)
						if !ok {
							return nil, fmt.Errorf("variable %q options must be a list of strings", name)
						}
						entry.options = append(entry.options, text)
					}
				default:
					return nil, fmt.Errorf("variable %q keyword %q is not supported", name, key)
				}
			}
			if len(entry.options) != 0 {
				optionValue, isString := data["value"].(string)
				found := false
				for _, option := range entry.options {
					found = found || isString && option == optionValue
				}
				if !found {
					return nil, fmt.Errorf("variable %q value must be present in options", name)
				}
			}
			result[name] = entry
		default:
			text, ok := variableScalar(raw)
			if !ok {
				return nil, fmt.Errorf("variable %q must be a scalar or mapping", name)
			}
			result[name] = variable{value: text, expand: true}
		}
	}
	return result, nil
}

func variableScalar(value any) (string, bool) {
	switch value := value.(type) {
	case string:
		return value, true
	case int:
		return strconv.Itoa(value), true
	case int64:
		return strconv.FormatInt(value, 10), true
	case uint64:
		return strconv.FormatUint(value, 10), true
	case float64:
		return strconv.FormatFloat(value, 'f', -1, 64), true
	case bool:
		return strconv.FormatBool(value), true
	default:
		return "", false
	}
}

func variableDescription(value any) (string, bool) {
	switch value.(type) {
	case string, int, int64, uint64:
		return variableScalar(value)
	default:
		return "", false
	}
}

func stringList(value any, field string) ([]string, error) {
	if value == nil {
		return nil, nil
	}
	switch list := value.(type) {
	case string:
		return []string{list}, nil
	case []any:
		result := make([]string, 0, len(list))
		for _, item := range list {
			text, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%s entries must be strings", field)
			}
			result = append(result, text)
		}
		return result, nil
	default:
		return nil, fmt.Errorf("%s must be a string or list of strings", field)
	}
}

func configMap(value any) map[string]any {
	mapping, _ := value.(map[string]any)
	return mapping
}

func cloneMap(value map[string]any) map[string]any {
	result := make(map[string]any, len(value))
	for key, item := range value {
		if mapping := configMap(item); mapping != nil {
			result[key] = cloneMap(mapping)
		} else if list, ok := item.([]any); ok {
			result[key] = append([]any(nil), list...)
		} else {
			result[key] = item
		}
	}
	return result
}

func cloneVariables(values map[string]variable) map[string]variable {
	copy := make(map[string]variable, len(values))
	for key, value := range values {
		copy[key] = value
	}
	return copy
}

func expandVariables(environment map[string]variable) (map[string]string, error) {
	return resolveVariables(environment, true)
}

func resolveVariables(environment map[string]variable, keepUnknown bool) (map[string]string, error) {
	expanded := make(map[string]string, len(environment))
	state := make(map[string]uint8, len(environment))
	names := make([]string, 0, len(environment))
	for name := range environment {
		names = append(names, name)
	}
	sort.Strings(names)
	total := 0
	var resolve func(string, int) (string, error)
	resolve = func(name string, depth int) (string, error) {
		if state[name] == 2 {
			return expanded[name], nil
		}
		if state[name] == 1 {
			return "", fmt.Errorf("circular variable reference involving %q", name)
		}
		if depth > 128 {
			return "", errors.New("variable expansion exceeds maximum depth")
		}
		state[name] = 1
		entry := environment[name]
		value := entry.value
		if entry.expand {
			var err error
			value, err = substituteVariables(value, func(ref string) (string, bool, error) {
				if _, exists := environment[ref]; !exists {
					return "", !keepUnknown, nil
				}
				replacement, err := resolve(ref, depth+1)
				return replacement, true, err
			}, true, true)
			if err != nil {
				return "", err
			}
		}
		total += len(value)
		if total > MaxSourceBytes {
			return "", errors.New("expanded variables exceed size limit")
		}
		state[name] = 2
		expanded[name] = value
		return value, nil
	}
	for _, name := range names {
		if _, err := resolve(name, 0); err != nil {
			return nil, err
		}
	}
	return expanded, nil
}

// Placeholders for values that are unknown when a field is fixed expand to
// nothing, like undefined variables.
var (
	unknownAtPlanning = strings.NewReplacer(
		workflow.AttemptIDPlaceholder, "", workflow.AttemptStartPlaceholder, "", workflow.WorkspaceParentPlaceholder, "")
	unknownAtTransfer = strings.NewReplacer(workflow.WorkspaceParentPlaceholder, "")
)

// expandStringBounded expands a field that is fixed at planning.
func expandStringBounded(value string, environment map[string]string) (string, error) {
	expanded, err := expandRuntimeString(value, environment)
	return unknownAtPlanning.Replace(expanded), err
}

// expandTransferString expands an artifact or cache field, which the engine
// binds to each attempt.
func expandTransferString(value string, environment map[string]string) (string, error) {
	expanded, err := expandRuntimeString(value, environment)
	return unknownAtTransfer.Replace(expanded), err
}

// expandRuntimeString expands text that a job command uses at run time.
func expandRuntimeString(value string, environment map[string]string) (string, error) {
	return substituteVariables(value, func(name string) (string, bool, error) {
		return environment[name], true, nil
	}, false, true)
}

func expandWorkflowName(value string, environment map[string]string) (string, error) {
	return substituteVariables(value, func(name string) (string, bool, error) {
		return environment[name], true, nil
	}, true, false)
}

func rawVariables(values map[string]variable) map[string]string {
	raw := make(map[string]string, len(values))
	for name, value := range values {
		raw[name] = value.value
	}
	return raw
}

func substituteVariables(value string, lookup func(string) (string, bool, error), percent, escapes bool) (string, error) {
	if len(value) > MaxSourceBytes {
		return "", errors.New("expanded variables exceed size limit")
	}
	var b strings.Builder
	last, search := 0, 0
	for search < len(value) {
		index := strings.IndexByte(value[search:], '$')
		if percent {
			percentIndex := strings.IndexByte(value[search:], '%')
			if percentIndex >= 0 && (index < 0 || percentIndex < index) {
				index = percentIndex
			}
		}
		if index < 0 {
			break
		}
		start := search + index
		search = start + 1
		if search >= len(value) {
			break
		}
		marker := value[start]
		if value[search] == marker && escapes {
			search++
			continue
		}
		braced := marker == '$' && value[search] == '{'
		if braced {
			search++
		}
		nameStart := search
		if search >= len(value) || !variableInitial(value[search]) {
			continue
		}
		search++
		for search < len(value) && (variableInitial(value[search]) || value[search] >= '0' && value[search] <= '9') {
			search++
		}
		name := value[nameStart:search]
		if braced || marker == '%' {
			endMarker := byte('}')
			if marker == '%' {
				endMarker = '%'
			}
			if search >= len(value) || value[search] != endMarker {
				continue
			}
			search++
		}
		end := search
		replacement, exists, err := lookup(name)
		if err != nil {
			return "", err
		}
		if !exists {
			continue
		}
		if b.Len()+start-last+len(replacement) > MaxSourceBytes {
			return "", errors.New("expanded variables exceed size limit")
		}
		if last == 0 {
			b.Grow(len(value))
		}
		b.WriteString(value[last:start])
		b.WriteString(replacement)
		last = end
	}
	if b.Len()+len(value)-last > MaxSourceBytes {
		return "", errors.New("expanded variables exceed size limit")
	}
	if last == 0 {
		return value, nil
	}
	b.WriteString(value[last:])
	return b.String(), nil
}

func variableInitial(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}
