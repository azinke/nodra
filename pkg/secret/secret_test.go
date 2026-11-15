package secret

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestValueRedactsFormattingAndSerialization(t *testing.T) {
	value, err := NewValue([]byte("credential-bytes"))
	if err != nil {
		t.Fatal(err)
	}
	for _, rendered := range []string{
		fmt.Sprint(value), fmt.Sprintf("%v", value), fmt.Sprintf("%+v", value),
		fmt.Sprintf("%#v", value), fmt.Sprintf("%s", value),
	} {
		if strings.Contains(rendered, "credential-bytes") || rendered != "[REDACTED]" {
			t.Errorf("format leaked or changed: %q", rendered)
		}
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != `"[REDACTED]"` {
		t.Fatalf("JSON representation = %s", encoded)
	}
	text, err := value.MarshalText()
	if err != nil || string(text) != "[REDACTED]" {
		t.Fatalf("text representation = %q, %v", text, err)
	}
	revealed := value.Reveal()
	revealed[0] = 'X'
	if got := string(value.Reveal()); got != "credential-bytes" {
		t.Fatalf("Reveal modified the stored value: %q", got)
	}
}

func TestValueRejectsEmpty(t *testing.T) {
	_, err := NewValue(nil)
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("NewValue(nil) error = %v", err)
	}
}

func TestRefValidationAndEnvironmentNames(t *testing.T) {
	for _, ref := range []Ref{{Scope: "default", Name: "token"}, {Scope: "team-1", Name: "API_KEY"}} {
		if err := ref.Validate(); err != nil {
			t.Errorf("valid ref %v rejected: %v", ref, err)
		}
	}
	for _, ref := range []Ref{
		{}, {Scope: "default", Name: "bad/name"}, {Scope: "default", Name: "bad=name"},
		{Scope: "bad scope", Name: "token"}, {Scope: "default", Name: "line\nbreak"},
	} {
		if err := ref.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("invalid ref %q/%q error = %v", ref.Scope, ref.Name, err)
		}
	}
	for name, want := range map[string]bool{
		"CI_JOB_TOKEN": true, "_": true, "1INVALID": false, "bad-name": false, "": false,
		"ÜVAR": false,
	} {
		if got := ValidEnvName(name); got != want {
			t.Errorf("ValidEnvName(%q) = %t, want %t", name, got, want)
		}
	}
}
