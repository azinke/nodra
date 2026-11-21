package workflow

import (
	"encoding/json"
	"strings"
)

type Severity uint8

const (
	SeverityWarning Severity = iota + 1
	SeverityError
)

type Diagnostic struct {
	Severity            Severity            `json:"severity"`
	Code                string              `json:"code"`
	Message             string              `json:"message"`
	MissingVariableData MissingVariableList `json:"missing_variables,omitzero"`
	JobID               string              `json:"job_id,omitempty"`
	Source              string              `json:"source,omitempty"`
	Line                int                 `json:"line,omitempty"`
	Column              int                 `json:"column,omitempty"`
}

// MissingVariableList is an opaque, comparable encoding of variable names.
// Use Diagnostic.MissingVariables and Diagnostic.SetMissingVariables to access it.
type MissingVariableList struct {
	// encoded is empty or a canonical JSON string array produced by encoding/json.
	encoded string
}

// MissingVariables returns the invocation-context names associated with the
// diagnostic. The returned slice is independent of the diagnostic.
func (d Diagnostic) MissingVariables() []string {
	if d.MissingVariableData.encoded == "" {
		return nil
	}
	var names []string
	if err := json.Unmarshal([]byte(d.MissingVariableData.encoded), &names); err != nil {
		panic("workflow: invalid MissingVariableList invariant: " + err.Error())
	}
	return names
}

// SetMissingVariables replaces the invocation-context names on the diagnostic.
func (d *Diagnostic) SetMissingVariables(names []string) {
	if len(names) == 0 {
		d.MissingVariableData = MissingVariableList{}
		return
	}
	// A slice of strings cannot produce a json.Marshal error.
	encoded, err := json.Marshal(names)
	if err != nil {
		panic("workflow: encode missing variables: " + err.Error())
	}
	d.MissingVariableData = MissingVariableList{encoded: string(encoded)}
}

func (names MissingVariableList) MarshalJSON() ([]byte, error) {
	if names.encoded == "" {
		return []byte("null"), nil
	}
	var values []string
	if err := json.Unmarshal([]byte(names.encoded), &values); err != nil {
		return nil, err
	}
	return json.Marshal(values)
}

func (names *MissingVariableList) UnmarshalJSON(data []byte) error {
	var values []string
	if err := json.Unmarshal(data, &values); err != nil {
		return err
	}
	var diagnostic Diagnostic
	diagnostic.SetMissingVariables(values)
	*names = diagnostic.MissingVariableData
	return nil
}

type ValidationError struct {
	diagnostics []Diagnostic
}

func (e *ValidationError) Error() string {
	if e == nil || len(e.diagnostics) == 0 {
		return "workflow validation failed"
	}
	messages := make([]string, len(e.diagnostics))
	for i, diagnostic := range e.diagnostics {
		messages[i] = diagnostic.Message
	}
	return strings.Join(messages, "; ")
}

func (e *ValidationError) Diagnostics() []Diagnostic {
	if e == nil {
		return nil
	}
	return append([]Diagnostic(nil), e.diagnostics...)
}

func newValidationError(diagnostics []Diagnostic) error {
	if len(diagnostics) == 0 {
		return nil
	}
	return &ValidationError{diagnostics: append([]Diagnostic(nil), diagnostics...)}
}

func diagnostic(code, message, jobID string) Diagnostic {
	return Diagnostic{
		Severity: SeverityError,
		Code:     code,
		Message:  message,
		JobID:    jobID,
	}
}
