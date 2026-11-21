package gitlab

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/pathglob"
	"github.com/azinke/nodra/pkg/workflow"
)

var (
	jobRuleKeys      = set("if", "exists", "changes", "needs", "when", "allow_failure", "variables", "start_in", "interruptible")
	workflowRuleKeys = set("if", "exists", "changes", "when", "variables", "auto_cancel")
)

type jobPolicyResult struct {
	when                  string
	allowFailure          bool
	allowFailureExitCodes []int
	included              bool
	variables             map[string]variable
	needs                 any
	needsSet              bool
	startIn               any
	startInSet            bool
	interruptible         bool
}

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
		if condition, exists := rule["if"]; exists {
			expression, ok := condition.(string)
			if !ok {
				return errors.New("rules:if must be a string")
			}
			if err := validateExpression(expression); err != nil {
				return err
			}
		}
		if rawExists, exists := rule["exists"]; exists {
			if _, err := existencePatterns(rawExists); err != nil {
				return err
			}
		}
		if rawChanges, exists := rule["changes"]; exists {
			if _, _, err := changeDefinition(rawChanges); err != nil {
				return err
			}
		}
		if rawNeeds, exists := rule["needs"]; exists {
			if rawNeeds == nil {
				return errors.New("rules:needs must be a list")
			}
			if _, _, err := needs(rawNeeds); err != nil {
				return fmt.Errorf("rules:needs: %w", err)
			}
		}
		if rawWhen, exists := rule["when"]; exists {
			when, ok := rawWhen.(string)
			if !ok {
				return errors.New("rules:when must be a string")
			}
			valid := set("on_success", "on_failure", "always", "never", "manual", "delayed")
			if workflowRule {
				valid = set("always", "never")
			}
			if !valid[when] {
				return fmt.Errorf("rules:when %q is not supported", when)
			}
		}
		if allowFailure, exists := rule["allow_failure"]; exists {
			if _, ok := allowFailure.(bool); !ok {
				return errors.New("rules:allow_failure must be a boolean")
			}
		}
		if startIn, exists := rule["start_in"]; exists {
			value, ok := startIn.(string)
			if !ok || value == "" {
				return errors.New("rules:start_in must be a non-empty duration string")
			}
			when, ok := rule["when"].(string)
			if !ok || when != "delayed" {
				return errors.New("rules:start_in requires rules:when: delayed in the same rule")
			}
		} else if when, ok := rule["when"].(string); ok && when == "delayed" {
			return errors.New("rules:when: delayed requires rules:start_in in the same rule")
		}
		if rawInterruptible, exists := rule["interruptible"]; exists {
			if _, ok := rawInterruptible.(bool); !ok {
				return errors.New("rules:interruptible must be a boolean")
			}
		}
		if workflowRule {
			if rawAutoCancel, exists := rule["auto_cancel"]; exists {
				if _, err := autoCancelPolicy(rawAutoCancel, false); err != nil {
					return err
				}
			}
		}
		if _, err := variables(rule["variables"], ruleScope); err != nil {
			return err
		}
	}
	return nil
}

