package gitlab

import (
	"errors"
	"math"
	"reflect"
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
	definitions, err := parseInputDefinitions(raw, defaultMaxInputs)
	if err != nil {
		t.Fatal(err)
	}
	return definitions
}

func TestInputInterpolationYAMLLocations(t *testing.T) {
	tests := []struct {
		name, source, target, message string
		inputs                        map[string]any
		line, column                  int
	}{
		{"nested array value", "job:\n  script:\n    - echo ok\n    - '$[[ inputs.missing ]]'\n", "", `input "missing" is not defined`, nil, 4, 7},
		{"nested mapping key", "job:\n  variables:\n    '$[[ inputs.missing ]]': value\n", "", `input "missing" is not defined`, nil, 3, 5},
		{"matrix mapping key", "job:\n  parallel:\n    matrix:\n      - '$[[ inputs.missing ]]': [value]\n", "", `input "missing" is not defined`, nil, 4, 9},
		{"non-string key", "job:\n  '$[[ inputs.list ]]': value\n", "", "mapping keys must produce strings", map[string]any{"list": []any{"x"}}, 2, 3},
		{"alias value", "anchor: &item\n  - '$[[ inputs.missing ]]'\ntarget: *item\n", "target", `input "missing" is not defined`, nil, 2, 5},
		{"merged value", "defaults: &defaults\n  field: '$[[ inputs.missing ]]'\ntarget:\n  <<: *defaults\n", "target", `input "missing" is not defined`, nil, 2, 10},
		{"merged key", "defaults: &defaults\n  '$[[ inputs.missing ]]': value\ntarget:\n  <<: *defaults\n", "target", `input "missing" is not defined`, nil, 2, 3},
		{"override before merge", "defaults: &defaults\n  field: ok\ntarget:\n  field: '$[[ inputs.missing ]]'\n  <<: *defaults\n", "target", `input "missing" is not defined`, nil, 4, 10},
		{"first merge wins", "a: &a {field: '$[[ inputs.missing ]]'}\nb: &b {field: ok}\ntarget:\n  <<: [*a, *b]\n", "target", `input "missing" is not defined`, nil, 1, 15},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node, _, err := parseSourceDocuments([]byte(tt.source), false)
			if err != nil {
				t.Fatal(err)
			}
			value, err := decodeYAMLNode(node, make(map[*yaml.Node]bool))
			if err != nil {
				t.Fatal(err)
			}
			if tt.target != "" {
				value = value.(map[string]any)[tt.target]
				node = mappingValue(node, tt.target)
			}
			_, err = interpolateInputsWithNode(value, node, tt.inputs, nil)
			var located *yamlNodeError
			if !errors.As(err, &located) || !strings.Contains(err.Error(), tt.message) || located.line != tt.line || located.column != tt.column {
				t.Fatalf("error = %v, location = %#v; want %d:%d containing %q", err, located, tt.line, tt.column, tt.message)
			}
		})
	}
}

func TestInputInterpolationWithNodePreservesBehavior(t *testing.T) {
	const source = "job:\n  '$[[ inputs.key ]]':\n    - '$[[ inputs.list ]]'\n    - !reference [.template, script]\n"
	node, _, err := parseSourceDocuments([]byte(source), false)
	if err != nil {
		t.Fatal(err)
	}
	value, err := decodeYAMLNode(node, make(map[*yaml.Node]bool))
	if err != nil {
		t.Fatal(err)
	}
	inputs := map[string]any{"key": "script", "list": []any{"first", "second"}}
	want, err := interpolateInputs(value, inputs, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := interpolateInputsWithNode(value, node, inputs, nil)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, error %v; want %#v", got, err, want)
	}
}

