package gitlab

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/azinke/nodra/pkg/pathglob"
)

func (loader *sourceLoader) localIncludes(value any) ([]string, map[string]any, bool, error) {
	local := ""
	var childInputs map[string]any
	var rules any
	hasRules := false
	switch include := value.(type) {
	case string:
		local = include
	case map[string]any:
		var ok bool
		local, ok = include["local"].(string)
		if !ok {
			return nil, nil, false, errors.New("only include:local is supported; remote, project, template, and component includes are not available")
		}
		for key := range include {
			if key != "local" && key != "rules" && key != "inputs" {
				return nil, nil, false, fmt.Errorf("include keyword %q is not supported", key)
			}
		}
		if rawInputs, exists := include["inputs"]; exists {
			childInputs = configMap(rawInputs)
			if childInputs == nil {
				return nil, nil, false, errors.New("include:inputs must be a mapping")
			}
		}
		rules, hasRules = include["rules"]
	default:
		return nil, nil, false, errors.New("include entries must be local path strings or {local: PATH}")
	}
	if strings.Contains(local, "://") {
		return nil, nil, false, errors.New("remote includes are not supported in this milestone")
	}
	local = filepath.ToSlash(filepath.FromSlash(local))
	if err := pathglob.Validate(local); err != nil {
		return nil, nil, false, err
	}
	if _, err := pathglob.Compile(local); err != nil {
		return nil, nil, false, fmt.Errorf("invalid include:local pattern %q: %w", local, err)
	}
	if hasRules {
		matched, err := loader.evaluateIncludeRules(rules)
		if err != nil {
			return nil, nil, false, err
		}
		if !matched {
			return nil, nil, false, nil
		}
	}
	matches, inputs, err := loader.includeMatches(local, childInputs)
	return matches, inputs, true, err
}

func (loader *sourceLoader) includeMatches(local string, childInputs map[string]any) ([]string, map[string]any, error) {
	if strings.Contains(local, "://") {
		return nil, nil, errors.New("remote includes are not supported in this milestone")
	}
	local = filepath.ToSlash(filepath.FromSlash(local))
	if err := pathglob.Validate(local); err != nil {
		return nil, nil, err
	}
	var matches []string
	if !strings.ContainsAny(local, "*?[{") {
		candidate := filepath.Join(loader.root, filepath.FromSlash(local))
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, nil, fmt.Errorf("include:local %q matched no files", local)
			}
			return nil, nil, fmt.Errorf("inspect include:local %q: %w", local, err)
		}
		if !within(loader.root, resolved) {
			return nil, nil, fmt.Errorf("include:local %q escapes the workspace", local)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, nil, fmt.Errorf("inspect include:local %q: %w", local, err)
		}
		if !info.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("include:local %q must resolve to a regular file", local)
		}
		matches = append(matches, resolved)
	} else {
		index, err := loader.repositoryIndex()
		if err != nil {
			return nil, nil, err
		}
		glob, err := pathglob.Compile(local)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid include:local pattern %q: %w", local, err)
		}
		for _, entry := range index.paths {
			if entry.directory {
				continue
			}
			matched, err := glob.Match(entry.name, &loader.globChecks)
			if err != nil {
				return nil, nil, fmt.Errorf("invalid include:local pattern %q: %w", local, err)
			}
			if matched {
				matches = append(matches, filepath.Join(loader.root, filepath.FromSlash(entry.name)))
			}
		}
	}
	if len(matches) == 0 {
		return nil, nil, fmt.Errorf("include:local %q matched no files", local)
	}
	for i, match := range matches {
		resolved, err := filepath.EvalSymlinks(match)
		if err != nil {
			return nil, nil, fmt.Errorf("resolve include:local %q: %w", local, err)
		}
		if !within(loader.root, resolved) {
			return nil, nil, fmt.Errorf("include:local %q escapes the workspace", local)
		}
		matches[i] = resolved
	}
	sort.Strings(matches)
	return matches, childInputs, nil
}

func includeList(value any) ([]any, error) {
	if value == nil {
		return nil, nil
	}
	switch include := value.(type) {
	case string, map[string]any:
		return []any{include}, nil
	case []any:
		return include, nil
	default:
		return nil, errors.New("include must be a path, mapping, or list")
	}
}

func (loader *sourceLoader) evaluateIncludeRules(value any) (bool, error) {
	rules, ok := value.([]any)
	if !ok || len(rules) == 0 {
		return false, errors.New("include:rules must be a non-empty list")
	}
	for _, raw := range rules {
		if err := validateIncludeRule(raw); err != nil {
			return false, err
		}
	}
	for _, raw := range rules {
		rule := configMap(raw)
		matched, err := evaluateRuleConditions(
			rule, loader.variables, loader.root, loader.invocation, loader.repositoryIndex, &loader.globChecks,
		)
		if err != nil {
			return false, err
		}
		if !matched {
			continue
		}
		if rule["when"] == "never" {
			return false, nil
		}
		return true, nil
	}
	return false, nil
}

func validateIncludeRule(raw any) error {
	rule := configMap(raw)
	if rule == nil {
		return errors.New("each include rule must be a mapping")
	}
	for key := range rule {
		if key != "if" && key != "exists" && key != "changes" && key != "when" {
			return fmt.Errorf("include rule keyword %q is not supported", key)
		}
	}
	if rawCondition, exists := rule["if"]; exists {
		condition, ok := rawCondition.(string)
		if !ok {
			return errors.New("include rule if must be a string")
		}
		if err := validateExpression(condition); err != nil {
			return err
		}
	}
	if condition, exists := rule["exists"]; exists {
		if _, err := existencePatterns(condition); err != nil {
			return err
		}
	}
	if condition, exists := rule["changes"]; exists {
		if _, _, err := changeDefinition(condition); err != nil {
			return err
		}
	}
	if when, exists := rule["when"]; exists {
		value, ok := when.(string)
		if !ok || (value != "always" && value != "never") {
			return errors.New("include rule when must be always or never")
		}
	}
	return nil
}
