package gitlab

import (
	"errors"
	"fmt"
)

func validateInheritance(value any) error {
	if value == nil {
		return nil
	}
	if _, ok := value.(bool); ok {
		return nil
	}
	mapping := configMap(value)
	if mapping == nil {
		return errors.New("inherit must be a boolean or mapping")
	}
	for key, raw := range mapping {
		if key != "default" && key != "variables" {
			return fmt.Errorf("inherit keyword %q is not supported", key)
		}
		if _, ok := raw.(bool); ok {
			continue
		}
		if _, err := stringList(raw, "inherit:"+key); err != nil {
			return err
		}
	}
	return nil
}

func inheritsVariables(value any) bool {
	if value == false {
		return false
	}
	if mapping := configMap(value); mapping != nil {
		return mapping["variables"] != false
	}
	return true
}

func inheritedNames(value any, key string) (map[string]bool, bool) {
	mapping := configMap(value)
	if mapping == nil {
		return nil, false
	}
	raw, exists := mapping[key]
	if !exists {
		return nil, false
	}
	switch list := raw.(type) {
	case string:
		return map[string]bool{list: true}, true
	case []any:
		result := make(map[string]bool, len(list))
		for _, name := range list {
			if text, ok := name.(string); ok {
				result[text] = true
			}
		}
		return result, true
	default:
		return nil, false
	}
}

func resolveJob(name string, jobs, cache map[string]map[string]any, visiting map[string]bool, depth int) (map[string]any, error) {
	if value, ok := cache[name]; ok {
		return cloneMap(value), nil
	}
	if visiting[name] {
		return nil, fmt.Errorf("job %q has an extends cycle", name)
	}
	if depth >= maxExtendsDepth {
		return nil, fmt.Errorf("job %q exceeds extends depth %d", name, maxExtendsDepth)
	}
	source, exists := jobs[name]
	if !exists {
		return nil, fmt.Errorf("extends refers to unknown job %q", name)
	}
	visiting[name] = true
	defer delete(visiting, name)
	result := make(map[string]any)
	if parentValue, ok := source["extends"]; ok {
		parents, err := stringList(parentValue, "extends")
		if err != nil {
			return nil, err
		}
		for _, parent := range parents {
			inherited, err := resolveJob(parent, jobs, cache, visiting, depth+1)
			if err != nil {
				return nil, err
			}
			deepMerge(result, inherited)
		}
	}
	child := cloneMap(source)
	delete(child, "extends")
	deepMerge(result, child)
	return result, nil
}

func applyDefaults(job, defaults map[string]any, inheritValue any) {
	if inheritValue == false {
		return
	}
	inherit := configMap(inheritValue)
	if inherit == nil {
		inherit = make(map[string]any)
	}
	if inherit["default"] == false {
		return
	}
	allowed, restricted := inheritedNames(inheritValue, "default")
	_, trigger := job["trigger"]
	for key, value := range defaults {
		// GitLab bridge jobs inherit only applicable processable defaults,
		// not runner scripts/images. Keep Nodra's default:variables extension.
		if trigger && key != "interruptible" && key != "variables" {
			continue
		}
		if restricted && !allowed[key] {
			continue
		}
		if _, exists := job[key]; !exists {
			job[key] = value
		}
	}
}
