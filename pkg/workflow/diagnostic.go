package workflow

import (
	"strings"
)

type Severity uint8

const (
	SeverityWarning Severity = iota + 1
	SeverityError
)

type Diagnostic struct {
	Severity Severity `json:"severity"`
	Code     string   `json:"code"`
	Message  string   `json:"message"`
	JobID    string   `json:"job_id,omitempty"`
	Source   string   `json:"source,omitempty"`
	Line     int      `json:"line,omitempty"`
	Column   int      `json:"column,omitempty"`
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