func TestEmbeddedInputCollections(t *testing.T) {
	inputs := map[string]any{
		"values": []any{"line\n#{value}", nil, 1.0, []any{}, map[string]any{"key": []any{false, 2}}, 1e20},
	}
	for _, tt := range []struct {
		expression string
		want       any
	}{
		{`value: $[[ inputs.values ]]`, `value: ["line\n\#{value}", nil, 1.0, [], {"key"=>[false, 2]}, 1.0e+20]`},
		{`hash: $[[ inputs.values[4] ]]`, `hash: {"key"=>[false, 2]}`},
		{`$[[ inputs.values ]]`, inputs["values"]},
	} {
		got, err := interpolateInputString(tt.expression, inputs, nil)
		if err != nil || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: got %#v, error %v; want %#v", tt.expression, got, err, tt.want)
		}
	}
	_, err := interpolateInputString(`$[[ inputs.large ]] suffix`, map[string]any{"large": []any{strings.Repeat("x", maxInputValueBytes-2)}}, nil)
	if err == nil || !strings.Contains(err.Error(), "shorter than") {
		t.Fatalf("oversized interpolation error = %v", err)
	}
	_, err = interpolateInputString(`$[[ inputs.large ]] suffix`, map[string]any{"large": []any{strings.Repeat("x", maxInputValueBytes-10)}}, nil)
	if err == nil || !strings.Contains(err.Error(), "shorter than") {
		t.Fatalf("oversized suffix error = %v", err)
	}
}

func TestInputFunctionsRequireStrings(t *testing.T) {
	inputs := map[string]any{"array": []any{"one"}, "number": 2, "text": "$VALUE"}
	for _, expression := range []string{
		`$[[ inputs.array | truncate(0, 2) ]]`,
		`prefix $[[ inputs.array | expand_vars ]]`,
		`$[[ inputs.number | truncate(0, 1) ]]`,
	} {
		if _, err := interpolateInputString(expression, inputs, nil); err == nil || !strings.Contains(err.Error(), "require a string") {
			t.Errorf("%s: expected string type error, got %v", expression, err)
		}
	}
	got, err := interpolateInputString(`$[[ inputs.text | expand_vars | truncate(0, 3) ]]`, inputs, map[string]string{"VALUE": "hello"})
	if err != nil || got != "hel" {
		t.Fatalf("string functions: got %#v, error %v", got, err)
	}
}

func TestRubyInputFloatFormatting(t *testing.T) {
	for _, tt := range []struct {
		value float64
		want  string
	}{
		{0.0001, "0.0001"},
		{0.00001, "1.0e-05"},
		{1000000.0, "1000000.0"},
		{1e14, "100000000000000.0"},
		{1e15, "1.0e+15"},
		{1000000000000000.1, "1000000000000000.1"},
		{math.Copysign(0, -1), "-0.0"},
		{math.Inf(1), "Infinity"},
		{math.NaN(), "NaN"},
	} {
		var output strings.Builder
		if err := writeRubyInput(&output, tt.value); err != nil || output.String() != tt.want {
			t.Errorf("%v: got %q, error %v; want %q", tt.value, output.String(), err, tt.want)
		}
	}
}

func TestInputInterpolationBudgetLocation(t *testing.T) {
	const source = "items:\n  - '$[[ inputs.big ]]'\n  - '$[[ inputs.big ]]'\n"
	node, _, err := parseSourceDocuments([]byte(source), false)
	if err != nil {
		t.Fatal(err)
	}
	value, err := decodeYAMLNode(node, make(map[*yaml.Node]bool))
	if err != nil {
		t.Fatal(err)
	}
	budget := maxInterpolatedSize - 1
	_, err = interpolateInputsAtNode(value, node, map[string]any{"big": "xx"}, nil, &budget, make(map[*yaml.Node]map[string]inputMappingNode))
	var located *yamlNodeError
	if !errors.As(err, &located) || located.line != 2 || located.column != 5 || !strings.Contains(err.Error(), "8 MiB") {
		t.Fatalf("error = %v, location = %#v", err, located)
	}
}

