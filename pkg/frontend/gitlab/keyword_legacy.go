package gitlab

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/pathglob"
)

func legacyPolicy(job map[string]any, env map[string]string, invocation engine.InvocationContext, checks *pathglob.Budget) (bool, error) {
	only, hasOnly := job["only"]
	except, hasExcept := job["except"]
	if _, hasRules := job["rules"]; hasRules && (hasOnly || hasExcept) {
		return false, errors.New("rules cannot be combined with only or except")
	}
	if !hasOnly && !hasExcept {
		// Preserve the historical local default when no event was supplied.
		// GitLab's implicit only: [branches, tags] excludes MR pipelines.
		return invocation.Event != "merge_request_event" && invocation.Event != "merge_requests" &&
			env["CI_PIPELINE_SOURCE"] != "merge_request_event", nil
	}
	onlyDefinition, exceptDefinition := map[string]any(nil), map[string]any(nil)
	var err error
	if hasOnly {
		onlyDefinition, err = legacyDefinition(only, "only")
		if err != nil {
			return false, err
		}
	}
	if hasExcept {
		exceptDefinition, err = legacyDefinition(except, "except")
		if err != nil {
			return false, err
		}
	}
	included := invocation.Event != "merge_request_event" && invocation.Event != "merge_requests" &&
		env["CI_PIPELINE_SOURCE"] != "merge_request_event"
	excluded := false
	var missingErrors []error
	if hasOnly {
		included, err = legacyMatch(onlyDefinition, env, invocation, checks)
		if err != nil {
			missingErrors = append(missingErrors, fmt.Errorf("only: %w", err))
		}
	}
	if hasExcept {
		excluded, err = legacyMatch(exceptDefinition, env, invocation, checks)
		if err != nil {
			missingErrors = append(missingErrors, fmt.Errorf("except: %w", err))
		}
	}
	if len(missingErrors) > 0 {
		return false, errors.Join(missingErrors...)
	}
	return included && !excluded, nil
}

func legacyDefinition(value any, field string) (map[string]any, error) {
	mapping := configMap(value)
	if mapping == nil {
		mapping = map[string]any{"refs": value}
	}
	if len(mapping) == 0 {
		return nil, fmt.Errorf("%s must not be empty", field)
	}
	for key, raw := range mapping {
		if !set("refs", "variables", "changes")[key] {
			return nil, fmt.Errorf("%s:%s is not supported; eligibility cannot be determined locally", field, key)
		}
		if key == "changes" {
			switch raw.(type) {
			case []any, []string:
			default:
				return nil, fmt.Errorf("%s:changes must be an array of path patterns", field)
			}
			if _, _, err := changeDefinition(raw); err != nil {
				return nil, err
			}
			continue
		}
		list, err := boundedStrings(raw, field+":"+key, maxKeywordItems)
		if err != nil {
			return nil, err
		}
		for _, text := range list {
			if key == "variables" {
				if err := validateExpression(text); err != nil {
					return nil, err
				}
			} else if strings.HasPrefix(text, "/") {
				if _, err := legacyRegex(text); err != nil {
					return nil, err
				}
			} else if strings.Contains(text, "@") || strings.Contains(text, "$") {
				return nil, fmt.Errorf("%s:refs project selectors and variable expansions are not supported", field)
			}
		}
	}
	return mapping, nil
}

func legacyMatch(definition map[string]any, env map[string]string, invocation engine.InvocationContext, checks *pathglob.Budget) (bool, error) {
	result := true
	var missingErrors []error
	for _, key := range []string{"refs", "variables", "changes"} {
		raw, exists := definition[key]
		if !exists {
			continue
		}
		matched := false
		if key == "changes" {
			var err error
			matched, err = changesMatch(raw, invocation, checks)
			if err != nil {
				missingErrors = append(missingErrors, err)
				continue
			}
		} else {
			list, _ := stringList(raw, key)
			for _, text := range list {
				var current bool
				var err error
				if key == "refs" {
					current, err = legacyRefMatch(text, env, invocation)
				} else {
					if err = requireContextVariables(text, env); err == nil {
						current, err = evaluateExpression(text, env)
					}
				}
				if err != nil {
					missingErrors = append(missingErrors, err)
					continue
				}
				matched = matched || current
			}
		}
		result = result && matched
	}
	if len(missingErrors) > 0 {
		return false, errors.Join(missingErrors...)
	}
	return result, nil
}

func legacyRegex(text string) (*regexp.Regexp, error) {
	end := strings.LastIndex(text, "/")
	if end < 2 || (text[end+1:] != "" && text[end+1:] != "i") || len(text) > 1024 {
		return nil, errors.New("only/except regex must be /RE2/ or /RE2/i of at most 1024 bytes")
	}
	expression := text[1:end]
	if text[end+1:] == "i" {
		expression = "(?i)" + expression
	}
	pattern, err := regexp.Compile(expression)
	if err != nil {
		return nil, fmt.Errorf("invalid only/except RE2 regex: %w", err)
	}
	return pattern, nil
}

func legacyRefMatch(selector string, env map[string]string, invocation engine.InvocationContext) (bool, error) {
	event := invocation.Event
	if event == "" {
		event = env["CI_PIPELINE_SOURCE"]
	}
	ref := invocation.Ref
	if ref == "" {
		for _, key := range []string{"CI_COMMIT_REF_NAME", "CI_COMMIT_BRANCH", "CI_COMMIT_TAG"} {
			if env[key] != "" {
				ref = env[key]
				break
			}
		}
	}
	events := map[string]string{
		"merge_requests": "merge_request_event", "pushes": "push", "schedules": "schedule",
		"triggers": "trigger", "web": "web", "api": "api", "external": "external",
		"pipelines": "pipeline", "chat": "chat", "external_pull_requests": "external_pull_request_event",
	}
	if expected, known := events[selector]; known {
		if event == "" {
			return false, fmt.Errorf("ref selector %q requires explicit pipeline event context", selector)
		}
		return event == expected || event == selector, nil
	}
	if selector == "branches" || selector == "tags" {
		branch, branchKnown := env["CI_COMMIT_BRANCH"]
		tag, tagKnown := env["CI_COMMIT_TAG"]
		if strings.HasPrefix(ref, "refs/heads/") {
			branch, branchKnown = strings.TrimPrefix(ref, "refs/heads/"), true
		} else if strings.HasPrefix(ref, "refs/tags/") {
			tag, tagKnown = strings.TrimPrefix(ref, "refs/tags/"), true
		}
		if !branchKnown && !tagKnown {
			return false, fmt.Errorf("ref selector %q requires explicit CI_COMMIT_BRANCH or CI_COMMIT_TAG context", selector)
		}
		if selector == "branches" {
			if !branchKnown && tagKnown && tag == "" && event != "merge_request_event" && event != "merge_requests" {
				branch = ref
			}
			return branch != "" && tag == "", nil
		}
		return tag != "", nil
	}
	if ref == "" {
		return false, fmt.Errorf("ref selector %q requires explicit ref context", selector)
	}
	ref = strings.TrimPrefix(strings.TrimPrefix(ref, "refs/heads/"), "refs/tags/")
	if strings.HasPrefix(selector, "/") {
		pattern, err := legacyRegex(selector)
		if err != nil {
			return false, err
		}
		return pattern.MatchString(ref), nil
	}
	return selector == ref, nil
}
