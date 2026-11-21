package workflow_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/workflow"
)

func TestDiagnosticComparableWithMissingVariables(t *testing.T) {
	first := workflow.Diagnostic{Severity: workflow.SeverityError, Code: "rule", Message: "missing"}
	input := []string{"CI_COMMIT_BRANCH", "CI_PROJECT_PATH"}
	first.SetMissingVariables(input)
	second := workflow.Diagnostic{Severity: workflow.SeverityError, Code: "rule", Message: "missing"}
	second.SetMissingVariables([]string{"CI_COMMIT_BRANCH", "CI_PROJECT_PATH"})
	if first != second || !slices.Contains([]workflow.Diagnostic{first}, second) || !map[workflow.Diagnostic]bool{first: true}[second] {
		t.Fatal("equal diagnostics must remain comparable")
	}
	input[0] = "changed"
	returned := first.MissingVariables()
	returned[0] = "changed"
	if !reflect.DeepEqual(first.MissingVariables(), []string{"CI_COMMIT_BRANCH", "CI_PROJECT_PATH"}) {
		t.Fatal("diagnostic names must not alias caller slices")
	}
	second.SetMissingVariables(nil)
	if first == second {
		t.Fatal("different missing names must not compare equal")
	}
	second.SetMissingVariables([]string{})
	if second != (workflow.Diagnostic{Severity: workflow.SeverityError, Code: "rule", Message: "missing"}) {
		t.Fatal("empty names must match the zero representation")
	}
}

func TestDiagnosticJSONRoundTrip(t *testing.T) {
	original := workflow.Diagnostic{Severity: workflow.SeverityError, Code: "rule", Message: "missing", JobID: "job", Source: "file", Line: 3, Column: 4}
	original.SetMissingVariables([]string{"CI_COMMIT_BRANCH", `CI_PROJECT_"PATH"`})
	data, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if string(fields["missing_variables"]) != `["CI_COMMIT_BRANCH","CI_PROJECT_\"PATH\""]` {
		t.Fatalf("unexpected missing variables: %s", data)
	}
	var decoded workflow.Diagnostic
	if err := json.Unmarshal(data, &decoded); err != nil || decoded != original {
		t.Fatalf("round trip = %#v, %v", decoded, err)
	}
	if err := json.Unmarshal([]byte(`{"message":"updated"}`), &decoded); err != nil || decoded.Message != "updated" || !reflect.DeepEqual(decoded.MissingVariables(), original.MissingVariables()) {
		t.Fatalf("partial decode = %#v, %v", decoded, err)
	}
	if err := json.Unmarshal([]byte(`{"missing_variables":null}`), &decoded); err != nil || len(decoded.MissingVariables()) != 0 {
		t.Fatalf("null names = %#v, %v", decoded, err)
	}
	data, err = json.Marshal(decoded)
	if err != nil || strings.Contains(string(data), "missing_variables") {
		t.Fatalf("empty names must be omitted: %s, %v", data, err)
	}
	decoded.SetMissingVariables([]string{"CI_COMMIT_BRANCH"})
	for _, invalid := range []string{
		`{"missing_variables":"CI_COMMIT_BRANCH"}`,
		`{"missing_variables":{"name":"CI_COMMIT_BRANCH"}}`,
		`{"missing_variables":["CI_PROJECT_X",42]}`,
	} {
		if err := json.Unmarshal([]byte(invalid), &decoded); err == nil {
			t.Fatalf("invalid missing_variables accepted: %s", invalid)
		}
		if !reflect.DeepEqual(decoded.MissingVariables(), []string{"CI_COMMIT_BRANCH"}) {
			t.Fatalf("invalid input changed names: %#v", decoded.MissingVariables())
		}
	}
	decoder := json.NewDecoder(strings.NewReader(`{"severity":2,"unexpected":true}`))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err == nil {
		t.Fatal("strict JSON decoding accepted an unknown field")
	}
}
