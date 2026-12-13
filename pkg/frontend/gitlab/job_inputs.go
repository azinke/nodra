package gitlab

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var jobInputExpressionPattern = regexp.MustCompile(`\$\{\{\s*job\.inputs\.([A-Za-z0-9_-]+)\s*\}\}`)

func validateProvidedInputs(value any) (map[string]any, error) {
	inputs := configMap(value)
	if inputs == nil {
		return nil, errors.New("inputs must be a mapping")
	}
	for name, value := range inputs {
		if !inputNamePattern.MatchString(name) {
			return nil, fmt.Errorf("invalid input name %q", name)
		}
		if estimatedValueSize(value, 0) >= maxInputValueBytes {
			return nil, fmt.Errorf("input %q must be smaller than %d bytes", name, maxInputValueBytes)
		}
	}
	return inputs, nil
}

func resolveJobInputs(job map[string]any, overrides map[string]any, maxInputs int) (map[string]any, error) {
	if raw, exists := job["inputs"]; exists && configMap(raw) == nil {
		return nil, atKeyword("inputs", errors.New("job inputs must be a mapping"))
	}
	definitions, err := parseInputDefinitions(job["inputs"], maxInputs)
	if err != nil {
		return nil, atKeyword("inputs", err)
	}
	values := make(map[string]any, len(definitions))
	for name, definition := range definitions {
		if len(definition.rules) > 0 {
			return nil, atKeyword("inputs", fmt.Errorf("job input %q does not support rules", name))
		}
		if !definition.hasDefault {
			return nil, atKeyword("inputs", fmt.Errorf("job input %q must have a default value", name))
		}
		if _, err := validateTypedJobInput(definition, definition.defaultVal); err != nil {
			return nil, atKeyword("inputs", err)
		}
		value := definition.defaultVal
		if override, exists := overrides[name]; exists {
			value = override
		}
		validated, err := validateTypedJobInput(definition, value)
		if err != nil {
			return nil, err
		}
		values[name] = validated
	}
	for name := range overrides {
		if _, exists := definitions[name]; !exists {
			return nil, fmt.Errorf("unknown job input %q", name)
		}
	}
	result := make(map[string]any, len(job))
	budget := 0
	for key, value := range job {
		if key == "inputs" {
			result[key] = value
			continue
		}
		allowed := key == "script" || key == "before_script" || key == "after_script" ||
			key == "artifacts" || key == "cache" || key == "image" || key == "services"
		interpolated, err := interpolateJobInputValue(value, values, allowed, &budget)
		if err != nil {
			return nil, atKeyword(key, fmt.Errorf("%s: %w", key, err))
		}
		result[key] = interpolated
	}
	return result, nil
}

func validateTypedJobInput(definition inputDefinition, value any) (any, error) {
	valid := inputOptionMatchesType(definition.kind, value)
	if definition.kind == "array" {
		_, valid = value.([]any)
	}
	if !valid {
		return nil, fmt.Errorf("job input %q must be a %s", definition.name, definition.kind)
	}
	return validateInputValue(definition, value)
}

func interpolateJobInputValue(value any, inputs map[string]any, allowed bool, budget *int) (any, error) {
	switch current := value.(type) {
	case string:
		if !strings.Contains(current, "${{") {
			return current, nil
		}
		if !allowed {
			return nil, errors.New("job inputs are only supported in script, before_script, after_script, artifacts, cache, image, and services")
		}
		matches := jobInputExpressionPattern.FindAllStringSubmatchIndex(current, -1)
		var text strings.Builder
		offset := 0
		for _, match := range matches {
			literal := current[offset:match[0]]
			if strings.Contains(literal, "${{") {
				return nil, errors.New("unsupported job input expression; use ${{ job.inputs.NAME }}")
			}
			if match[1]-match[0] >= maxInputExpression {
				return nil, errors.New("job input expression exceeds 1023 bytes")
			}
			text.WriteString(literal)
			name := current[match[2]:match[3]]
			input, exists := inputs[name]
			if !exists {
				return nil, fmt.Errorf("unknown job input %q", name)
			}
			if strings.TrimSpace(current) == current[match[0]:match[1]] {
				*budget += estimatedValueSize(input, 0)
				if *budget > maxInterpolatedSize {
					return nil, errors.New("job input interpolation exceeds 8 MiB")
				}
				return input, nil
			}
			if array, ok := input.([]any); ok {
				encoded, err := json.Marshal(array)
				if err != nil {
					return nil, fmt.Errorf("encode job input %q: %w", name, err)
				}
				text.Write(encoded)
			} else {
				text.WriteString(fmt.Sprint(input))
			}
			offset = match[1]
			if text.Len() >= maxInputValueBytes {
				return nil, errors.New("interpolated job input string must be smaller than 1 MB")
			}
		}
		if strings.Contains(current[offset:], "${{") {
			return nil, errors.New("unsupported job input expression; use ${{ job.inputs.NAME }}")
		}
		text.WriteString(current[offset:])
		if text.Len() >= maxInputValueBytes {
			return nil, errors.New("interpolated job input string must be smaller than 1 MB")
		}
		*budget += text.Len()
		if *budget > maxInterpolatedSize {
			return nil, errors.New("job input interpolation exceeds 8 MiB")
		}
		return text.String(), nil
	case []any:
		result := make([]any, len(current))
		for index, child := range current {
			interpolated, err := interpolateJobInputValue(child, inputs, allowed, budget)
			if err != nil {
				return nil, err
			}
			result[index] = interpolated
		}
		return result, nil
	case map[string]any:
		result := make(map[string]any, len(current))
		for key, child := range current {
			interpolatedKey, err := interpolateJobInputValue(key, inputs, allowed, budget)
			if err != nil {
				return nil, err
			}
			keyText, ok := interpolatedKey.(string)
			if !ok {
				return nil, errors.New("job input mapping keys must be strings")
			}
			if _, exists := result[keyText]; exists {
				return nil, fmt.Errorf("job input interpolation produces duplicate key %q", keyText)
			}
			interpolated, err := interpolateJobInputValue(child, inputs, allowed, budget)
			if err != nil {
				return nil, err
			}
			result[keyText] = interpolated
		}
		return result, nil
	default:
		return value, nil
	}
}
