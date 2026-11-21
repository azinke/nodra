package gitlab

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func inputDefinitionsForTest(t *testing.T, text string) map[string]inputDefinition {
	t.Helper()
	var raw any
	if err := yaml.Unmarshal([]byte(text), &raw); err != nil {
		t.Fatal(err)
	}
	definitions, err := parseInputDefinitions(raw)
	if err != nil {
		t.Fatal(err)
	}
	return definitions
}

func TestConditionalInputsFirstMatchTypedConditionsAndValidation(t *testing.T) {
	definitions := inputDefinitionsForTest(t, `
publish: {type: boolean, default: false}
provider: {default: aws}
size:
  rules:
    - if: $[[ inputs.publish ]] == true && $[[ inputs.provider ]] == 'aws'
      options: [large, largest]
      default: large
    - if: $[[ inputs.publish ]] == true
      options: [medium]
      default: medium
    - options: [small]
      default: small
`)
	for _, test := range []struct {
		name     string
		provided map[string]any
		want     string
	}{
		{"false condition", nil, "small"},
		{"first match", map[string]any{"publish": true}, "large"},
		{"second match", map[string]any{"publish": true, "provider": "gcp"}, "medium"},
		{"explicit override", map[string]any{"publish": true, "size": "largest"}, "largest"},
		{"literal condition value", map[string]any{"provider": "aws' || true || '", "publish": true}, "medium"},
	} {
		t.Run(test.name, func(t *testing.T) {
			values, err := resolveInputs(definitions, test.provided)
			if err != nil || values["size"] != test.want {
				t.Fatalf("values=%v error=%v", values, err)
			}
		})
	}
	for _, provided := range []map[string]any{
		{"size": "large"}, {"publish": true, "size": "small"}, {"unknown": "value"}, {"publish": 42},
	} {
		if _, err := resolveInputs(definitions, provided); err == nil {
			t.Fatalf("accepted invalid inputs %v", provided)
		}
	}
}

func TestConditionalInputNullDefaultRequiresExplicitValue(t *testing.T) {
	definitions := inputDefinitionsForTest(t, `
mode: {default: custom}
config:
  rules:
    - if: $[[ inputs.mode ]] == 'custom'
      default: null
    - options: [standard]
      default: standard
`)
	if _, err := resolveInputs(definitions, nil); err == nil || !strings.Contains(err.Error(), "required input") {
		t.Fatalf("missing conditional required input error: %v", err)
	}
	values, err := resolveInputs(definitions, map[string]any{"config": "custom-value"})
	if err != nil || values["config"] != "custom-value" {
		t.Fatalf("values=%v error=%v", values, err)
	}
	values, err = resolveInputs(definitions, map[string]any{"mode": "standard"})
	if err != nil || values["config"] != "standard" {
		t.Fatalf("fallback values=%v error=%v", values, err)
	}
}

func TestConditionalInputDefinitionFailures(t *testing.T) {
	for _, text := range []string{
		`x: {default: x, rules: [{options: [x], default: x}]}`,
		`x: {rules: [{options: [x]}]}`,
		`x: {rules: [{options: [x], default: y}]}`,
		`x: {rules: [{default: x}]}`,
		`x: {rules: [{if: "$[[ inputs.missing ]] == 'x'", default: x}]}`,
		`x: {rules: [{options: [x], default: x}, {options: [y], default: y}]}`,
	} {
		var raw any
		if err := yaml.Unmarshal([]byte(text), &raw); err != nil {
			t.Fatal(err)
		}
		if _, err := parseInputDefinitions(raw); err == nil {
			t.Fatalf("accepted invalid definition %s", text)
		}
	}
	definitions := inputDefinitionsForTest(t, `
x: {rules: [{if: "$[[ inputs.y ]] == 'x'", default: x}]}
y: {rules: [{if: "$[[ inputs.x ]] == 'x'", default: x}]}
`)
	if _, err := resolveInputs(definitions, nil); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("cycle error=%v", err)
	}
}
