package gitlab

import "testing"

func TestExpressionBareOperands(t *testing.T) {
	tests := []struct {
		name, expression string
		env              map[string]string
		want             bool
	}{
		{"three truthy operands", `$CI_COMMIT_BRANCH && $CI_OPEN_MERGE_REQUESTS && $CI_PIPELINE_SOURCE == "push"`, map[string]string{"CI_COMMIT_BRANCH": "main", "CI_OPEN_MERGE_REQUESTS": "project!1", "CI_PIPELINE_SOURCE": "push"}, true},
		{"undefined middle operand", `$CI_COMMIT_BRANCH && $CI_OPEN_MERGE_REQUESTS && $CI_PIPELINE_SOURCE == "push"`, map[string]string{"CI_COMMIT_BRANCH": "main", "CI_PIPELINE_SOURCE": "push"}, false},
		{"empty operand", `$A && $B`, map[string]string{"A": "", "B": "yes"}, false},
		{"truthy or", `$A || $B`, map[string]string{"A": "yes"}, true},
		{"undefined or", `$A || $B`, map[string]string{"B": "yes"}, true},
		{"parenthesized truthy", `($A) && ($B || $C)`, map[string]string{"A": "yes", "B": "yes"}, true},
		{"parenthesized undefined", `($A) || ($B && $C)`, map[string]string{"B": "yes"}, false},
		{"negated undefined", `!($A)`, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := evaluateExpression(tt.expression, tt.env)
			if err != nil || got != tt.want {
				t.Fatalf("evaluateExpression(%q) = %v, %v; want %v", tt.expression, got, err, tt.want)
			}
		})
	}
}