func jobPolicy(
	job map[string]any,
	env map[string]string,
	workspace string,
	invocation engine.InvocationContext,
	index func() (*repositoryIndex, error),
	globChecks *pathglob.Budget,
) (jobPolicyResult, error) {
	result := jobPolicyResult{when: "on_success"}
	legacyIncluded, err := legacyPolicy(job, env, invocation, globChecks)
	if err != nil {
		return result, err
	}
	when := "on_success"
	jobWhen := when
	allowFailure := false
	var allowFailureExitCodes []int
	jobAllowFailureSet := false
	if raw, exists := job["when"]; exists {
		text, ok := raw.(string)
		if !ok {
			return result, atKeyword("when", errors.New("when must be a string"))
		}
		when, jobWhen = text, text
	}
	if raw, exists := job["allow_failure"]; exists {
		var err error
		allowFailure, allowFailureExitCodes, err = allowFailurePolicy(raw)
		if err != nil {
			return result, atKeyword("allow_failure", err)
		}
		jobAllowFailureSet = true
	}
	if !jobAllowFailureSet {
		allowFailure = jobWhen == "manual"
	}
	startIn, startInSet := job["start_in"]
	interruptible := false
	if raw, exists := job["interruptible"]; exists {
		value, ok := raw.(bool)
		if !ok {
			return result, atKeyword("interruptible", errors.New("interruptible must be a boolean"))
		}
		interruptible = value
	}
	rulesValue, hasRules := job["rules"]
	if !hasRules {
		result.when = when
		result.allowFailure = allowFailure
		result.allowFailureExitCodes = allowFailureExitCodes
		result.included = legacyIncluded
		result.startIn = startIn
		result.startInSet = startInSet
		result.interruptible = interruptible
		return result, nil
	}
	if startInSet {
		return result, atKeyword("start_in", errors.New("start_in must be defined in a matching rule when a job uses rules"))
	}
	rules, ok := rulesValue.([]any)
	if !ok {
		return result, atKeyword("rules", errors.New("rules must be a list"))
	}
	if err := validateRuleDefinitions(rules, false); err != nil {
		return result, atKeyword("rules", err)
	}
	for i, rawRule := range rules {
		rule := configMap(rawRule)
		matched, err := evaluateRuleConditions(rule, env, workspace, invocation, index, globChecks)
		if err != nil {
			var missing *missingContextError
			if errors.As(err, &missing) {
				err = errors.Join(err, scanRemainingRules(rules[i+1:], env))
			}
			return result, atKeyword("rules", err)
		}
		if !matched {
			continue
		}
		ruleWhenSet := false
		if raw, exists := rule["when"]; exists {
			value, ok := raw.(string)
			if !ok {
				return result, atKeyword("rules", errors.New("rules:when must be a string"))
			}
			when, ruleWhenSet = value, true
		}
		if raw, exists := rule["allow_failure"]; exists {
			allowFailure = raw.(bool)
			allowFailureExitCodes = nil
		} else if !jobAllowFailureSet {
			allowFailure = !ruleWhenSet && jobWhen == "manual"
		}
		ruleVariables, err := variables(rule["variables"], ruleScope)
		if err != nil {
			return result, atKeyword("rules", err)
		}
		ruleNeeds, needsSet := rule["needs"]
		startIn, startInSet := rule["start_in"]
		if raw, exists := rule["interruptible"]; exists {
			interruptible = raw.(bool)
		}
		return jobPolicyResult{
			when: when, allowFailure: allowFailure, allowFailureExitCodes: allowFailureExitCodes,
			included: true, variables: ruleVariables, needs: ruleNeeds, needsSet: needsSet,
			startIn: startIn, startInSet: startInSet, interruptible: interruptible,
		}, nil
	}
	result.when = when
	result.allowFailure = allowFailure
	result.allowFailureExitCodes = allowFailureExitCodes
	result.included = false
	result.interruptible = interruptible
	return result, nil
}

func evaluateRules(
	rules []any,
	env map[string]string,
	workspace string,
	invocation engine.InvocationContext,
	index func() (*repositoryIndex, error),
	globChecks *pathglob.Budget,
) (bool, map[string]variable, *workflow.AutoCancelPolicy, error) {
	if err := validateRuleDefinitions(rules, true); err != nil {
		return false, nil, nil, err
	}
	for i, raw := range rules {
		rule := configMap(raw)
		matched, err := evaluateRuleConditions(rule, env, workspace, invocation, index, globChecks)
		if err != nil {
			var missing *missingContextError
			if errors.As(err, &missing) {
				err = errors.Join(err, scanRemainingRules(rules[i+1:], env))
			}
			return false, nil, nil, err
		}
		if !matched {
			continue
		}
		when := "always"
		if raw, exists := rule["when"]; exists {
			value, ok := raw.(string)
			if !ok || (value != "always" && value != "never") {
				return false, nil, nil, errors.New("workflow:rules:when must be always or never")
			}
			when = value
		}
		if when == "never" {
			return false, nil, nil, nil
		}
		values, err := variables(rule["variables"], ruleScope)
		var autoCancel *workflow.AutoCancelPolicy
		if rawPolicy, exists := rule["auto_cancel"]; exists {
			policy, err := autoCancelPolicy(rawPolicy, false)
			if err != nil {
				return false, nil, nil, err
			}
			autoCancel = &policy
		}
		return true, values, autoCancel, err
	}
	return false, nil, nil, nil
}

