package gitlab

import (
	"testing"
)

// Benchmark parseParallel with various matrix sizes
func BenchmarkParseParallel(b *testing.B) {
	tests := map[string]any{
		"simple": map[string]any{
			"matrix": []any{
				map[string]any{
					"ruby": []any{"2.7", "3.0"},
				},
			},
		},
		"2x2": map[string]any{
			"matrix": []any{
				map[string]any{
					"ruby": []any{"2.7", "3.0"},
					"os":   []any{"linux", "macos"},
				},
			},
		},
		"3x3": map[string]any{
			"matrix": []any{
				map[string]any{
					"ruby":    []any{"2.6", "2.7", "3.0"},
					"os":      []any{"linux", "macos", "windows"},
					"version": []any{"v1", "v2", "v3"},
				},
			},
		},
		"large": map[string]any{
			"matrix": []any{
				map[string]any{
					"ruby":    []any{"2.6", "2.7", "3.0"},
					"os":      []any{"linux", "macos", "windows"},
					"version": []any{"v1", "v2", "v3"},
					"node":    []any{"12", "14", "16", "18"},
				},
			},
		},
	}

	for name, testData := range tests {
		b.Run(name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				_, _ = parseParallel(testData)
			}
		})
	}
}

// Benchmark Expand operation with various matrix sizes
func BenchmarkMatrixExpand(b *testing.B) {
	testCases := map[string]*MatrixConfig{
		"2x1": {
			Axes: []*MatrixAxis{
				{
					Name: "ruby",
					Values: []MatrixValue{
						{Str: "2.7", Index: 0},
						{Str: "3.0", Index: 1},
					},
				},
			},
			Titles: map[string][]string{"ruby": {"2.7", "3.0"}},
		},
		"2x2": {
			Axes: []*MatrixAxis{
				{
					Name: "os",
					Values: []MatrixValue{
						{Str: "linux", Index: 0},
						{Str: "macos", Index: 1},
					},
				},
				{
					Name: "ruby",
					Values: []MatrixValue{
						{Str: "2.7", Index: 0},
						{Str: "3.0", Index: 1},
					},
				},
			},
			Titles: map[string][]string{
				"os":   {"linux", "macos"},
				"ruby": {"2.7", "3.0"},
			},
		},
		"3x3x3": {
			Axes: []*MatrixAxis{
				{
					Name: "os",
					Values: []MatrixValue{
						{Str: "linux", Index: 0},
						{Str: "macos", Index: 1},
						{Str: "windows", Index: 2},
					},
				},
				{
					Name: "ruby",
					Values: []MatrixValue{
						{Str: "2.6", Index: 0},
						{Str: "2.7", Index: 1},
						{Str: "3.0", Index: 2},
					},
				},
				{
					Name: "version",
					Values: []MatrixValue{
						{Str: "v1", Index: 0},
						{Str: "v2", Index: 1},
						{Str: "v3", Index: 2},
					},
				},
			},
			Titles: map[string][]string{
				"os":      {"linux", "macos", "windows"},
				"ruby":    {"2.6", "2.7", "3.0"},
				"version": {"v1", "v2", "v3"},
			},
		},
		"4x3x2x2": {
			Axes: []*MatrixAxis{
				{
					Name: "node",
					Values: []MatrixValue{
						{Str: "12", Index: 0},
						{Str: "14", Index: 1},
						{Str: "16", Index: 2},
						{Str: "18", Index: 3},
					},
				},
				{
					Name: "os",
					Values: []MatrixValue{
						{Str: "linux", Index: 0},
						{Str: "macos", Index: 1},
						{Str: "windows", Index: 2},
					},
				},
				{
					Name: "ruby",
					Values: []MatrixValue{
						{Str: "2.7", Index: 0},
						{Str: "3.0", Index: 1},
					},
				},
				{
					Name: "cache",
					Values: []MatrixValue{
						{Str: "enabled", Index: 0},
						{Str: "disabled", Index: 1},
					},
				},
			},
			Titles: map[string][]string{
				"node":  {"12", "14", "16", "18"},
				"os":    {"linux", "macos", "windows"},
				"ruby":  {"2.7", "3.0"},
				"cache": {"enabled", "disabled"},
			},
		},
	}

	for name, config := range testCases {
		b.Run(name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				config.Expand()
			}
		})
	}
}

// Benchmark NameSuffix generation
func BenchmarkMatrixNameSuffix(b *testing.B) {
	config := &MatrixConfig{
		Axes: []*MatrixAxis{
			{
				Name: "os",
				Values: []MatrixValue{
					{Str: "linux", Index: 0},
					{Str: "macos", Index: 1},
				},
			},
			{
				Name: "ruby",
				Values: []MatrixValue{
					{Str: "2.7", Index: 0},
					{Str: "3.0", Index: 1},
				},
			},
		},
		Titles: map[string][]string{
			"os":   {"linux", "macos"},
			"ruby": {"2.7", "3.0"},
		},
	}

	entries := config.Expand()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		for _, entry := range entries {
			_ = entry.NameSuffix(config)
		}
	}
}

// Benchmark CINodeVariables generation
func BenchmarkMatrixCINodeVariables(b *testing.B) {
	config := &MatrixConfig{
		Axes: []*MatrixAxis{
			{
				Name: "os",
				Values: []MatrixValue{
					{Str: "linux", Index: 0},
					{Str: "macos", Index: 1},
				},
			},
			{
				Name: "ruby",
				Values: []MatrixValue{
					{Str: "2.7", Index: 0},
					{Str: "3.0", Index: 1},
				},
			},
		},
		Titles: map[string][]string{
			"os":   {"linux", "macos"},
			"ruby": {"2.7", "3.0"},
		},
	}

	entries := config.Expand()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		for _, entry := range entries {
			_ = entry.CINodeVariables(config)
		}
	}
}

// Benchmark parseMatrixSelector
func BenchmarkParseMatrixSelector(b *testing.B) {
	testCases := []string{
		"build",
		"build[ruby-2.7]",
		"test[os-linux_ruby-3.0]",
		"complex-job-name[a-1_b-2_c-3]",
	}

	for _, selector := range testCases {
		b.Run(selector, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				_ = parseMatrixSelector(selector)
			}
		})
	}
}

// BenchmarkFullMatrixExpansionEndToEnd measures the complete matrix expansion pipeline
// including parsing, expansion, ID generation, and variable resolution.
func BenchmarkFullMatrixExpansionEndToEnd(b *testing.B) {
	testCases := map[string]map[string]any{
		"simple_2x2": {
			"matrix": []any{
				map[string]any{
					"ruby": []any{"2.7", "3.0"},
					"os":   []any{"linux", "macos"},
				},
			},
		},
		"complex_3x3x2": {
			"matrix": []any{
				map[string]any{
					"ruby": []any{"2.6", "2.7", "3.0"},
					"os":   []any{"linux", "macos", "windows"},
					"node": []any{"12", "14"},
				},
			},
		},
	}

	for name, matrixConfig := range testCases {
		b.Run(name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				// Parse
				config, err := parseParallel(matrixConfig)
				if err != nil {
					b.Fatal(err)
				}

				// Expand
				entries := config.Expand()

				// Generate job IDs and variables (simulate full pipeline)
				for _, entry := range entries {
					_ = entry.NameSuffix(config)
					_ = entry.CINodeVariables(config)
				}
			}
		})
	}
}
