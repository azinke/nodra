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

func completeExplanation(explanation *explanationTrace, job map[string]any, env map[string]string, policy jobPolicyResult, err error) {
	explanation.Included = err == nil && policy.included && policy.when != "never"
	switch {
	case err != nil:
		explanation.Reason = "eligibility evaluation failed; see diagnostics"
	case len(explanation.Rules) > 0 && explanation.Rules[len(explanation.Rules)-1].Matched:
		explanation.Reason = fmt.Sprintf("rule %d matched (when: %s)", explanation.Rules[len(explanation.Rules)-1].Index, policy.when)
	case job["rules"] != nil:
		explanation.Reason = "no rule matched"
	case !explanation.Included:
		explanation.Reason = "excluded by when or only/except policy"
	default:
		explanation.Reason = "included by default or only/except policy"
	}
	image, _ := job["image"].(string)
	if mapping := configMap(job["image"]); mapping != nil {
		image, _ = mapping["name"].(string)
	}
	// Use the same reference and escape syntax as image expansion.
	_, _ = substituteVariables(image, func(name string) (string, bool, error) {
		if _, definedByRule := policy.variables[name]; !definedByRule {
			explanation.addMissingVariable(name, env)
		}
		return "", false, nil
	}, false, true)
}
