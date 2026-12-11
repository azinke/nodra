package gitlab

import (
	"fmt"
	"testing"
)

func TestMatrixParseAndExpand(t *testing.T) {
	tests := []struct {
		name    string
		config  any
		wantErr bool
		wantLen int // expected number of expanded entries
	}{
		{
			name:    "nil parallel",
			config:  nil,
			wantErr: false,
			wantLen: 0,
		},
		{
			name:    "numeric parallel 1",
			config:  1.0,
			wantErr: false,
			wantLen: 1,
		},
		{
			name:    "numeric parallel 5",
			config:  5.0,
			wantErr: false,
			wantLen: 5,
		},
		{
			name:    "numeric parallel 128 (max)",
			config:  128.0,
			wantErr: false,
			wantLen: 128,
		},
		{
			name:    "numeric parallel 129 (exceeds max)",
			config:  129.0,
			wantErr: true,
			wantLen: 0,
		},
		{
			name:    "numeric parallel 0 (invalid)",
			config:  0.0,
			wantErr: true,
			wantLen: 0,
		},
		{
			name:    "numeric parallel fractional (invalid)",
			config:  1.5,
			wantErr: true,
			wantLen: 0,
		},
		{
			name:    "matrix entries expand independently",
			config:  map[string]any{"matrix": []any{map[string]any{"ruby": "2.7", "os": "linux"}, map[string]any{"ruby": "3.0", "os": "ubuntu"}}},
			wantErr: false,
			wantLen: 2,
		},
		{
			name:    "matrix entries with list values",
			config:  map[string]any{"matrix": []any{map[string]any{"ruby": []any{"2.7", "3.0"}, "os": "linux"}, map[string]any{"ruby": "2.7", "os": "macos"}, map[string]any{"ruby": "3.0", "os": "linux"}}},
			wantErr: false,
			wantLen: 4, // 2 + 1 + 1
		},
		{
			name:    "matrix entries with typed string slice",
			config:  map[string]any{"matrix": []any{map[string]any{"ruby": []string{"2.7", "3.0"}, "os": "linux"}}},
			wantErr: false,
			wantLen: 2,
		},
		{
			name:    "typed matrix entry slice",
			config:  map[string]any{"matrix": []map[string]any{{"ruby": "2.7", "os": "linux"}, {"ruby": "3.0", "os": "macos"}}},
			wantErr: false,
			wantLen: 2,
		},
		{
			name:    "matrix entry with empty list",
			config:  map[string]any{"matrix": []any{map[string]any{"ruby": []any{}, "os": "linux"}}},
			wantErr: true,
		},
		{
			name:    "matrix expansion exceeds max",
			config:  map[string]any{"matrix": []any{map[string]any{"A": matrixSeq(100)}, map[string]any{"B": matrixSeq(29)}}},
			wantErr: true,
		},
		{
			name:    "duplicate values across entries",
			config:  map[string]any{"matrix": []any{map[string]any{"ruby": "2.7", "os": "linux"}, map[string]any{"ruby": "2.7", "os": "macos"}}},
			wantErr: false,
			wantLen: 2, // 1 unique ruby value (2.7) * 2 unique os values = 2 jobs
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, err := parseParallel(tt.config)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseParallel() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err != nil {
				return
			}
			if config == nil {
				if tt.wantLen > 0 {
					t.Errorf("parseParallel() got nil config, want non-nil")
				}
				return
			}
			entries := config.Expand()
			if len(entries) != tt.wantLen {
				t.Errorf("Expand() got %d entries, want %d", len(entries), tt.wantLen)
			}
		})
	}
}

func matrixSeq(n int) []any {
	values := make([]any, n)
	for i := range values {
		values[i] = fmt.Sprintf("v%d", i)
	}
	return values
}

