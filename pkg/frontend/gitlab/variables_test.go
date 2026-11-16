package gitlab

import (
	"fmt"
	"strings"
	"testing"
)

func TestExpansionBoundsAndReferences(t *testing.T) {
	values := map[string]variable{
		"VALUE": {value: "ok", expand: true},
		"RAW":   {value: "$VALUE", expand: false},
		"TEST":  {value: "${VALUE}/$RAW/$$VALUE/${MISSING}/$MISSING/%VALUE%/%%VALUE%%", expand: true},
	}
	result, err := expandVariables(values)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := result["TEST"], "ok/$VALUE/$$VALUE/${MISSING}/$MISSING/ok/%%VALUE%%"; got != want {
		t.Fatalf("expanded = %q, want %q", got, want)
	}
	values = map[string]variable{"V0": {value: "result", expand: true}}
	for i := 1; i < 50; i++ {
		values[fmt.Sprintf("V%d", i)] = variable{value: fmt.Sprintf("$V%d", i-1), expand: true}
	}
	result, err = expandVariables(values)
	if err != nil || result["V49"] != "result" {
		t.Fatalf("deep expansion = %q, %v", result["V49"], err)
	}
	values = map[string]variable{
		"BIG": {value: strings.Repeat("x", MaxSourceBytes/2), expand: false},
		"OUT": {value: "$BIG$BIG$BIG", expand: true},
	}
	if _, err := expandVariables(values); err == nil {
		t.Fatal("expected expansion size error")
	}
	if _, err := expandStringBounded(strings.Repeat("$BIG", 3), map[string]string{"BIG": strings.Repeat("x", MaxSourceBytes/2)}); err == nil {
		t.Fatal("expected substitution size error")
	}
}

func TestWorkflowNameUsesGitLabNameExpansion(t *testing.T) {
	got, err := expandWorkflowName("literal-$$TAG-%%TAG%-${MISSING}", map[string]string{"TAG": "value"})
	if err != nil {
		t.Fatal(err)
	}
	if got != "literal-$value-%value-" {
		t.Fatalf("expanded name = %q", got)
	}
}
