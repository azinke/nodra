package gitlab

import (
	"errors"
	"fmt"
)

type componentContext struct {
	name, reference, sha, version string
}

func componentFields(raw any) ([]string, error) {
	list, ok := raw.([]any)
	if !ok || len(list) > 4 {
		return nil, errors.New("spec:component must be an array of component fields")
	}
	seen := make(map[string]bool)
	fields := make([]string, 0, len(list))
	for _, item := range list {
		field, ok := item.(string)
		if !ok || !validComponentField(field) {
			return nil, errors.New("spec:component fields must be name, reference, sha, or version")
		}
		if seen[field] {
			return nil, fmt.Errorf("duplicate spec:component field %q", field)
		}
		seen[field] = true
		fields = append(fields, field)
	}
	return fields, nil
}

func validComponentField(field string) bool {
	switch field {
	case "name", "reference", "sha", "version":
		return true
	default:
		return false
	}
}

func componentInterpolationValues(context *componentContext, spec *sourceSpec) (map[string]any, error) {
	if spec == nil || len(spec.component) == 0 || context == nil {
		return nil, nil
	}
	values := make(map[string]any, len(spec.component))
	for _, field := range spec.component {
		var value any
		switch field {
		case "name":
			value = context.name
		case "reference":
			value = context.reference
		case "sha":
			if !commitSHA.MatchString(context.sha) {
				return nil, errors.New("component source resolver did not provide the component commit")
			}
			value = context.sha
		case "version":
			if context.version != "" {
				value = context.version
			}
		}
		// Dotted keys are reserved for component fields by the input name grammar.
		values["component."+field] = value
	}
	return values, nil
}
