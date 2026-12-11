package gitlab

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/azinke/nodra/pkg/workflow"
)

var matrixExpressionPattern = regexp.MustCompile(`^matrix\.([A-Za-z_][A-Za-z0-9_]*)$`)

// needMatrixAxis is one axis of a needs:parallel:matrix entry. Values may
// contain matrix expressions until they are resolved for an expanded job.
type needMatrixAxis struct {
	name   string
	values []string
}

func isMatrixExpression(expression string) bool {
	return strings.HasPrefix(strings.TrimSpace(expression), "matrix.")
}

// matrixExpressions returns the $[[ matrix.* ]] expressions in value.
func matrixExpressions(value string) []string {
	var found []string
	for {
		start := strings.Index(value, "$[[")
		if start < 0 {
			return found
		}
		end := strings.Index(value[start+3:], "]]")
		if end < 0 {
			return found
		}
		end += start + 3
		if isMatrixExpression(value[start+3 : end]) {
			found = append(found, value[start:end+2])
		}
		value = value[end+2:]
	}
}

func matrixPlacementError(value string) error {
	if expressions := matrixExpressions(value); len(expressions) > 0 {
		return fmt.Errorf("matrix expressions are only supported in needs:parallel:matrix values; found %q", expressions[0])
	}
	return nil
}

