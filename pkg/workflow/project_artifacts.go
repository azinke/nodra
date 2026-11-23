package workflow

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ProjectArtifact identifies an artifact by the source provider's project,
// ref, and job identifiers.
type ProjectArtifact struct {
	Project string `json:"project"`
	Ref     string `json:"ref"`
	JobID   string `json:"job"`
}

func (source ProjectArtifact) Validate() error {
	const maxIdentifierBytes = 4096
	for _, field := range []struct{ name, value string }{
		{"project", source.Project}, {"ref", source.Ref}, {"job", source.JobID},
	} {
		if len(field.value) > maxIdentifierBytes || strings.TrimSpace(field.value) == "" ||
			!utf8.ValidString(field.value) || strings.ContainsFunc(field.value, unicode.IsControl) {
			return fmt.Errorf("project artifact %s must be a non-empty UTF-8 identifier of at most %d bytes without control characters", field.name, maxIdentifierBytes)
		}
	}
	return nil
}

func validateProjectArtifacts(job Job) error {
	sources := job.Artifacts.Projects
	if len(sources) == 0 {
		return nil
	}
	if job.Trigger != nil {
		return errors.New("project artifacts cannot be used in trigger jobs")
	}
	seen := make(map[ProjectArtifact]bool, len(sources))
	for _, source := range sources {
		if err := source.Validate(); err != nil {
			return err
		}
		if seen[source] {
			return errors.New("duplicate project artifact reference")
		}
		seen[source] = true
	}
	return nil
}
