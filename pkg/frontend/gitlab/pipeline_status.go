package gitlab

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/azinke/nodra/pkg/workflow"
)

func lowerPipelineStatus(raw any, environment map[string]string) (*workflow.PipelineStatus, error) {
	mapping, ok := raw.(map[string]any)
	if !ok {
		return nil, nil
	}
	value, exists := mapping["pipeline"]
	if !exists {
		return nil, nil
	}
	project, _ := value.(string)
	if len(mapping) != 1 || strings.TrimSpace(project) == "" {
		return nil, errors.New("a pipeline status mirror requires needs: {pipeline: PROJECT}; artifact inputs use a needs list")
	}
	project, err := expandStringBounded(project, environment)
	if err != nil {
		return nil, fmt.Errorf("expand needs:pipeline project: %w", err)
	}
	if !strings.Contains(project, "/") && projectPathSegment.MatchString(project) && project != "." && project != ".." {
		namespace := environment["CI_PROJECT_NAMESPACE"]
		if namespace == "" {
			if name := environment["CI_PROJECT_PATH"]; validProjectPath(name) {
				namespace = path.Dir(name)
			}
		}
		if namespace != "" {
			project = namespace + "/" + project
		}
	}
	if !validProjectPath(project) {
		return nil, errors.New("needs:pipeline requires a full project path or a known current project namespace")
	}
	return &workflow.PipelineStatus{Project: project}, nil
}

func checkPipelineStatusKeywords(raw map[string]any) error {
	if value, exists := raw["parallel"]; exists && configMap(value)["matrix"] == nil {
		return atKeyword("parallel", errors.New("a pipeline status mirror supports only parallel:matrix"))
	}
	for _, key := range []string{
		"trigger", "run", "script", "before_script", "after_script", "image", "services", "tags",
		"artifacts", "cache", "dependencies", "hooks", "secrets", "environment", "coverage",
		"release", "pages", "publish", "id_tokens", "identity", "dast_configuration",
	} {
		if _, exists := raw[key]; exists {
			return atKeyword(key, fmt.Errorf("a pipeline status mirror cannot be combined with %s", key))
		}
	}
	return nil
}
