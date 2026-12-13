package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Check the shipped editor schema against the actual project settings inventory
// and feed each documented example through the authoritative runtime parser.
func TestProjectEditorSchemaInventoryAndExamples(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "schemas", "nod-project.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Type                 string `json:"type"`
		AdditionalProperties bool   `json:"additionalProperties"`
		Properties           map[string]struct {
			Examples []any    `json:"examples"`
			Enum     []string `json:"enum"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatal(err)
	}
	if schema.Type != "object" || schema.AdditionalProperties {
		t.Fatal("schema must reject unknown settings")
	}
	want := []string{"version", "environment", "environment_merge"}
	for _, field := range fields {
		if userOnlySetting(field.key) {
			continue
		}
		if !strings.HasPrefix(field.key, "gitlab.") {
			want = append(want, field.key)
		}
	}
	want = append(want, "gitlab")
	slices.Sort(want)
	got := make([]string, 0, len(schema.Properties))
	for key, property := range schema.Properties {
		got = append(got, key)
		switch key {
		case "format", "isolation", "workspace_seed":
			choices := SettingChoices(key)
			slices.Sort(choices)
			slices.Sort(property.Enum)
			if !slices.Equal(property.Enum, choices) {
				t.Errorf("%s schema values %v differ from supported values %v", key, property.Enum, choices)
			}
		}
		if len(property.Examples) == 0 {
			t.Fatalf("%s needs a checked example", key)
		}
		for _, example := range property.Examples {
			documentValues := map[string]any{"version": 1, key: example}
			encoded, err := yaml.Marshal(documentValues)
			if err != nil {
				t.Fatal(err)
			}
			var document yaml.Node
			if err := yaml.Unmarshal(encoded, &document); err != nil {
				t.Fatal(err)
			}
			values, err := configValues(&document, true)
			if err != nil {
				t.Fatalf("schema example %s rejected by config parser: %v", key, err)
			}
			if key == "gitlab" {
				var s Settings
				for name, value := range values {
					if strings.HasPrefix(name, "gitlab.") {
						if err := assign(&s, name, value, t.TempDir()); err != nil {
							t.Fatalf("schema example %s rejected by settings validation: %v", name, err)
						}
					}
				}
			} else if key != "environment_merge" {
				var s Settings
				if err := assign(&s, key, values[key], t.TempDir()); err != nil {
					t.Fatalf("schema example %s rejected by settings validation: %v", key, err)
				}
			}
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("schema fields %v differ from settings inventory %v", got, want)
	}
}
