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

type jobResolution struct {
	config       map[string]any
	extendsDepth int
	marks        *sourceTree
}

func sharedJobResolutions(jobs map[string]map[string]any) map[string]bool {
	uses := make(map[string]int, len(jobs))
	for name, job := range jobs {
		if len(name) == 0 || name[0] != '.' {
			uses[name]++
		}
		switch parents := job["extends"].(type) {
		case string:
			uses[parents]++
		case []any:
			for _, parent := range parents {
				if name, ok := parent.(string); ok {
					uses[name]++
				}
			}
		}
	}
	shared := make(map[string]bool)
	for name, count := range uses {
		if count > 1 {
			shared[name] = true
		}
	}
	return shared
}

func resolveJob(name string, jobs map[string]map[string]any, cache map[string]jobResolution, visiting map[string]bool, depth int) (jobResolution, error) {
	return resolveJobWithMarks(name, jobs, cache, sharedJobResolutions(jobs), visiting, depth, DefaultMaxExtendsDepth, nil)
}

func resolveJobWithMarks(name string, jobs map[string]map[string]any, cache map[string]jobResolution, shared, visiting map[string]bool, depth, limit int, marks *sourceTree) (jobResolution, error) {
	if visiting[name] {
		return jobResolution{}, fmt.Errorf("job %q has an extends cycle", name)
	}
	if depth > limit {
		return jobResolution{}, fmt.Errorf("job %q exceeds extends depth %d; increase gitlab.max_extends_depth or use --gitlab-max-extends-depth", name, limit)
	}
	if value, ok := cache[name]; ok {
		// A cached job still consumes its full parent chain at this depth.
		if value.extendsDepth > limit-depth {
			return jobResolution{}, fmt.Errorf("job %q exceeds extends depth %d; increase gitlab.max_extends_depth or use --gitlab-max-extends-depth", name, limit)
		}
		value.config = cloneMap(value.config)
		value.marks = cloneSourceTree(value.marks)
		return value, nil
	}
	source, exists := jobs[name]
	if !exists {
		return jobResolution{}, fmt.Errorf("extends refers to unknown job %q", name)
	}
	if source == nil {
		return jobResolution{}, fmt.Errorf("extends target %q must be a mapping", name)
	}
	visiting[name] = true
	defer delete(visiting, name)
	result := make(map[string]any)
	resultMarks := &sourceTree{}
	extendsDepth := 0
	if parentValue, ok := source["extends"]; ok {
		parents, err := stringList(parentValue, "extends")
		if err != nil {
			return jobResolution{}, inheritanceSourceError(err, marks, name)
		}
		for index, parent := range parents {
			inherited, err := resolveJobWithMarks(parent, jobs, cache, shared, visiting, depth+1, limit, marks)
			if err != nil {
				return jobResolution{}, inheritanceSourceError(err, marks, name)
			}
			extendsDepth = max(extendsDepth, inherited.extendsDepth+1)
			// Resolved parents are owned by this call, even on a cache hit.
			if index == 0 {
				result, resultMarks = inherited.config, inherited.marks
			} else {
				deepMergeWithMarks(result, inherited.config, resultMarks, inherited.marks)
			}
		}
	}
	child := cloneMap(source)
	delete(child, "extends")
	var childMarks *sourceTree
	if marks != nil {
		childMarks = marks.children[name]
	}
	deepMergeWithMarks(result, child, resultMarks, childMarks)
	if shared[name] {
		cache[name] = jobResolution{config: cloneMap(result), extendsDepth: extendsDepth, marks: cloneSourceTree(resultMarks)}
	}
	return jobResolution{config: result, extendsDepth: extendsDepth, marks: resultMarks}, nil
}

func inheritanceSourceError(err error, tree *sourceTree, name string) error {
	var located *sourceError
	if errors.As(err, &located) {
		return err
	}
	if mark, ok := sourceTreeMarks(tree, name)["extends"]; ok {
		return &sourceError{mark: mark, err: err}
	}
	return err
}

func resolvedJobSourceMarks(jobs map[string]map[string]any, tree *sourceTree) (map[string]map[string]sourceMark, error) {
	result := make(map[string]map[string]sourceMark, len(jobs))
	cache := make(map[string]jobResolution, len(jobs))
	shared := sharedJobResolutions(jobs)
	for name := range jobs {
		if len(name) > 0 && name[0] == '.' {
			continue
		}
		job, err := resolveJobWithMarks(name, jobs, cache, shared, make(map[string]bool), 0, DefaultMaxExtendsDepth, tree)
		if err != nil {
			return nil, err
		}
		result[name] = sourceTreeMarks(job.marks)
	}
	return result, nil
}

func applyDefaultsWithSourceMarks(job, defaults map[string]any, inheritValue any, jobMarks, defaultMarks map[string]sourceMark) map[string]sourceMark {
	if jobMarks == nil {
		jobMarks = make(map[string]sourceMark)
	}
	probe := make(map[string]any, len(job))
	for key, value := range job {
		probe[key] = value
	}
	marker := &struct{}{}
	probeDefaults := make(map[string]any, len(defaults))
	for key := range defaults {
		probeDefaults[key] = marker
	}
	applyDefaults(probe, probeDefaults, inheritValue)
	applyDefaults(job, defaults, inheritValue)
	for key := range defaults {
		if value, ok := probe[key].(*struct{}); ok && value == marker {
			if mark, ok := defaultMarks[key]; ok {
				jobMarks[key] = mark
			} else {
				delete(jobMarks, key)
			}
		}
	}
	return jobMarks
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
	_, pipelineStatus := configMap(job["needs"])["pipeline"]
	for key, value := range defaults {
		// GitLab bridge jobs inherit only applicable processable defaults,
		// not runner scripts/images. Keep Nodra's default:variables extension.
		if (trigger || pipelineStatus) && key != "interruptible" && key != "variables" {
			continue
		}
		if restricted && !allowed[key] {
			continue
		}
		if existing, exists := job[key]; !exists || key == "services" && existing == nil {
			job[key] = value
		}
	}
}