func TestMatrixValueToString(t *testing.T) {
	tests := []struct {
		name string
		val  any
		want string
	}{
		{"string", "2.7", "2.7"},
		{"float int", 2.0, "2"},
		{"float decimal", 2.5, "2.5"},
		{"float small decimal", 0.0001, "0.0001"},
		{"float large", 1000000.0, "1000000"},
		{"bool true", true, "true"},
		{"bool false", false, "false"},
		{"nil", nil, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := valueToString(tt.val)
			if got != tt.want {
				t.Errorf("valueToString() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMatrixNameSuffix(t *testing.T) {
	t.Run("matrix suffix", func(t *testing.T) {
		config := &MatrixConfig{
			Axes: []*MatrixAxis{
				{Name: "ruby", Values: []MatrixValue{
					{Raw: "2.7", Str: "2.7", Index: 0},
					{Raw: "3.0", Str: "3.0", Index: 1},
				}},
				{Name: "os", Values: []MatrixValue{
					{Raw: "linux", Str: "linux", Index: 0},
					{Raw: "macos", Str: "macos", Index: 1},
				}},
			},
			Titles: map[string][]string{
				"ruby": {"2.7", "3.0"},
				"os":   {"linux", "macos"},
			},
		}

		entry := MatrixEntry{
			Index: 0,
			Total: 4,
			Vars: map[string]any{
				"ruby": "2.7",
				"os":   "linux",
			},
		}

		suffix := entry.NameSuffix(config)
		if suffix != ": [2.7, linux]" {
			t.Errorf("NameSuffix() = %q, want %q", suffix, ": [2.7, linux]")
		}
	})

	t.Run("numeric parallel suffix", func(t *testing.T) {
		config, err := parseParallel(5.0)
		if err != nil {
			t.Fatalf("parseParallel(5.0) error = %v", err)
		}

		entries := config.Expand()
		if len(entries) != 5 {
			t.Fatalf("expected 5 entries, got %d", len(entries))
		}

		for i, entry := range entries {
			suffix := entry.NameSuffix(config)
			expected := fmt.Sprintf(" %d/5", i+1)
			if suffix != expected {
				t.Errorf("NameSuffix() entry %d = %q, want %q", i, suffix, expected)
			}
		}
	})
}

func TestMatrixCINodeVariables(t *testing.T) {
	config := &MatrixConfig{
		Axes: []*MatrixAxis{
			{Name: "ruby", Values: []MatrixValue{
				{Raw: "2.7", Str: "2.7", Index: 0},
			}},
		},
		Titles: map[string][]string{
			"ruby": {"2.7"},
		},
	}

	entry := MatrixEntry{
		Index: 0,
		Total: 2,
		Vars: map[string]any{
			"ruby": "2.7",
		},
	}

	env := entry.CINodeVariables(config)

	if env["CI_NODE_INDEX"] != "1" { // 1-based indexing
		t.Errorf("CI_NODE_INDEX = %q, want 1", env["CI_NODE_INDEX"])
	}
	if env["CI_NODE_TOTAL"] != "2" {
		t.Errorf("CI_NODE_TOTAL = %q, want 2", env["CI_NODE_TOTAL"])
	}
	if env["CI_MATRIX_RUBY"] != "2.7" {
		t.Errorf("CI_MATRIX_RUBY = %q, want 2.7", env["CI_MATRIX_RUBY"])
	}
}

func TestMatrixSelector(t *testing.T) {
	tests := []struct {
		name    string
		jobName string
		wantNil bool
	}{
		{"simple job", "build", true},
		{"matrix selector", "build[ruby-2.7_os-linux]", false},
		{"incomplete selector", "build[", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sel := parseMatrixSelector(tt.jobName)
			if (sel == nil) != tt.wantNil {
				t.Errorf("parseMatrixSelector(%q) nil = %v, want %v", tt.jobName, sel == nil, tt.wantNil)
			}
			if sel != nil && sel.Job == "" {
				t.Errorf("parseMatrixSelector() returned selector with empty Job")
			}
		})
	}
}

func TestMatrixSelectorNonExistentAxis(t *testing.T) {
	sel := parseMatrixSelector("job[nonexistent-value]")
	if sel == nil {
		t.Fatal("parseMatrixSelector should parse selector format")
	}

	entry := MatrixEntry{Vars: map[string]any{"ruby": "2.7"}}
	config := &MatrixConfig{
		Axes: []*MatrixAxis{
			{Name: "ruby", Values: []MatrixValue{{Str: "2.7", Index: 0}}},
		},
	}

	if sel.Matches(entry, config) {
		t.Error("Should not match when selected axis doesn't exist in entry")
	}
}