func TestInputInterpolationDuplicateKeyLocation(t *testing.T) {
	const source = "job:\n  '$[[ inputs.key ]]': first\n  script: second\n"
	node, _, err := parseSourceDocuments([]byte(source), false)
	if err != nil {
		t.Fatal(err)
	}
	value, err := decodeYAMLNode(node, make(map[*yaml.Node]bool))
	if err != nil {
		t.Fatal(err)
	}
	_, err = interpolateInputsWithNode(value, node, map[string]any{"key": "script"}, nil)
	var located *yamlNodeError
	if !errors.As(err, &located) || !strings.Contains(err.Error(), "duplicate mapping key") ||
		(located.line != 2 && located.line != 3) || located.column != 3 {
		t.Fatalf("error = %v, location = %#v", err, located)
	}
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

func TestConditionalInputBooleanCondition(t *testing.T) {
	definitions := inputDefinitionsForTest(t, `
publish: {type: boolean, default: false}
label: {default: "false"}
size:
  rules:
    - if: $[[ inputs.publish ]] && $[[ inputs.label ]]
      default: large
    - default: small
`)
	for publish, want := range map[bool]string{false: "small", true: "large"} {
		values, err := resolveInputs(definitions, map[string]any{"publish": publish})
		if err != nil || values["size"] != want {
			t.Fatalf("publish=%v: values=%v error=%v", publish, values, err)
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

func TestConditionalInputFallbackDefaultWithoutOptions(t *testing.T) {
	definitions := inputDefinitionsForTest(t, `
test: {default: "yes"}
example:
  rules:
    - if: '$[[ inputs.test ]] == "no"'
      default: alright
    - default: happy
dependent:
  rules:
    - if: '$[[ inputs.example ]] == "happy"'
      default: matched
    - default: other
`)
	for _, tt := range []struct {
		name      string
		provided  map[string]any
		example   string
		dependent string
	}{
		{"fallback", nil, "happy", "matched"},
		{"condition", map[string]any{"test": "no"}, "alright", "other"},
		{"unrestricted override", map[string]any{"example": "custom"}, "custom", "other"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			values, err := resolveInputs(definitions, tt.provided)
			if err != nil || values["example"] != tt.example || values["dependent"] != tt.dependent {
				t.Fatalf("values=%v error=%v; want example=%q dependent=%q", values, err, tt.example, tt.dependent)
			}
		})
	}
}

func TestConditionalInputFallbackNullDefault(t *testing.T) {
	definitions := inputDefinitionsForTest(t, `
config:
  rules:
    - default: null
`)
	if _, err := resolveInputs(definitions, nil); err == nil || !strings.Contains(err.Error(), "required input") {
		t.Fatalf("missing required input error: %v", err)
	}
	values, err := resolveInputs(definitions, map[string]any{"config": "custom"})
	if err != nil || values["config"] != "custom" {
		t.Fatalf("values=%v error=%v", values, err)
	}
}

func TestConditionalInputDefinitionFailures(t *testing.T) {
	for _, text := range []string{
		`x: {default: x, rules: [{options: [x], default: x}]}`,
		`x: {rules: [{options: [x]}]}`,
		`x: {rules: [{options: [x], default: y}]}`,
		`x: {rules: [{}]}`,
		`x: {type: number, rules: [{default: invalid}]}`,
		`x: {regex: '^valid$', rules: [{default: invalid}]}`,
		`x: {rules: [{default: x}, {default: y}]}`,
		`x: {rules: [{if: "$[[ inputs.missing ]] == 'x'", default: x}]}`,
		`x: {rules: [{options: [x], default: x}, {options: [y], default: y}]}`,
	} {
		var raw any
		if err := yaml.Unmarshal([]byte(text), &raw); err != nil {
			t.Fatal(err)
		}
		if _, err := parseInputDefinitions(raw, defaultMaxInputs); err == nil {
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
