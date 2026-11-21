package artifact

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Report identifies opaque report files. Format describes coverage encodings;
// contents are never parsed except by the separate dotenv consumer.
type Report struct {
	Type   string   `json:"type"`
	Paths  []string `json:"paths"`
	Format string   `json:"format,omitempty"`
}

// Metadata describes an artifact without imposing GitLab access controls on
// the local content store.
type Metadata struct {
	Name     string   `json:"name,omitempty"`
	ExposeAs string   `json:"expose_as,omitempty"`
	Access   string   `json:"access,omitempty"`
	Public   *bool    `json:"public,omitempty"`
	Reports  []Report `json:"reports,omitempty"`
}

func (m Metadata) Clone() Metadata {
	m.Reports = append([]Report(nil), m.Reports...)
	for i := range m.Reports {
		m.Reports[i].Paths = append([]string(nil), m.Reports[i].Paths...)
	}
	if m.Public != nil {
		value := *m.Public
		m.Public = &value
	}
	return m
}

// Validate checks metadata and report structure, but not report path patterns.
func (m Metadata) Validate() error {
	for _, text := range []string{m.Name, m.ExposeAs, m.Access} {
		if !utf8.ValidString(text) || strings.ContainsRune(text, 0) || len(text) > 4096 {
			return errors.New("artifact metadata must be valid UTF-8, NUL-free and at most 4096 bytes")
		}
	}
	if m.Access != "" && m.Access != "all" && m.Access != "developer" && m.Access != "maintainer" && m.Access != "none" {
		return errors.New("artifact access must be all, developer, maintainer, or none")
	}
	seen := make(map[string]bool, len(m.Reports))
	for _, report := range m.Reports {
		if seen[report.Type] || len(report.Paths) == 0 {
			return errors.New("artifact reports must have unique types and non-empty paths")
		}
		seen[report.Type] = true
		switch report.Type {
		case "coverage_report":
			if report.Format != "cobertura" && report.Format != "jacoco" {
				return errors.New("coverage report requires cobertura or jacoco format")
			}
		case "accessibility", "annotations", "api_fuzzing", "browser_performance", "codequality",
			"container_scanning", "cluster_image_scanning", "coverage_fuzzing", "cyclonedx", "dast", "dependency_scanning",
			"dotenv", "junit", "license_scanning", "load_performance", "metrics", "requirements",
			"requirements_v2", "repository_xray", "performance", "lsif", "sarif", "sast", "secret_detection", "terraform":
			if report.Format != "" {
				return errors.New("only coverage reports accept a format")
			}
		default:
			return fmt.Errorf("unsupported artifact report type %q", report.Type)
		}
	}
	return nil
}

// WithMetadata attaches publication metadata and retention. Nil uses the local
// 24-hour default; an explicit zero means never expire.
func (output Output) WithMetadata(metadata Metadata, expireIn *time.Duration) (Output, error) {
	if err := metadata.Validate(); err != nil {
		return Output{}, err
	}
	output.expireIn = nil
	if expireIn != nil {
		if *expireIn < 0 {
			return Output{}, errors.New("artifact expiration must be non-negative")
		}
		value := *expireIn
		output.expireIn = &value
	}
	output.metadata = metadata.Clone()
	return output, nil
}

// WithReportOnly marks collected files that are not part of the downloadable
// archive. Unmarked files retain legacy downstream restoration behavior.
func (output Output) WithReportOnly(paths []string) (Output, error) {
	selected := make(map[string]bool, len(output.paths))
	for _, name := range output.paths {
		selected[name] = true
	}
	output.reportOnly = make(map[string]bool, len(paths))
	for _, name := range paths {
		if !selected[name] {
			return Output{}, fmt.Errorf("report-only artifact %q was not selected", name)
		}
		output.reportOnly[name] = true
	}
	return output, nil
}
