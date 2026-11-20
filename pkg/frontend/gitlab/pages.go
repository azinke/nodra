package gitlab

import (
	"errors"
	"fmt"
	"math"
	"path"
	"strings"
	"time"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/workflow"
)

// defaultPrefixExpiry is GitLab's expiry for path-prefixed deployments.
const defaultPrefixExpiry = 24 * time.Hour

// pagesValue lowers GitLab Pages publication. A job publishes Pages when its
// pages keyword is true or a mapping, or when it is named pages and has no
// pages keyword. The publish directory is pages:publish, then the deprecated
// job publish keyword, then public.
func pagesValue(name string, raw map[string]any, env map[string]string) (*workflow.Pages, []workflow.Diagnostic, error) {
	var warnings []workflow.Diagnostic
	for _, keyword := range []string{"pages", "publish"} {
		if value, exists := raw[keyword]; exists {
			if err := validateUnavailableKeyword(keyword, value); err != nil {
				return nil, nil, err
			}
		}
	}
	value, exists := raw["pages"]
	enabled := exists && value != false || !exists && name == "pages"
	if exists && value == false {
		warnings = append(warnings, warning("gitlab.pages.disabled", fmt.Sprintf("job %q keyword %q is false; Pages publication is disabled and the ordinary job can run locally", name, "pages"), name))
	}
	if !enabled {
		if _, exists := raw["publish"]; exists {
			warnings = append(warnings, warning("gitlab.pages.ignored", fmt.Sprintf("job %q keyword %q applies only to Pages jobs and is ignored", name, "publish"), name))
		}
		return nil, warnings, nil
	}
	config := configMap(value)
	publish := "public"
	if text, ok := config["publish"].(string); ok {
		publish = text
	} else if text, ok := raw["publish"].(string); ok {
		publish = text
	}
	var err error
	pages := &workflow.Pages{}
	if pages.Publish, err = pagesPublish(publish, env); err != nil {
		return nil, nil, err
	}
	if text, ok := config["path_prefix"].(string); ok {
		expanded, err := expandStringBounded(text, env)
		if err != nil {
			return nil, nil, fmt.Errorf("pages:path_prefix: %w", err)
		}
		pages.PathPrefix = pagesPathPrefix(expanded)
	}
	if pages.PathPrefix != "" {
		pages.ExpireIn = defaultPrefixExpiry
	}
	if text, ok := config["expire_in"].(string); ok {
		expanded, err := expandStringBounded(text, env)
		if err != nil {
			return nil, nil, fmt.Errorf("pages:expire_in: %w", err)
		}
		if strings.EqualFold(strings.TrimSpace(expanded), "never") {
			pages.ExpireIn = 0
		} else if pages.ExpireIn, err = pagesExpiry(expanded); err != nil {
			return nil, nil, fmt.Errorf("pages:expire_in %q must be never or a positive duration", expanded)
		}
	}
	return pages, warnings, nil
}

// pagesExpiry parses a Pages expiry, which unlike a job timeout has no
// 30-day ceiling.
func pagesExpiry(text string) (time.Duration, error) {
	if duration, err := time.ParseDuration(text); err == nil && duration > 0 {
		return duration, nil
	}
	if len(text) > maxTimeoutLength {
		return 0, errors.New("duration is too long")
	}
	return parseHumanTimeout(text, time.Duration(math.MaxInt64))
}

func pagesPublish(value string, env map[string]string) (string, error) {
	expanded, err := expandStringBounded(value, env)
	if err != nil {
		return "", fmt.Errorf("pages publish: %w", err)
	}
	for _, root := range []string{workflow.WorkspacePlaceholder, env["CI_PROJECT_DIR"]} {
		if root != "" {
			expanded = strings.TrimPrefix(expanded, strings.TrimSuffix(root, "/")+"/")
		}
	}
	cleaned := path.Clean(strings.TrimSuffix(expanded, "/"))
	if !workflow.ValidPagesPublish(cleaned) {
		return "", fmt.Errorf("pages publish %q must be a relative directory inside the project without wildcards", value)
	}
	return cleaned, nil
}

// pagesPathPrefix sanitizes a prefix like GitLab: lowercase, characters
// other than letters, digits and periods become hyphens, at most 63 bytes,
// without leading or trailing hyphens and periods.
func pagesPathPrefix(value string) string {
	var builder strings.Builder
	for _, char := range strings.ToLower(value) {
		if char >= 'a' && char <= 'z' || char >= '0' && char <= '9' || char == '.' {
			builder.WriteRune(char)
		} else {
			builder.WriteByte('-')
		}
	}
	prefix := builder.String()
	if len(prefix) > workflow.MaxPagesPathPrefix {
		prefix = prefix[:workflow.MaxPagesPathPrefix]
	}
	return strings.Trim(prefix, "-.")
}

// pagesArtifacts adds the publish directory to the job artifacts, as GitLab
// does since 17.10.
func pagesArtifacts(pages *workflow.Pages, artifacts *workflow.ArtifactSpec) (*workflow.ArtifactSpec, error) {
	if pages == nil {
		return artifacts, nil
	}
	if artifacts == nil {
		return &workflow.ArtifactSpec{Paths: []string{pages.Publish}}, nil
	}
	if artifacts.When == artifact.OnFailure {
		return nil, errors.New("pages jobs cannot keep artifacts only on failure")
	}
	if !pages.ArtifactsInclude(artifacts.Paths) {
		if len(artifacts.Paths) >= workflow.MaxPathPatterns {
			return nil, errors.New("pages publish directory exceeds the artifact path limit")
		}
		artifacts.Paths = append(artifacts.Paths, pages.Publish)
	}
	return artifacts, nil
}
