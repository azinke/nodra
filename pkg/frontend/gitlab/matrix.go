package gitlab

import (
	"fmt"
	"sort"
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
	Axes   []*MatrixAxis       // dimensions in axis order
	Titles map[string][]string // per-axis strings for jobs
}

// MatrixEntry is a single expansion of a matrix (one combination across all axes).
type MatrixEntry struct {
	Index int            // sequential index of this entry
	Total int            // total number of entries
	Vars  map[string]any // matrix.* variable values for this entry
}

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

		matrixList, ok := matrix.([]any)
		if !ok {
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

		// Collect all axes and their values from all matrix entries
		// For each axis, we build a list of all unique values across all entries
		axisValues := make(map[string]map[string]bool) // axis -> value -> seen
		axisList := make(map[string][]MatrixValue)     // axis -> sorted values

		for _, raw := range matrixList {
			entry := configMap(raw)
			if entry == nil {
				return nil, fmt.Errorf("each parallel:matrix entry must be a mapping")
			}

			// Process each axis in this entry
			for axisName, axisValue := range entry {
				if axisValues[axisName] == nil {
					axisValues[axisName] = make(map[string]bool)
				}

				// Handle both scalar and list values
				values := make([]any, 0)
				switch v := axisValue.(type) {
				case []any:
					values = v
				default:
					values = []any{v}
				}

				// Record all values for this axis
				for _, val := range values {
					str := valueToString(val)
					if str == "" {
						return nil, fmt.Errorf("parallel:matrix %s value must be a non-empty string or convertible to string", axisName)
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
			}
		}

		// Sort axis names for deterministic ordering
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

// valueToString converts a value to its string representation for matrix naming.
// Numeric types are converted to decimal strings without scientific notation.
func valueToString(val any) string {
	switch v := val.(type) {
	case string:
		return v
	case float64:
		// GitLab CI converts numeric values to strings without decimals when possible
		if v == float64(int(v)) {
			return fmt.Sprintf("%d", int(v))
		}
		// For decimals, use fixed-point format without scientific notation
		s := fmt.Sprintf("%.10f", v)
		s = strings.TrimRight(s, "0")
		s = strings.TrimRight(s, ".")
		return s
	case bool:
		return fmt.Sprintf("%v", v)
	case nil:
		return ""
	default:
		// Lists and maps are not supported as matrix values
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

	// Calculate total combinations
	total := 1
	for _, axis := range mc.Axes {
		if len(axis.Values) == 0 {
			return nil
		}
		total *= len(axis.Values)
	}

	entries := make([]MatrixEntry, total)
	indices := make([]int, len(mc.Axes))

	for i := 0; i < total; i++ {
		vars := make(map[string]any, len(mc.Axes))

		// Compute indices for this entry
		remaining := i
		for j := len(mc.Axes) - 1; j >= 0; j-- {
			axisLen := len(mc.Axes[j].Values)
			indices[j] = remaining % axisLen
			remaining /= axisLen
		}

		// Build the variable map
		for j, axis := range mc.Axes {
			valueIdx := indices[j]
			if valueIdx < len(axis.Values) {
				vars[axis.Name] = axis.Values[valueIdx].Raw
			}
		}

		entries[i] = MatrixEntry{
			Index: i,
			Total: total,
			Vars:  vars,
		}
	}

	return entries
}

// NameSuffix generates the suffix for expanded job names based on matrix values.
// For numeric parallel: "job[00]", "job[01]", etc.
// For matrix: "job[ruby-2.7_os-linux]"
func (entry MatrixEntry) NameSuffix(config *MatrixConfig) string {
	if config == nil || len(config.Axes) == 0 {
		return ""
	}

	// Special case: numeric parallel has a single synthetic axis with empty name
	if len(config.Axes) == 1 && config.Axes[0].Name == "" {
		// For numeric parallel, use the entry index formatted with zero-padding
		return fmt.Sprintf("[%02d]", entry.Index)
	}

	parts := make([]string, 0, len(config.Axes))
	for _, axis := range config.Axes {
		if val, exists := entry.Vars[axis.Name]; exists {
			parts = append(parts, fmt.Sprintf("%s-%s", axis.Name, valueToString(val)))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "[" + strings.Join(parts, "_") + "]"
}

// CINodeVariables returns the CI_NODE_* environment variables for this entry.
func (entry MatrixEntry) CINodeVariables(config *MatrixConfig) map[string]string {
	env := make(map[string]string)
	env["CI_NODE_INDEX"] = fmt.Sprintf("%d", entry.Index+1) // GitLab uses 1-based indexing
	env["CI_NODE_TOTAL"] = fmt.Sprintf("%d", entry.Total)

	// Add matrix.* variables (skip synthetic numeric parallel axis with empty name)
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