// validateMatrixExpressionPlacement rejects matrix expressions anywhere except
// in the axis values of needs:parallel:matrix, as GitLab does.
func validateMatrixExpressionPlacement(value any) error {
	switch current := value.(type) {
	case string:
		return matrixPlacementError(current)
	case []any:
		for _, child := range current {
			if err := validateMatrixExpressionPlacement(child); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, key := range sortedKeys(current) {
			if err := matrixPlacementError(key); err != nil {
				return err
			}
			child := current[key]
			if items, ok := child.([]any); ok && key == "needs" {
				for _, item := range items {
					if err := validateNeedMatrixExpressions(item); err != nil {
						return err
					}
				}
				continue
			}
			if err := validateMatrixExpressionPlacement(child); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateNeedMatrixExpressions(item any) error {
	mapping := configMap(item)
	if mapping == nil {
		return validateMatrixExpressionPlacement(item)
	}
	for _, key := range sortedKeys(mapping) {
		parallel := configMap(mapping[key])
		if key != "parallel" || parallel == nil {
			if err := validateMatrixExpressionPlacement(mapping[key]); err != nil {
				return err
			}
			continue
		}
		for _, parallelKey := range sortedKeys(parallel) {
			entries, ok := parallel[parallelKey].([]any)
			if parallelKey != "matrix" || !ok {
				if err := validateMatrixExpressionPlacement(parallel[parallelKey]); err != nil {
					return err
				}
				continue
			}
			for _, entry := range entries {
				axes := configMap(entry)
				if axes == nil {
					if err := validateMatrixExpressionPlacement(entry); err != nil {
						return err
					}
					continue
				}
				for axis := range axes {
					if err := matrixPlacementError(axis); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func sortedKeys(mapping map[string]any) []string {
	keys := make([]string, 0, len(mapping))
	for key := range mapping {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// needsParallelMatrix parses needs:parallel, which selects instances of a
// parallel:matrix job by their matrix values.
func needsParallelMatrix(value any) ([][]needMatrixAxis, error) {
	parallel := configMap(value)
	if parallel == nil {
		return nil, errors.New("needs:parallel must be a mapping with matrix")
	}
	for key := range parallel {
		if key != "matrix" {
			return nil, fmt.Errorf("needs:parallel keyword %q is not supported", key)
		}
	}
	entries, ok := matrixSliceValues(parallel["matrix"])
	if !ok || len(entries) == 0 {
		return nil, errors.New("needs:parallel:matrix must be a non-empty list of mappings")
	}
	combinations := 0
	result := make([][]needMatrixAxis, 0, len(entries))
	for _, raw := range entries {
		entry := configMap(raw)
		if entry == nil {
			return nil, errors.New("each needs:parallel:matrix entry must be a mapping")
		}
		keys := matrixEntryKeys(entry)
		if len(keys) == 0 {
			return nil, errors.New("needs:parallel:matrix entries must define at least one variable")
		}
		axes := make([]needMatrixAxis, 0, len(keys))
		product := 1
		for _, name := range keys {
			values, ok := matrixSliceValues(entry[name])
			if !ok {
				values = []any{entry[name]}
			}
			if len(values) == 0 {
				return nil, fmt.Errorf("needs:parallel:matrix %s must have at least one value", name)
			}
			axis := needMatrixAxis{name: name, values: make([]string, 0, len(values))}
			seen := make(map[string]bool)
			for _, value := range values {
				text := valueToString(value)
				if text == "" {
					return nil, fmt.Errorf("needs:parallel:matrix %s value must be a non-empty string or convertible to string", name)
				}
				if !seen[text] {
					seen[text] = true
					axis.values = append(axis.values, text)
				}
			}
			axes = append(axes, axis)
			product *= len(axis.values)
			if product > maxMatrixJobs {
				return nil, fmt.Errorf("needs:parallel:matrix selects more than %d jobs", maxMatrixJobs)
			}
		}
		combinations += product
		if combinations > maxMatrixJobs {
			return nil, fmt.Errorf("needs:parallel:matrix selects more than %d jobs", maxMatrixJobs)
		}
		result = append(result, axes)
	}
	return result, nil
}

// resolveMatrixExpressions replaces $[[ matrix.NAME ]] with the value of NAME
// in the parallel:matrix entry of the job that declares the need.
func resolveMatrixExpressions(value string, entry *MatrixEntry) (string, error) {
	var result strings.Builder
	for {
		start := strings.Index(value, "$[[")
		if start < 0 {
			result.WriteString(value)
			return result.String(), nil
		}
		end := strings.Index(value[start+3:], "]]")
		if end < 0 {
			return "", errors.New("unterminated matrix expression")
		}
		end += start + 3
		raw := value[start : end+2]
		match := matrixExpressionPattern.FindStringSubmatch(strings.TrimSpace(value[start+3 : end]))
		if match == nil {
			return "", fmt.Errorf("invalid matrix expression %q; use $[[ matrix.NAME ]]", raw)
		}
		if entry == nil {
			return "", fmt.Errorf("matrix expression %q requires the job to use parallel:matrix", raw)
		}
		resolved, exists := entry.Vars[match[1]]
		if !exists {
			return "", fmt.Errorf("matrix expression %q references %q, which is not defined in the job's parallel:matrix", raw, match[1])
		}
		result.WriteString(value[:start])
		result.WriteString(valueToString(resolved))
		value = value[end+2:]
	}
}

// matrixNeedNames resolves the matrix expressions of a needs:parallel:matrix
// value for one expanded job and returns the instance names it selects. As in
// GitLab, names use the selector's variable order, so it must match the
// needed job's declared order.
func matrixNeedNames(job string, entries [][]needMatrixAxis, entry *MatrixEntry) ([]string, error) {
	var names []string
	for _, axes := range entries {
		partial := [][]string{{}}
		for _, axis := range axes {
			next := make([][]string, 0, len(partial)*len(axis.values))
			for _, combination := range partial {
				for _, value := range axis.values {
					resolved, err := resolveMatrixExpressions(value, entry)
					if err != nil {
						return nil, err
					}
					next = append(next, append(append([]string(nil), combination...), resolved))
				}
			}
			partial = next
		}
		for _, values := range partial {
			names = append(names, job+": ["+strings.Join(values, ", ")+"]")
		}
	}
	return names, nil
}

// isMatrixParallel reports whether config comes from parallel:matrix rather
// than numeric parallel, which uses one unnamed synthetic axis.
func isMatrixParallel(config *MatrixConfig) bool {
	return config != nil && !(len(config.Axes) == 1 && config.Axes[0].Name == "")
}

func validateMatrixNeedAxes(entries [][]needMatrixAxis, config *MatrixConfig) error {
	if config == nil {
		return nil
	}
	for _, entry := range entries {
		matchesGroup := false
		for _, group := range config.Groups {
			if len(entry) != len(group) {
				continue
			}
			matches := true
			for i, axis := range entry {
				if axis.name != group[i].Name {
					matches = false
					break
				}
			}
			if matches {
				matchesGroup = true
				break
			}
		}
		if !matchesGroup {
			return fmt.Errorf("needs:parallel:matrix variables must match the names and order declared by the needed job")
		}
	}
	return nil
}

// matrixNeedJobs returns the included instances of a parallel:matrix job that
// a needs:parallel:matrix entry of jobID selects, in pipeline order. On error
// it also returns the diagnostic code.
func matrixNeedJobs(
	jobID string,
	need need,
	rawJobs map[string]map[string]any,
	matrixJobs map[string]*MatrixConfig,
	matrixEntries map[string]MatrixEntry,
	included []workflow.Job,
	baseIDs map[string]string,
) ([]string, string, error) {
	var current *MatrixEntry
	if entry, ok := matrixEntries[jobID]; ok && isMatrixParallel(matrixJobs[baseIDs[jobID]]) {
		current = &entry
	}
	// Resolve first so invalid expressions are reported even for optional needs.
	names, err := matrixNeedNames(need.job, need.matrix, current)
	if err != nil {
		return nil, "gitlab.needs.invalid", err
	}
	if _, exists := rawJobs[need.job]; !exists {
		if need.optional {
			return nil, "", nil
		}
		return nil, "gitlab.needs.missing", fmt.Errorf("needed job %q does not exist", need.job)
	}
	if !isMatrixParallel(matrixJobs[need.job]) {
		return nil, "gitlab.needs.invalid", fmt.Errorf("needs:parallel:matrix requires needed job %q to use parallel:matrix", need.job)
	}
	if err := validateMatrixNeedAxes(need.matrix, matrixJobs[need.job]); err != nil {
		return nil, "gitlab.needs.invalid", err
	}
	includedIDs := make(map[string]bool, len(included))
	for _, candidate := range included {
		includedIDs[candidate.ID] = true
	}
	selected := make(map[string]bool)
	for _, name := range names {
		if baseIDs[name] != need.job {
			return nil, "gitlab.needs.missing", fmt.Errorf("needed job %q does not exist; needs:parallel:matrix variables must match the order declared by %q", name, need.job)
		}
		if !includedIDs[name] {
			if need.optional {
				continue
			}
			return nil, "gitlab.needs.excluded", fmt.Errorf("needed job %q is excluded by its rules; mark the need optional to continue", name)
		}
		selected[name] = true
	}
	var matched []string
	for _, candidate := range included {
		if selected[candidate.ID] {
			matched = append(matched, candidate.ID)
		}
	}
	return matched, "", nil
}