func evaluateRuleConditions(
	rule map[string]any,
	env map[string]string,
	_ string,
	invocation engine.InvocationContext,
	index func() (*repositoryIndex, error),
	globChecks *pathglob.Budget,
) (bool, error) {
	if condition, exists := rule["if"]; exists {
		expression := condition.(string)
		if err := requireContextVariables(expression, env); err != nil {
			return false, err
		}
		matched, err := evaluateExpression(expression, env)
		if err != nil || !matched {
			return matched, err
		}
	}
	if condition, exists := rule["exists"]; exists {
		patterns, err := existencePatterns(condition)
		if err != nil {
			return false, err
		}
		repository, err := index()
		if err != nil {
			return false, err
		}
		matched := false
		for _, pattern := range patterns {
			exists, err := repository.exists(pattern, globChecks)
			if err != nil {
				return false, err
			}
			if exists {
				matched = true
				break
			}
		}
		if !matched {
			return false, nil
		}
	}
	if condition, exists := rule["changes"]; exists {
		matched, err := changesMatch(condition, invocation, globChecks)
		if err != nil || !matched {
			return matched, err
		}
	}
	return true, nil
}

func requireContextVariables(expression string, environment map[string]string) error {
	tokens, err := tokenizeExpression(expression)
	if err != nil {
		return err
	}
	missing := make(map[string]bool)
	for _, token := range tokens {
		if token.kind != "variable" || !requiresInvocationContext(token.text) {
			continue
		}
		if _, exists := environment[token.text]; !exists {
			missing[token.text] = true
		}
	}
	if len(missing) != 0 {
		names := make([]string, 0, len(missing))
		for name := range missing {
			names = append(names, name)
		}
		sort.Strings(names)
		return &missingContextError{names: names}
	}
	return nil
}

type missingContextError struct{ names []string }

func (err *missingContextError) Error() string {
	names := make([]string, len(err.names))
	for i, name := range err.names {
		names[i] = "$" + name
	}
	return fmt.Sprintf("rules:if variable %s requires explicit invocation context", strings.Join(names, ", "))
}

// Once a prior rule is unknown, inspect conditions without selecting a rule or
// consulting the repository. A condition known to match ends the reachable list.
func scanRemainingRules(rules []any, env map[string]string) error {
	return scanRulesWithUncertainty(rules, env, nil)
}

func scanRulesWithUncertainty(rules []any, env map[string]string, uncertain map[string]bool) error {
	var found []error
	for _, raw := range rules {
		rule := configMap(raw)
		condition, hasIf := rule["if"]
		if hasIf {
			expression := condition.(string)
			if err := requireContextVariables(expression, env); err != nil {
				found = append(found, err)
				continue
			}
			tokens, err := tokenizeExpression(expression)
			if err != nil {
				found = append(found, err)
				continue
			}
			unknown := false
			for _, token := range tokens {
				if token.kind == "variable" && uncertain[token.text] {
					unknown = true
				}
			}
			if unknown {
				continue
			}
			matched, err := evaluateExpression(expression, env)
			if err != nil {
				found = append(found, err)
				continue
			}
			if !matched {
				continue
			}
		}
		if _, exists := rule["exists"]; exists {
			continue
		}
		if _, exists := rule["changes"]; exists {
			continue
		}
		break
	}
	return errors.Join(found...)
}

func scanJobPolicyVariables(job map[string]any, env map[string]string, uncertain map[string]bool) error {
	only, hasOnly := job["only"]
	except, hasExcept := job["except"]
	if rawRules, hasRules := job["rules"]; hasRules {
		if hasOnly || hasExcept {
			return atKeyword("rules", errors.New("rules cannot be combined with only or except"))
		}
		rules, ok := rawRules.([]any)
		if !ok {
			return atKeyword("rules", errors.New("rules must be a list"))
		}
		if err := validateRuleDefinitions(rules, false); err != nil {
			return atKeyword("rules", err)
		}
		return atKeyword("rules", scanRulesWithUncertainty(rules, env, uncertain))
	}
	var found []error
	for _, entry := range []struct {
		value   any
		name    string
		present bool
	}{{only, "only", hasOnly}, {except, "except", hasExcept}} {
		if !entry.present {
			continue
		}
		definition, err := legacyDefinition(entry.value, entry.name)
		if err != nil {
			found = append(found, err)
			continue
		}
		if raw, ok := definition["variables"]; ok {
			list, _ := stringList(raw, entry.name+":variables")
			for _, expression := range list {
				found = append(found, requireContextVariables(expression, env))
			}
		}
	}
	return errors.Join(found...)
}

func missingNames(err error) []string {
	names := make(map[string]bool)
	var visit func(error)
	visit = func(err error) {
		if err == nil {
			return
		}
		if missing, ok := err.(*missingContextError); ok {
			for _, name := range missing.names {
				names[name] = true
			}
		}
		if many, ok := err.(interface{ Unwrap() []error }); ok {
			for _, child := range many.Unwrap() {
				visit(child)
			}
		} else if one, ok := err.(interface{ Unwrap() error }); ok {
			visit(one.Unwrap())
		}
	}
	visit(err)
	result := make([]string, 0, len(names))
	for name := range names {
		result = append(result, name)
	}
	sort.Strings(result)
	return result
}

