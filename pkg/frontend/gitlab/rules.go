package gitlab

import (
	"errors"
	"fmt"
	"path/filepath"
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

func flattenRules(rules []any) ([]any, error) {
	result := make([]any, 0, len(rules))
	visited := 0
	var visit func([]any, int) error
	visit = func(list []any, depth int) error {
		if depth > maxNestedScriptDepth {
			return fmt.Errorf("rules arrays must be nested no more than %d levels", maxNestedScriptDepth)
		}
		for _, item := range list {
			visited++
			if visited > maxNestedScriptItems {
				return fmt.Errorf("rules exceeds the maximum of %d nested values", maxNestedScriptItems)
			}
			if nested, ok := item.([]any); ok {
				if err := visit(nested, depth+1); err != nil {
					return err
				}
			} else {
				result = append(result, item)
			}
		}
		return nil
	}
	if err := visit(rules, 1); err != nil {
		return nil, err
	}
	return result, nil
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
			if _, err := existenceRule(rawExists); err != nil {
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
	invocation engine.InvocationContext,
	index ruleTreeIndex,
	globChecks *pathglob.Budget,
	explanation *explanationTrace,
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
	rules, err = flattenRules(rules)
	if err != nil {
		return result, atKeyword("rules", err)
	}
	if err := validateRuleDefinitions(rules, false); err != nil {
		return result, atKeyword("rules", err)
	}
	for ruleIndex, rawRule := range rules {
		rule := configMap(rawRule)
		trace := explanation.addRule(ruleIndex + 1)
		matched, err := evaluateRuleConditions(rule, env, invocation, index, globChecks, explanation, trace)
		if trace != nil {
			trace.Matched = matched && err == nil
		}
		if err != nil {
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
	invocation engine.InvocationContext,
	index ruleTreeIndex,
	globChecks *pathglob.Budget,
	explanation *explanationTrace,
) (bool, map[string]variable, *workflow.AutoCancelPolicy, error) {
	rules, err := flattenRules(rules)
	if err != nil {
		return false, nil, nil, err
	}
	if err := validateRuleDefinitions(rules, true); err != nil {
		return false, nil, nil, err
	}
	for ruleIndex, raw := range rules {
		rule := configMap(raw)
		trace := explanation.addRule(ruleIndex + 1)
		matched, err := evaluateRuleConditions(rule, env, invocation, index, globChecks, explanation, trace)
		if trace != nil {
			trace.Matched = matched && err == nil
		}
		if err != nil {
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
		if trace != nil {
			trace.When = when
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
	invocation engine.InvocationContext,
	index ruleTreeIndex,
	globChecks *pathglob.Budget,
	explanation *explanationTrace,
	trace *engine.RuleExplanation,
) (bool, error) {
	record := func(kind string, matched bool) {
		if trace != nil {
			trace.Conditions = append(trace.Conditions, engine.RuleCondition{Kind: kind, Matched: matched})
		}
	}
	if condition, exists := rule["if"]; exists {
		tokens, err := tokenizeExpression(condition.(string))
		if err != nil {
			record("if", false)
			return false, err
		}
		if explanation != nil {
			for _, token := range tokens {
				if token.kind == "variable" {
					explanation.addMissingVariable(token.text, env)
				}
			}
		}
		matched, err := evaluateExpressionTokens(tokens, env)
		record("if", matched && err == nil)
		if err != nil || !matched {
			return matched, err
		}
	}
	if condition, exists := rule["exists"]; exists {
		rule, err := existenceRule(condition)
		if err != nil {
			return false, err
		}
		var project, ref string
		if rule.project != "" {
			project, err = expandRulePath(rule.project, env)
			if err != nil {
				return false, err
			}
			if !validProjectPath(project) {
				return false, errors.New("rules:exists:project must expand to a full project path")
			}
		}
		if rule.ref != "" {
			ref, err = expandRulePath(rule.ref, env)
			if err != nil {
				return false, err
			}
			if !validProjectRef(ref) {
				return false, errors.New("rules:exists:ref must expand to a valid ref")
			}
		}
		repository, err := index(project, ref)
		if err != nil {
			return false, err
		}
		matched := false
		for _, pattern := range rule.paths {
			pattern, err = expandRulePath(pattern, env)
			if err != nil {
				return false, err
			}
			exists, err := repository.exists(pattern, globChecks)
			if err != nil {
				return false, err
			}
			if exists {
				matched = true
				break
			}
		}
		record("exists", matched)
		if !matched {
			return false, nil
		}
	}
	if condition, exists := rule["changes"]; exists {
		matched, err := changesMatch(condition, invocation, globChecks, env)
		record("changes", matched && err == nil)
		if err != nil || !matched {
			return matched, err
		}
	}
	return true, nil
}

type existsRule struct {
	paths   []string
	project string
	ref     string
}

func existenceRule(value any) (result existsRule, err error) {
	if mapping := configMap(value); mapping != nil {
		for key, field := range mapping {
			switch key {
			case "paths":
			case "project", "ref":
				text, ok := field.(string)
				if !ok || !validProjectRef(text) {
					return result, fmt.Errorf("rules:exists:%s must be a bounded non-empty string", key)
				}
				if key == "project" {
					result.project = text
				} else {
					result.ref = text
				}
			default:
				return result, fmt.Errorf("rules:exists keyword %q is not supported", key)
			}
		}
		if result.ref != "" && result.project == "" {
			return result, errors.New("rules:exists:ref requires rules:exists:project")
		}
		value = mapping["paths"]
	}
	patterns, err := stringList(value, "exists")
	if err != nil {
		return result, err
	}
	if len(patterns) == 0 || len(patterns) > 100 {
		return result, errors.New("rules:exists must contain from 1 to 100 paths")
	}
	for i, pattern := range patterns {
		pattern = filepathToSlash(pattern)
		if _, err := pathglob.Compile(pattern); err != nil {
			return result, fmt.Errorf("rules:exists: %w", err)
		}
		patterns[i] = pattern
	}
	result.paths = patterns
	return result, nil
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

func expandRulePath(value string, env map[string]string) (string, error) {
	return substituteVariables(value, func(name string) (string, bool, error) {
		value, exists := env[name]
		return value, exists, nil
	}, false, false)
}

func changesMatch(value any, invocation engine.InvocationContext, globChecks *pathglob.Budget, env map[string]string) (bool, error) {
	patterns, compareTo, err := changeDefinition(value)
	if err != nil {
		return false, err
	}
	paths := invocation.ChangedPaths
	if compareTo != "" {
		compareTo, err = expandRulePath(compareTo, env)
		if err != nil || compareTo == "" || len(compareTo) > 1024 || strings.ContainsRune(compareTo, 0) {
			return false, errors.New("rules:changes compare_to must expand to a non-empty ref of at most 1024 bytes without NUL")
		}
		paths = invocation.ChangesByRef[compareTo]
	}
	globs := make([]pathglob.Pattern, len(patterns))
	for i, pattern := range patterns {
		pattern, err = expandRulePath(pattern, env)
		if err != nil {
			return false, err
		}
		globs[i], err = pathglob.Compile(filepathToSlash(pattern))
		if err != nil {
			return false, err
		}
	}
	if paths == nil && invocation.ResolveChanges != nil {
		set, err := invocation.ResolveChanges(compareTo)
		if err != nil {
			return false, err
		}
		if set.All {
			return true, nil
		}
		paths = set.Paths
	}
	if paths == nil {
		if compareTo != "" {
			return false, fmt.Errorf("rules:changes compare_to %q requires explicit diff context", compareTo)
		}
		return false, errors.New("rules:changes requires explicit changed-path context")
	}
	globChecks.ScaleForEntries(len(paths))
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
