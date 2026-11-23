package gitlab

import (
	"fmt"
	"maps"
	"slices"

	"github.com/azinke/nodra/pkg/engine"
)

// explanationTrace holds private indexes only while recording an explanation.
type explanationTrace struct {
	engine.JobExplanation
	missing map[string]struct{}
}

func (explanation *explanationTrace) addRule(index int) *engine.RuleExplanation {
	if explanation == nil {
		return nil
	}
	explanation.Rules = append(explanation.Rules, engine.RuleExplanation{Index: index})
	return &explanation.Rules[len(explanation.Rules)-1]
}

func (explanation *explanationTrace) addMissingVariable(name string, env map[string]string) {
	if _, exists := env[name]; exists {
		return
	}
	if explanation.missing == nil {
		explanation.missing = make(map[string]struct{})
	}
	explanation.missing[name] = struct{}{}
}

func (explanation *explanationTrace) report() engine.JobExplanation {
	explanation.MissingVariables = slices.Sorted(maps.Keys(explanation.missing))
	return explanation.JobExplanation
}

func (explanation *explanationTrace) recordVariableOrigins(final map[string]variable, predefined map[string]string, inheritance any,
	defaults, workflowRules, job, matrix, jobRules, supplied map[string]variable,
) {
	inherits := inheritsVariables(inheritance)
	inherited, restricted := inheritedNames(inheritance, "variables")
	names := slices.Sorted(maps.Keys(final))
	explanation.Variables = make([]engine.VariableOrigin, 0, len(names))
	for _, name := range names {
		var origins []string
		_, workflowVariable := workflowRules[name]
		_, defaultVariable := defaults[name]
		_, jobVariable := job[name]
		_, matrixVariable := matrix[name]
		_, ruleVariable := jobRules[name]
		_, pipelineVariable := supplied[name]
		_, predefinedVariable := predefined[name]
		add := func(condition bool, source string) {
			if condition {
				origins = append(origins, source)
			}
		}
		if len(jobRules) == 0 {
			add(matrixVariable, "parallel")
		}
		add(pipelineVariable, "pipeline")
		add(ruleVariable, "rules:variables")
		if len(jobRules) != 0 {
			add(matrixVariable, "parallel")
		}
		add(jobVariable, "job:variables")
		if inherits && (!restricted || inherited[name]) {
			add(workflowVariable, "workflow:rules:variables")
			add(defaultVariable, "variables")
		}
		add(predefinedVariable || len(origins) == 0, "predefined")
		explanation.Variables = append(explanation.Variables, engine.VariableOrigin{Name: name, Sources: origins})
	}
}

func (explanation *explanationTrace) recordJobPolicy(job map[string]any, policy jobPolicyResult, err error) {
	explanation.Included = err == nil && policy.included && policy.when != "never"
	switch {
	case err != nil:
		explanation.Reason = "eligibility evaluation failed; see diagnostics"
	case len(explanation.Rules) > 0 && explanation.Rules[len(explanation.Rules)-1].Matched:
		rule := &explanation.Rules[len(explanation.Rules)-1]
		rule.When = policy.when
		explanation.Reason = fmt.Sprintf("rule %d matched (when: %s)", rule.Index, rule.When)
	case job["rules"] != nil:
		explanation.Reason = "no rule matched"
	case !explanation.Included:
		explanation.Reason = "excluded by when or only/except policy"
	default:
		explanation.Reason = "included by default or only/except policy"
	}
}

func (explanation *explanationTrace) recordImageVariables(value any, env map[string]string, ruleVariables map[string]variable) {
	image, _ := value.(string)
	if mapping := configMap(value); mapping != nil {
		image, _ = mapping["name"].(string)
	}
	// Use the same reference and escape syntax as image expansion.
	_, _ = substituteVariables(image, func(name string) (string, bool, error) {
		if _, definedByRule := ruleVariables[name]; !definedByRule {
			explanation.addMissingVariable(name, env)
		}
		return "", false, nil
	}, false, true)
}