func requiresInvocationContext(name string) bool {
	return strings.HasPrefix(name, "CI_COMMIT_") ||
		strings.HasPrefix(name, "CI_PIPELINE_") ||
		strings.HasPrefix(name, "CI_MERGE_REQUEST_") ||
		strings.HasPrefix(name, "CI_PROJECT_") ||
		name == "CI_DEFAULT_BRANCH" || name == "CI_OPEN_MERGE_REQUESTS"
}

func existencePatterns(value any) ([]string, error) {
	if mapping := configMap(value); mapping != nil {
		for key := range mapping {
			if key != "paths" && key != "project" && key != "ref" {
				return nil, fmt.Errorf("rules:exists keyword %q is not supported", key)
			}
			if key == "project" || key == "ref" {
				return nil, fmt.Errorf("rules:exists:%s requires remote repository context, which is not supported", key)
			}
		}
		value = mapping["paths"]
	}
	patterns, err := stringList(value, "exists")
	if err != nil {
		return nil, err
	}
	if len(patterns) == 0 || len(patterns) > 100 {
		return nil, errors.New("rules:exists must contain from 1 to 100 paths")
	}
	for i, pattern := range patterns {
		pattern = filepathToSlash(pattern)
		if _, err := pathglob.Compile(pattern); err != nil {
			return nil, fmt.Errorf("rules:exists: %w", err)
		}
		patterns[i] = pattern
	}
	return patterns, nil
}

func changeDefinition(value any) ([]string, string, error) {
	var compareTo string
	if mapping := configMap(value); mapping != nil {
		for key := range mapping {
			if key != "paths" && key != "compare_to" {
				return nil, "", fmt.Errorf("rules:changes keyword %q is not supported", key)
			}
		}
		if rawCompare, exists := mapping["compare_to"]; exists {
			var ok bool
			compareTo, ok = rawCompare.(string)
			if !ok || compareTo == "" || len(compareTo) > 1024 {
				return nil, "", errors.New("rules:changes:compare_to must be a non-empty string of at most 1024 bytes")
			}
		}
		value = mapping["paths"]
	}
	patterns, err := stringList(value, "changes")
	if err != nil {
		return nil, "", err
	}
	if len(patterns) == 0 || len(patterns) > 100 {
		return nil, "", errors.New("rules:changes must contain from 1 to 100 paths")
	}
	for i, pattern := range patterns {
		pattern = filepathToSlash(pattern)
		if _, err := pathglob.Compile(pattern); err != nil {
			return nil, "", fmt.Errorf("rules:changes: %w", err)
		}
		patterns[i] = pattern
	}
	return patterns, compareTo, nil
}

func changesMatch(value any, invocation engine.InvocationContext, globChecks *pathglob.Budget) (bool, error) {
	patterns, compareTo, err := changeDefinition(value)
	if err != nil {
		return false, err
	}
	paths := invocation.ChangedPaths
	if compareTo != "" {
		var ok bool
		paths, ok = invocation.ChangesByRef[compareTo]
		if !ok || paths == nil {
			return false, fmt.Errorf("rules:changes compare_to %q requires explicit diff context", compareTo)
		}
	} else if paths == nil {
		return false, errors.New("rules:changes requires explicit changed-path context")
	}
	globChecks.ScaleForEntries(len(paths))
	globs := make([]pathglob.Pattern, len(patterns))
	for i, pattern := range patterns {
		globs[i], err = pathglob.Compile(filepathToSlash(pattern))
		if err != nil {
			return false, err
		}
	}
	for _, changed := range paths {
		candidate := filepathToSlash(changed)
		if err := validateChangedPath(changed); err != nil {
			return false, fmt.Errorf("invalid changed path %q: %w", changed, err)
		}
		for _, glob := range globs {
			matched, err := glob.Match(candidate, globChecks)
			if err != nil {
				return false, err
			}
			if matched {
				return true, nil
			}
		}
	}
	return false, nil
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
			if key == "auto_cancel" {
				if _, err := autoCancelPolicy(raw, true); err != nil {
					return err
				}
				continue
			}
			return fmt.Errorf("workflow keyword %q is not supported", key)
		}
	}
	return nil
}

func filepathToSlash(value string) string {
	return filepath.ToSlash(value)
}
