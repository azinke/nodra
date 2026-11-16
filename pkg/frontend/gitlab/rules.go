package gitlab

import (
	"errors"
	"fmt"
	"path/filepath"
	"unicode/utf8"
)

var (
	jobRuleKeys      = set("if", "exists", "changes", "when", "allow_failure", "variables")
	workflowRuleKeys = set("if", "exists", "changes", "when", "variables")
)

func validateRuleDefinitions(rules []any, workflowRule bool) error {
	allowed := jobRuleKeys
	if workflowRule {
		allowed = workflowRuleKeys
	}
	for _, raw := range rules {
		rule := configMap(raw)
		if rule == nil {
			return errors.New("each rule must be a mapping")
		}
		for key := range rule {
			if !allowed[key] {
				return fmt.Errorf("rule keyword %q is not supported", key)
			}
		}
		if _, exists := rule["changes"]; exists {
			return errors.New("rules:changes requires Git diff context, which is not yet available")
		}
		if _, err := variables(rule["variables"], ruleScope); err != nil {
			return err
		}
	}
	return nil
}

func jobPolicy(job map[string]any, env map[string]string, workspace string) (string, bool, bool, map[string]variable, error) {
	when := "on_success"
	jobWhen := when
	allowFailure := false
	jobAllowFailureSet := false
	if raw, exists := job["when"]; exists {
		text, ok := raw.(string)
		if !ok {
			return "", false, false, nil, errors.New("when must be a string")
		}
		when = text
		jobWhen = text
	}
	if raw, exists := job["allow_failure"]; exists {
		value, ok := raw.(bool)
		if !ok {
			return "", false, false, nil, errors.New("allow_failure must be a boolean")
		}
		allowFailure = value
		jobAllowFailureSet = true
	}
	if !jobAllowFailureSet {
		allowFailure = jobWhen == "manual"
	}
	rulesValue, hasRules := job["rules"]
	if !hasRules {
		return when, allowFailure, true, nil, nil
	}
	rules, ok := rulesValue.([]any)
	if !ok {
		return "", false, false, nil, errors.New("rules must be a list")
	}
	if err := validateRuleDefinitions(rules, false); err != nil {
		return "", false, false, nil, err
	}
	for _, rawRule := range rules {
		rule := configMap(rawRule)
		matched := true
		if condition, exists := rule["if"]; exists {
			expression, ok := condition.(string)
			if !ok {
				return "", false, false, nil, errors.New("rules:if must be a string")
			}
			var evaluateErr error
			matched, evaluateErr = evaluateExpression(expression, env)
			if evaluateErr != nil {
				return "", false, false, nil, evaluateErr
			}
		}
		if pattern, exists := rule["exists"]; exists {
			existsMatch, err := existsPaths(pattern, workspace)
			if err != nil {
				return "", false, false, nil, err
			}
			matched = matched && existsMatch
		}
		if !matched {
			continue
		}
		ruleWhenSet := false
		if raw, exists := rule["when"]; exists {
			value, ok := raw.(string)
			if !ok {
				return "", false, false, nil, errors.New("rules:when must be a string")
			}
			when = value
			ruleWhenSet = true
		}
		if raw, exists := rule["allow_failure"]; exists {
			value, ok := raw.(bool)
			if !ok {
				return "", false, false, nil, errors.New("rules:allow_failure must be a boolean")
			}
			allowFailure = value
		} else if !jobAllowFailureSet {
			allowFailure = !ruleWhenSet && jobWhen == "manual"
		}
		ruleVariables, err := variables(rule["variables"], ruleScope)
		if err != nil {
			return "", false, false, nil, err
		}
		return when, allowFailure, true, ruleVariables, nil
	}
	return when, allowFailure, false, nil, nil
}

func evaluateRules(rules []any, env map[string]string, workspace string) (bool, map[string]variable, error) {
	if err := validateRuleDefinitions(rules, true); err != nil {
		return false, nil, err
	}
	for _, raw := range rules {
		rule := configMap(raw)
		matched := true
		if raw, exists := rule["if"]; exists {
			expression, ok := raw.(string)
			if !ok {
				return false, nil, errors.New("workflow:rules:if must be a string")
			}
			var err error
			matched, err = evaluateExpression(expression, env)
			if err != nil {
				return false, nil, err
			}
		}
		if raw, exists := rule["exists"]; exists {
			existsMatch, err := existsPaths(raw, workspace)
			if err != nil {
				return false, nil, err
			}
			matched = matched && existsMatch
		}
		if !matched {
			continue
		}
		when := "always"
		if raw, exists := rule["when"]; exists {
			value, ok := raw.(string)
			if !ok || (value != "always" && value != "never") {
				return false, nil, errors.New("workflow:rules:when must be always or never")
			}
			when = value
		}
		if when == "never" {
			return false, nil, nil
		}
		values, err := variables(rule["variables"], ruleScope)
		return true, values, err
	}
	return false, nil, nil
}

func validateWorkflow(value any) error {
	if value == nil {
		return nil
	}
	mapping := configMap(value)
	if mapping == nil {
		return errors.New("workflow must be a mapping")
	}
	for key, raw := range mapping {
		switch key {
		case "name":
			name, ok := raw.(string)
			if !ok || utf8.RuneCountInString(name) > 255 {
				return errors.New("workflow:name must be a string of at most 255 characters")
			}
		case "rules":
			if _, ok := raw.([]any); !ok {
				return errors.New("workflow:rules must be a list")
			}
		default:
			return fmt.Errorf("workflow keyword %q is not supported", key)
		}
	}
	return nil
}

func existsPaths(value any, workspace string) (bool, error) {
	patterns, err := stringList(value, "exists")
	if err != nil {
		return false, err
	}
	for _, pattern := range patterns {
		if filepath.IsAbs(pattern) {
			return false, errors.New("rules:exists paths must be relative to the workspace")
		}
		matches, err := filepath.Glob(filepath.Join(workspace, filepath.FromSlash(pattern)))
		if err != nil {
			return false, fmt.Errorf("invalid rules:exists pattern %q: %w", pattern, err)
		}
		if len(matches) > 0 {
			return true, nil
		}
	}
	return false, nil
}
