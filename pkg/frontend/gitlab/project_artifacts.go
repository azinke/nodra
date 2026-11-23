package gitlab

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/azinke/nodra/pkg/workflow"
)

const maxProjectArtifacts = 5

var projectPathSegment = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

func validateProjectArtifact(source workflow.ProjectArtifact) error {
	if err := source.Validate(); err != nil {
		return err
	}
	if !validProjectPath(source.Project) {
		return errors.New("project artifact requires a full project path")
	}
	return nil
}

func validProjectPath(project string) bool {
	if len(project) > 1024 || !strings.Contains(project, "/") {
		return false
	}
	for part := range strings.SplitSeq(project, "/") {
		if part == "." || part == ".." || !projectPathSegment.MatchString(part) {
			return false
		}
	}
	return true
}

func needsProject(mapping map[string]any) (need, error) {
	for _, key := range []string{"pipeline", "parallel", "optional"} {
		if _, exists := mapping[key]; exists {
			return need{}, fmt.Errorf("needs:project cannot be combined with needs:%s", key)
		}
	}
	project, _ := mapping["project"].(string)
	ref, _ := mapping["ref"].(string)
	job, _ := mapping["job"].(string)
	if strings.TrimSpace(project) == "" || strings.TrimSpace(ref) == "" || strings.TrimSpace(job) == "" || mapping["artifacts"] != true {
		return need{}, errors.New("needs:project requires a project path, job name, ref, and artifacts: true")
	}
	return need{project: project, ref: ref, job: job, artifacts: true}, nil
}

func linkProjectArtifact(job *workflow.Job, reference need, environment map[string]string) error {
	var source workflow.ProjectArtifact
	for _, field := range []struct {
		name, raw string
		dest      *string
	}{
		{"project", reference.project, &source.Project},
		{"ref", reference.ref, &source.Ref},
		{"job", reference.job, &source.JobID},
	} {
		value, err := expandStringBounded(field.raw, environment)
		if err != nil {
			return fmt.Errorf("expand needs:project %s: %w", field.name, err)
		}
		*field.dest = value
	}
	if err := validateProjectArtifact(source); err != nil {
		return err
	}
	if job.Artifacts == nil {
		job.Artifacts = &workflow.ArtifactSpec{}
	}
	job.Artifacts.Projects = append(job.Artifacts.Projects, source)
	return nil
}
