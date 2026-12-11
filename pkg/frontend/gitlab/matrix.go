package gitlab

import (
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// MatrixAxis represents a single dimension in a matrix, with one or more values.
type MatrixAxis struct {
	Name   string        // axis name (e.g., "ruby", "os")
	Values []MatrixValue // typed values for this axis
}

// MatrixValue is a single value in a matrix axis, with type information.
type MatrixValue struct {
	Raw   any    // raw YAML value from config
	Str   string // stringified value for job naming
	Index int    // position in the axis values list
}

// MatrixConfig represents the full matrix configuration for a job.
type MatrixConfig struct {
	Axes   []*MatrixAxis       // union of all dimensions, sorted by name
	Titles map[string][]string // per-axis strings for jobs
	// Groups holds each parallel:matrix list item with axes in declaration
	// order. Each group is expanded independently, as GitLab does.
	Groups [][]*MatrixAxis
}

// MatrixEntry is a single expansion of a matrix (one combination across all axes).
type MatrixEntry struct {
	Index int            // sequential index of this entry
	Total int            // total number of entries
	Vars  map[string]any // values keyed by axis name
	Names []string       // axis names in declaration order, used for job naming
}

// matrixKeyOrderKey is a reserved key that the YAML decoder adds to each
// parallel:matrix entry to retain the declared axis order. The NUL byte keeps it
// distinct from user keys.
const matrixKeyOrderKey = "\x00nodra:matrix-key-order"

const maxMatrixJobs = 128

// parseParallel parses the parallel keyword from a job config.
// Returns the parsed MatrixConfig and any error.
// parallel can be:
// - nil (not set)
// - an integer (simple count, generates N identical jobs with CI_NODE_* variables)
// - a mapping (parallel:matrix form with axes)
// In GitLab CI, matrix is a list of entries, where each entry is a mapping of axis names to values.
// Values can be scalars or lists. When a value is a list, it creates multiple combinations.
func parseParallel(value any) (*MatrixConfig, error) {
	if value == nil {
		return nil, nil
	}

	// Simple numeric parallel: creates N identical jobs with CI_NODE_* variables
	// Handle both int and float64 (YAML parsers may parse integers as either)
	var count int
	switch v := value.(type) {
	case float64:
		count = int(v)
		if v != float64(count) {
			return nil, fmt.Errorf("parallel must be a positive integer")
		}
	case int:
		count = v
	case int64:
		count = int(v)
	default:
		// Not a number, try parsing as mapping
		mapping := configMap(value)
		if mapping == nil {
			return nil, fmt.Errorf("parallel must be a number or a mapping with matrix")
		}

		matrix, hasMatrix := mapping["matrix"]
		if !hasMatrix {
			return nil, fmt.Errorf("parallel mapping must contain matrix")
		}

		if matrix == nil {
			return nil, fmt.Errorf("parallel:matrix must be a list of mappings")
		}

		matrixList, ok := matrixSliceValues(matrix)
		if !ok || len(matrixList) == 0 {
			return nil, fmt.Errorf("parallel:matrix must be a list of mappings")
		}

		if len(matrixList) == 0 {
			return nil, fmt.Errorf("parallel:matrix must contain at least one mapping")
		}

		if len(matrixList) > 128 {
			return nil, fmt.Errorf("parallel:matrix must contain at most 128 mappings")
		}

		// Each entry in the matrix list is a mapping of axis names to values (scalars or lists)
		config := &MatrixConfig{
			Axes:   make([]*MatrixAxis, 0),
			Titles: make(map[string][]string),
		}

		axisValues := make(map[string]map[string]bool) // axis -> value -> seen
		axisList := make(map[string][]MatrixValue)     // axis -> union of values
		jobs := 0

		for _, raw := range matrixList {
			entry := configMap(raw)
			if entry == nil {
				return nil, fmt.Errorf("each parallel:matrix entry must be a mapping")
			}

			group := make([]*MatrixAxis, 0, len(entry))
			combinations := 1
			for _, axisName := range matrixEntryKeys(entry) {
				axisValue := entry[axisName]
				if axisValues[axisName] == nil {
					axisValues[axisName] = make(map[string]bool)
				}

				values := make([]any, 0)
				if list, ok := matrixSliceValues(axisValue); ok {
					values = list
				} else {
					values = []any{axisValue}
				}

				axis := &MatrixAxis{Name: axisName}
				seen := make(map[string]bool, len(values))
				for _, val := range values {
					str := valueToString(val)
					if str == "" {
						return nil, fmt.Errorf("parallel:matrix %s value must be a non-empty string or convertible to string", axisName)
					}
					if !seen[str] {
						seen[str] = true
						axis.Values = append(axis.Values, MatrixValue{Raw: val, Str: str, Index: len(axis.Values)})
					}
					if !axisValues[axisName][str] {
						axisValues[axisName][str] = true
						axisList[axisName] = append(axisList[axisName], MatrixValue{
							Raw:   val,
							Str:   str,
							Index: len(axisList[axisName]),
						})
					}
				}
				if len(axis.Values) == 0 {
					return nil, fmt.Errorf("parallel:matrix %s value list must contain at least one value", axisName)
				}
				group = append(group, axis)
				combinations *= len(axis.Values)
				if combinations > maxMatrixJobs {
					return nil, fmt.Errorf("parallel:matrix expands to more than %d jobs", maxMatrixJobs)
				}
			}
			if len(group) == 0 {
				continue
			}
			jobs += combinations
			if jobs > maxMatrixJobs {
				return nil, fmt.Errorf("parallel:matrix expands to more than %d jobs", maxMatrixJobs)
			}
			config.Groups = append(config.Groups, group)
		}

		// Sort axis names for deterministic ordering of the axis union
		sortedAxisNames := make([]string, 0, len(axisValues))
		for name := range axisValues {
			sortedAxisNames = append(sortedAxisNames, name)
		}
		sort.Strings(sortedAxisNames)

		// Build axes in sorted order
		for _, name := range sortedAxisNames {
			if len(axisList[name]) == 0 {
				continue
			}
			axis := &MatrixAxis{
				Name:   name,
				Values: axisList[name],
			}
			config.Axes = append(config.Axes, axis)

			// Build titles
			titles := make([]string, len(axisList[name]))
			for i, mv := range axisList[name] {
				titles[i] = mv.Str
			}
			config.Titles[name] = titles
		}

		if len(config.Axes) == 0 {
			return nil, fmt.Errorf("parallel:matrix entries define no axes")
		}

		return config, nil
	}

	// Numeric parallel handling (for int, float64, int64)
	if count <= 0 {
		return nil, fmt.Errorf("parallel must be a positive integer, got %d", count)
	}
	if count > 128 {
		return nil, fmt.Errorf("parallel must not exceed 128, got %d", count)
	}
	// For numeric parallel, create a single synthetic axis with index values
	// This allows Expand() to work uniformly for both numeric and matrix forms
	return &MatrixConfig{
		Axes: []*MatrixAxis{
			{
				Name: "", // Empty name indicates synthetic numeric parallel axis
				Values: func() []MatrixValue {
					vals := make([]MatrixValue, count)
					for i := 0; i < count; i++ {
						vals[i] = MatrixValue{
							Raw:   float64(i),
							Str:   fmt.Sprintf("%02d", i),
							Index: i,
						}
					}
					return vals
				}(),
			},
		},
		Titles: map[string][]string{},
	}, nil
}

// matrixEntryKeys returns the axis names of a parallel:matrix entry in
// declaration order when known; any other keys follow alphabetically.
func matrixEntryKeys(entry map[string]any) []string {
	keys := make([]string, 0, len(entry))
	seen := make(map[string]bool, len(entry))
	if order, ok := entry[matrixKeyOrderKey].([]any); ok {
		for _, item := range order {
			key, ok := item.(string)
			if _, exists := entry[key]; ok && exists && key != matrixKeyOrderKey && !seen[key] {
				seen[key] = true
				keys = append(keys, key)
			}
		}
	}
	rest := make([]string, 0, len(entry))
	for key := range entry {
		if key != matrixKeyOrderKey && !seen[key] {
			rest = append(rest, key)
		}
	}
	sort.Strings(rest)
	return append(keys, rest...)
}

func matrixSliceValues(value any) ([]any, bool) {
	if list, ok := value.([]any); ok {
		return list, true
	}
	reflected := reflect.ValueOf(value)
	if !reflected.IsValid() || reflected.Kind() != reflect.Array && reflected.Kind() != reflect.Slice {
		return nil, false
	}
	result := make([]any, reflected.Len())
	for i := 0; i < reflected.Len(); i++ {
		result[i] = reflected.Index(i).Interface()
	}
	return result, true
}

// valueToString converts a value to its string representation for matrix naming.
// Numeric types are converted to decimal strings without scientific notation.
func valueToString(val any) string {
	switch v := val.(type) {
	case string:
		return v
	case int, int8, int16, int32, int64:
		return fmt.Sprint(v)
	case uint, uint8, uint16, uint32, uint64:
		return fmt.Sprint(v)
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 32)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return fmt.Sprintf("%v", v)
	case nil:
		return ""
	default:
		reflected := reflect.ValueOf(val)
		if reflected.IsValid() {
			switch reflected.Kind() {
			case reflect.String:
				return reflected.String()
			case reflect.Bool:
				return strconv.FormatBool(reflected.Bool())
			case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
				return strconv.FormatInt(reflected.Int(), 10)
			case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
				return strconv.FormatUint(reflected.Uint(), 10)
			case reflect.Float32:
				return strconv.FormatFloat(reflected.Float(), 'f', -1, 32)
			case reflect.Float64:
				return strconv.FormatFloat(reflected.Float(), 'f', -1, 64)
			}
		}
		return ""
	}
}

