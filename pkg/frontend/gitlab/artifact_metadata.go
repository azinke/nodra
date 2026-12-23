package gitlab

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/workflow"
)

func artifactMetadata(config map[string]any, environment map[string]string) (*workflow.ArtifactSpec, error) {
	_, hasPublic := config["public"]
	_, hasAccess := config["access"]
	if hasPublic && hasAccess {
		return nil, errors.New("artifacts:public and artifacts:access cannot be used together")
	}
	spec := &workflow.ArtifactSpec{}
	for _, field := range []struct {
		key string
		dst *string
	}{{"name", &spec.Name}, {"expose_as", &spec.ExposeAs}, {"access", &spec.Access}} {
		if raw, exists := config[field.key]; exists {
			text, ok := raw.(string)
			if !ok || strings.TrimSpace(text) == "" {
				return nil, fmt.Errorf("artifacts:%s must be a non-empty string", field.key)
			}
			var err error
			if field.key == "name" {
				text, err = expandTransferString(text, environment)
				if err != nil {
					return nil, err
				}
			}
			*field.dst = text
		}
	}
	if raw, exists := config["public"]; exists {
		value, ok := raw.(bool)
		if !ok {
			return nil, errors.New("artifacts:public must be a boolean")
		}
		spec.Public = &value
	}
	if raw, exists := config["expire_in"]; exists {
		text, ok := raw.(string)
		if !ok {
			return nil, errors.New("artifacts:expire_in must be never or a positive duration")
		}
		text, err := expandStringBounded(text, environment)
		if err != nil {
			return nil, err
		}
		var duration time.Duration
		if !strings.EqualFold(strings.TrimSpace(text), "never") {
			var err error
			duration, err = pagesExpiry(text)
			if err != nil || duration <= 0 {
				return nil, errors.New("artifacts:expire_in must be never or a positive duration")
			}
		}
		spec.ExpireIn = &duration
	}
	if raw, exists := config["reports"]; exists {
		reports := configMap(raw)
		if reports == nil {
			return nil, errors.New("artifacts:reports must be a mapping")
		}
		types := make([]string, 0, len(reports))
		for kind := range reports {
			types = append(types, kind)
		}
		sort.Strings(types)
		for _, kind := range types {
			report := artifact.Report{Type: kind}
			raw := reports[kind]
			field := "artifacts:reports:" + kind
			if kind == "coverage_report" {
				value := configMap(raw)
				if value == nil || len(value) != 2 {
					return nil, fmt.Errorf("%s requires coverage_format and path", field)
				}
				format, ok := value["coverage_format"].(string)
				if !ok || format != "cobertura" && format != "jacoco" {
					return nil, fmt.Errorf("%s:coverage_format must be cobertura or jacoco", field)
				}
				report.Format, raw = format, value["path"]
			}
			switch raw.(type) {
			case string:
			case []any:
				if kind == "coverage_report" {
					return nil, fmt.Errorf("%s must be a path string", field)
				}
			default:
				return nil, fmt.Errorf("%s must be a path string or a list of path strings", field)
			}
			paths, err := workspacePatterns(raw, field, environment)
			if err != nil {
				return nil, err
			}
			if len(paths) == 0 {
				return nil, fmt.Errorf("%s requires at least one path", field)
			}
			report.Paths = paths
			if kind == "dotenv" {
				spec.DotenvReports = paths
			} else {
				spec.Reports = append(spec.Reports, report)
			}
		}
	}
	if err := (artifact.Metadata{Name: spec.Name, ExposeAs: spec.ExposeAs, Access: spec.Access, Public: spec.Public, Reports: spec.Reports}).Validate(); err != nil {
		return nil, err
	}
	return spec, nil
}
