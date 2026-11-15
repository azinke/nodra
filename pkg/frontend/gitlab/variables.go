package gitlab

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

func variables(value any) (map[string]string, error) {
	if value == nil {
		return map[string]string{}, nil
	}
	mapping := configMap(value)
	if mapping == nil {
		return nil, errors.New("variables must be a mapping")
	}
	result := make(map[string]string, len(mapping))
	for name, raw := range mapping {
		if !variableNamePattern.MatchString(name) {
			return nil, fmt.Errorf("invalid variable name %q", name)
		}
		switch variable := raw.(type) {
		case string:
			result[name] = variable
		case map[string]any:
			if len(variable) != 1 {
				return nil, fmt.Errorf("variable %q supports only a value field", name)
			}
			text, ok := variable["value"].(string)
			if !ok {
				return nil, fmt.Errorf("variable %q requires a string value", name)
			}
			result[name] = text
		default:
			return nil, fmt.Errorf("variable %q must be a string or {value: STRING}", name)
		}
	}
	return result, nil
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

func cloneStrings(values map[string]string) map[string]string {
	copy := make(map[string]string, len(values))
	for key, value := range values {
		copy[key] = value
	}
	return copy
}

func expandVariables(environment map[string]string) map[string]string {
	expanded := cloneStrings(environment)
	names := make([]string, 0, len(expanded))
	for name := range expanded {
		names = append(names, name)
	}
	sort.Strings(names)
	for range 10 {
		changed := false
		for _, name := range names {
			value := expandString(expanded[name], expanded)
			if value != expanded[name] {
				expanded[name] = value
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	return expanded
}

func expandString(value string, environment map[string]string) string {
	return variableExpansion.ReplaceAllStringFunc(value, func(reference string) string {
		name := strings.TrimPrefix(reference, "$")
		name = strings.Trim(name, "{}")
		if replacement, exists := environment[name]; exists {
			return replacement
		}
		return reference
	})
}