// Expand generates all matrix entries for this config, computing the product
// across all axes while maintaining deterministic ordering.
// Assumes parseParallel has already validated the total size.
// Returns nil only if config is nil or has no axes.
func (mc *MatrixConfig) Expand() []MatrixEntry {
	if mc == nil || len(mc.Axes) == 0 {
		return nil
	}
	if len(mc.Groups) > 0 {
		var entries []MatrixEntry
		for _, group := range mc.Groups {
			entries = append(entries, expandAxes(group, len(entries))...)
		}
		for i := range entries {
			entries[i].Total = len(entries)
		}
		return entries
	}
	entries := expandAxes(mc.Axes, 0)
	for i := range entries {
		entries[i].Total = len(entries)
	}
	return entries
}

// expandAxes computes the product of axes in the given order. Total is left
// for the caller to fill in.
func expandAxes(axes []*MatrixAxis, offset int) []MatrixEntry {
	total := 1
	for _, axis := range axes {
		if len(axis.Values) == 0 {
			return nil
		}
		total *= len(axis.Values)
	}

	names := make([]string, len(axes))
	for j, axis := range axes {
		names[j] = axis.Name
	}
	entries := make([]MatrixEntry, total)
	indices := make([]int, len(axes))

	for i := 0; i < total; i++ {
		vars := make(map[string]any, len(axes))

		remaining := i
		for j := len(axes) - 1; j >= 0; j-- {
			axisLen := len(axes[j].Values)
			indices[j] = remaining % axisLen
			remaining /= axisLen
		}

		for j, axis := range axes {
			vars[axis.Name] = axis.Values[indices[j]].Raw
		}

		entries[i] = MatrixEntry{
			Index: offset + i,
			Vars:  vars,
			Names: names,
		}
	}

	return entries
}

