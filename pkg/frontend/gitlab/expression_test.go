package gitlab

import (
	"strings"
	"testing"
)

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

func TestExpressionSemantics(t *testing.T) {
	env := map[string]string{
		"FALSE":   "false",
		"TRUE":    "true",
		"NULL":    "null",
		"EMPTY":   "",
		"BLANK":   " \t\n",
		"BRANCH":  "feat/login",
		"LINES":   "first\nsecond",
		"PATTERN": "/^feat.*/",
		"FLAGS":   "/^FEAT/i",
		"PATH":    `/^feat\/login$/`,
		"ANY":     "//",
		"NESTED":  "/feat/login/",
		"INVALID": "/feat(/",
		"NAMES":   "main feat/login",
	}
	tests := []struct {
		expression string
		want       bool
	}{
		{`$FALSE`, true},
		{`!$FALSE`, false},
		{`"false"`, true},
		{`false`, false},
		{`true`, true},
		{`$EMPTY`, false},
		{`$BLANK`, false},
		{`!$BLANK`, true},
		{`$UNSET`, false},
		{`($FALSE)`, true},
		{`($FALSE == "true")`, false},

		{`$FALSE == false`, true},
		{`$TRUE == ($BRANCH == "feat/login")`, true},
		{`$TRUE != ($BRANCH == "main")`, true},
		{`$BRANCH == /feat/`, false},

		{`$UNSET_A == $UNSET_B`, true},
		{`$UNSET_A != $UNSET_B`, false},
		{`null == $UNSET`, true},
		{`null != $UNSET`, false},
		{`$UNSET == null`, true},
		{`$EMPTY == $UNSET`, false},
		{`$EMPTY != $UNSET`, true},
		{`$EMPTY == null`, false},
		{`$EMPTY == ""`, true},
		{`$UNSET == ""`, false},
		{`$NULL == "null"`, true},
		{`$NULL == null`, false},

		{`$BRANCH =~ $PATTERN`, true},
		{`$BRANCH !~ $PATTERN`, false},
		{`"main" =~ $PATTERN`, false},
		{`"main" !~ $PATTERN`, true},
		{`$BRANCH =~ $FLAGS`, true},
		{`$BRANCH =~ $PATH`, true},
		{`$BRANCH =~ $ANY`, true},
		{`$BRANCH =~ $NESTED`, true},
		{`$BRANCH =~ "/^feat/"`, true},
		{`$BRANCH =~ $NAMES`, true},
		{`$BRANCH !~ $NAMES`, false},
		{`$NAMES =~ $BRANCH`, false},
		{`"feat(" =~ $INVALID`, true},
		{`$BRANCH =~ $INVALID`, false},
		{`$BRANCH !~ $INVALID`, true},
		{`$BRANCH =~ $UNSET`, false},
		{`$BRANCH !~ $UNSET`, true},
		{`$BRANCH =~ null`, false},
		{`$UNSET =~ /^$/`, true},
		{`$UNSET !~ /^$/`, false},
		{`$UNSET =~ $NAMES`, true},

		{`$BRANCH =~ /f/`, true},
		{`$BRANCH =~ /x/`, false},
		{`$BRANCH =~ /F/i`, true},
		{`$BRANCH =~ /^feat\/login$/`, true},
		{`$LINES =~ /^second$/`, false},
		{`$LINES =~ /^second$/m`, true},
		{`$LINES =~ /first.second/`, false},
		{`$LINES =~ /first.second/s`, true},
		{`$LINES =~ /FIRST.SECOND/is`, true},
		{`$LINES =~ /^SECOND$/mi`, true},
		{`$BRANCH =~ /^feat.+?$/U`, true},

		{`"(" == "("`, true},
		{`$BRANCH == "("`, false},
		{`"&&" == "||"`, false},
		{`"!" && ")"`, true},
		{`$BRANCH != "=="`, true},

		{`$UNSET && $BRANCH || $BRANCH`, true},
		{`$BRANCH || $BRANCH && $UNSET`, true},
		{`($BRANCH || $BRANCH) && $UNSET`, false},
		{`$BRANCH =~ /feat/ && $BRANCH =~ /login/`, true},
		{`!$UNSET && $BRANCH == "feat/login"`, true},
		{`!($UNSET && $BRANCH)`, true},
		{`!$BRANCH == "main"`, false},
		{`!($BRANCH == "main")`, true},
		{`!!$BRANCH`, true},
		{`$BRANCH == "main" == false`, true},
		{`("main" || "test") == "main"`, true},
		{`"test" == ("main" && ("test"))`, true},
		{`(($UNSET || ($EMPTY == "")) && !($BRANCH =~ /^main/))`, true},
	}
	for _, tt := range tests {
		t.Run(tt.expression, func(t *testing.T) {
			got, err := evaluateExpression(tt.expression, env)
			if err != nil || got != tt.want {
				t.Fatalf("evaluateExpression(%q) = %v, %v; want %v", tt.expression, got, err, tt.want)
			}
		})
	}
}

func TestValidateExpressionErrors(t *testing.T) {
	tests := []struct {
		expression, want string
	}{
		{``, "incomplete rules:if expression"},
		{`$A ==`, "incomplete rules:if expression"},
		{`($A`, "missing closing parenthesis"},
		{`($A ")"`, "missing closing parenthesis"},
		{`$A "=="`, `unexpected token "=="`},
		{`$A == && $B`, `unexpected token "&&"`},
		{`"unterminated`, "unterminated quoted string"},
		{`$A =~ /feat`, "empty or unterminated regular expression"},
		{`$A =~ //`, "empty or unterminated regular expression"},
		{`$A =~ /feat(/`, "invalid rules:if regular expression"},
		{"$A =~ /first\nsecond/", "single-line /pattern/"},
		{`$A =~ /feat/x`, `unexpected token "x"`},
		{`$A && $B =~ /feat(/`, "invalid rules:if regular expression"},
		{`$A =~ ^feat`, "rules:if"},
		{`$A !~ feat`, `unexpected token "feat"`},
		{`$A == (main)`, `unexpected token "main"`},
		{`$A =~ true`, "require a /pattern/ or string"},
		{strings.Repeat("!", 1025), "exceeds 1024 tokens"},
		{strings.Repeat(" ", 4097), "exceeds 4096 bytes"},
	}
	for _, tt := range tests {
		if err := validateExpression(tt.expression); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("validateExpression(%.40q) = %v; want %q", tt.expression, err, tt.want)
		}
	}
}