// NameSuffix generates the suffix for expanded job names based on matrix values.
// For numeric parallel: "job 1/3", "job 2/3", etc.
// For matrix: "job: [2.7, linux]".
func (entry MatrixEntry) NameSuffix(config *MatrixConfig) string {
	if config == nil || len(config.Axes) == 0 {
		return ""
	}

	// Special case: numeric parallel has a single synthetic axis with empty name
	if len(config.Axes) == 1 && config.Axes[0].Name == "" {
		return fmt.Sprintf(" %d/%d", entry.Index+1, entry.Total)
	}

	names := entry.Names
	if names == nil {
		names = make([]string, 0, len(config.Axes))
		for _, axis := range config.Axes {
			names = append(names, axis.Name)
		}
	}
	parts := make([]string, 0, len(names))
	for _, name := range names {
		if val, exists := entry.Vars[name]; exists {
			parts = append(parts, valueToString(val))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return ": [" + strings.Join(parts, ", ") + "]"
}

// CINodeVariables returns the CI_NODE_* and CI_MATRIX_* variables for this entry.
func (entry MatrixEntry) CINodeVariables(config *MatrixConfig) map[string]string {
	env := make(map[string]string)
	env["CI_NODE_INDEX"] = fmt.Sprintf("%d", entry.Index+1) // GitLab uses 1-based indexing
	env["CI_NODE_TOTAL"] = fmt.Sprintf("%d", entry.Total)

	// Add CI_MATRIX_* aliases for named axes.
	if config != nil {
		for _, axis := range config.Axes {
			if axis.Name == "" {
				continue // Skip synthetic numeric parallel axis
			}
			if val, exists := entry.Vars[axis.Name]; exists {
				env[fmt.Sprintf("CI_MATRIX_%s", strings.ToUpper(axis.Name))] = valueToString(val)
			}
		}
	}

	return env
}

// MatrixSelector represents a needs reference to a matrix job.
// Either:
// - job name string (selects all matrix entries of that job)
// - mapping with job + matrix selector conditions
type MatrixSelector struct {
	Job        string            // base job name
	Conditions map[string]string // axis=value conditions (empty = all entries)
}

// parseMatrixSelector parses a needs reference that might target a matrix job.
// If the job name contains matrix expression syntax, returns a selector.
// Otherwise returns a nil selector (ordinary needs).
func parseMatrixSelector(jobName string) *MatrixSelector {
	// Check for matrix expression syntax like "build[ruby-2.7]"
	// For now, we support simple selectors

	if !strings.Contains(jobName, "[") {
		return nil
	}

	// Parse "build[ruby-2.7_os-linux]" format
	parts := strings.SplitN(jobName, "[", 2)
	if len(parts) != 2 || !strings.HasSuffix(parts[1], "]") {
		return nil // Not a valid selector
	}

	baseName := parts[0]
	condStr := parts[1][:len(parts[1])-1] // remove trailing ]

	selector := &MatrixSelector{
		Job:        baseName,
		Conditions: make(map[string]string),
	}

	// Parse conditions like "ruby-2.7_os-linux"
	for _, cond := range strings.Split(condStr, "_") {
		parts := strings.SplitN(cond, "-", 2)
		if len(parts) == 2 {
			selector.Conditions[parts[0]] = parts[1]
		}
	}

	return selector
}

// Matches returns true if the entry matches all selector conditions.
func (sel *MatrixSelector) Matches(entry MatrixEntry, config *MatrixConfig) bool {
	if sel == nil || len(sel.Conditions) == 0 {
		return true // No conditions means all entries match
	}

	for axis, expectedValue := range sel.Conditions {
		val, exists := entry.Vars[axis]
		if !exists {
			return false // Axis not in this entry
		}
		actualValue := valueToString(val)
		if actualValue != expectedValue {
			return false
		}
	}
	return true
}
