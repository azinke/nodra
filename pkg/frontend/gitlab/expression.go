package gitlab

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// GitLab reads a /pattern/ in the expression text with the first pattern, then
// splits it, or a string holding one, into source and flags with the second.
var (
	expressionRegexToken  = regexp.MustCompile(`^/(?:(?:[^/]|\\/)+[^\\]|[^/\\])/[ismU]*`)
	expressionRegexSyntax = regexp.MustCompile(`(?m)^/(.*)/([ismU]*)$`)
)

func evaluateExpression(expression string, environment map[string]string) (bool, error) {
	tokens, err := tokenizeExpression(expression)
	if err != nil {
		return false, err
	}
	return evaluateExpressionTokens(tokens, environment)
}

func evaluateExpressionTokens(tokens []expressionToken, environment map[string]string) (bool, error) {
	parser := expressionParser{tokens: tokens, environment: environment}
	value, err := parser.parseOr()
	if err != nil {
		return false, err
	}
	if parser.position != len(tokens) {
		return false, fmt.Errorf("unexpected token %q in rules:if", tokens[parser.position].text)
	}
	return expressionPresent(value), nil
}

func validateExpression(expression string) error {
	_, err := evaluateExpression(expression, nil)
	return err
}

type expressionToken struct {
	kind string
	text string
}

func tokenizeExpression(expression string) ([]expressionToken, error) {
	if len(expression) > 4096 {
		return nil, errors.New("rules:if expression exceeds 4096 bytes")
	}
	var tokens []expressionToken
	for i := 0; i < len(expression); {
		if len(tokens) >= 1024 {
			return nil, errors.New("rules:if expression exceeds 1024 tokens")
		}
		if expression[i] == ' ' || expression[i] == '\t' || expression[i] == '\n' {
			i++
			continue
		}
		if strings.HasPrefix(expression[i:], "&&") || strings.HasPrefix(expression[i:], "||") {
			tokens = append(tokens, expressionToken{kind: "operator", text: expression[i : i+2]})
			i += 2
			continue
		}
		if strings.HasPrefix(expression[i:], "==") || strings.HasPrefix(expression[i:], "!=") ||
			strings.HasPrefix(expression[i:], "=~") || strings.HasPrefix(expression[i:], "!~") {
			tokens = append(tokens, expressionToken{kind: "comparison", text: expression[i : i+2]})
			i += 2
			continue
		}
		switch expression[i] {
		case '(', ')', '!':
			tokens = append(tokens, expressionToken{kind: "operator", text: expression[i : i+1]})
			i++
		case '\'', '"':
			quote := expression[i]
			i++
			start := i
			var value strings.Builder
			for i < len(expression) && expression[i] != quote {
				if expression[i] == '\\' && i+1 < len(expression) {
					i++
				}
				value.WriteString(expression[start:i])
				value.WriteByte(expression[i])
				i++
				start = i
			}
			if i == len(expression) {
				return nil, errors.New("unterminated quoted string in rules:if")
			}
			value.WriteString(expression[start:i])
			i++
			tokens = append(tokens, expressionToken{kind: "string", text: value.String()})
		case '/':
			value := expressionRegexToken.FindString(expression[i:])
			if value == "" {
				return nil, errors.New("empty or unterminated regular expression in rules:if")
			}
			i += len(value)
			tokens = append(tokens, expressionToken{kind: "regex", text: value})
		case '$':
			start := i + 1
			i++
			for i < len(expression) && (expression[i] == '_' || expression[i] >= 'A' && expression[i] <= 'Z' ||
				expression[i] >= 'a' && expression[i] <= 'z' || expression[i] >= '0' && expression[i] <= '9') {
				i++
			}
			if i == start {
				return nil, errors.New("invalid variable reference in rules:if")
			}
			tokens = append(tokens, expressionToken{kind: "variable", text: expression[start:i]})
		default:
			start := i
			for i < len(expression) && !strings.ContainsRune(" \t\n()!<>=&|", rune(expression[i])) {
				i++
			}
			if i == start {
				return nil, fmt.Errorf("invalid character %q in rules:if", expression[i])
			}
			tokens = append(tokens, expressionToken{kind: "literal", text: expression[start:i]})
		}
	}
	return tokens, nil
}

// expressionParser evaluates values as GitLab does: nil is null, and the other
// values are string, bool, and *regexp.Regexp.
type expressionParser struct {
	tokens      []expressionToken
	position    int
	environment map[string]string
}

func (parser *expressionParser) parseOr() (any, error) {
	left, err := parser.parseAnd()
	for err == nil && parser.accept("||") {
		var right any
		right, err = parser.parseAnd()
		if !expressionPresent(left) {
			left = right
		}
	}
	return left, err
}

func (parser *expressionParser) parseAnd() (any, error) {
	left, err := parser.parseComparison()
	for err == nil && parser.accept("&&") {
		var right any
		right, err = parser.parseComparison()
		if expressionPresent(left) {
			left = right
		}
	}
	return left, err
}

func (parser *expressionParser) parseComparison() (any, error) {
	left, err := parser.parseUnary()
	for err == nil && parser.position < len(parser.tokens) && parser.tokens[parser.position].kind == "comparison" {
		operator := parser.tokens[parser.position].text
		parser.position++
		right, parseErr := parser.parseUnary()
		if parseErr != nil {
			return nil, parseErr
		}
		var matched bool
		if operator == "==" || operator == "!=" {
			matched = expressionEqual(left, right)
		} else {
			matched, err = expressionMatches(left, right)
		}
		left = matched == (operator[0] == '=')
	}
	return left, err
}

func (parser *expressionParser) parseUnary() (any, error) {
	if parser.accept("!") {
		value, err := parser.parseUnary()
		return !expressionPresent(value), err
	}
	return parser.parseValue()
}

func (parser *expressionParser) parseValue() (any, error) {
	if parser.accept("(") {
		value, err := parser.parseOr()
		if err != nil {
			return nil, err
		}
		if !parser.accept(")") {
			return nil, errors.New("missing closing parenthesis in rules:if")
		}
		return value, nil
	}
	if parser.position >= len(parser.tokens) {
		return nil, errors.New("incomplete rules:if expression")
	}
	token := parser.tokens[parser.position]
	parser.position++
	switch token.kind {
	case "variable":
		if value, ok := parser.environment[token.text]; ok {
			return value, nil
		}
		return nil, nil
	case "regex":
		pattern, err := compileExpressionRegex(token.text)
		if err != nil {
			return nil, fmt.Errorf("invalid rules:if regular expression: %w", err)
		}
		return pattern, nil
	case "string":
		return token.text, nil
	case "literal":
		switch token.text {
		case "null":
			return nil, nil
		case "true", "false":
			return token.text == "true", nil
		}
	}
	return nil, fmt.Errorf("unexpected token %q in rules:if", token.text)
}

func (parser *expressionParser) accept(operator string) bool {
	if parser.position >= len(parser.tokens) || parser.tokens[parser.position] != (expressionToken{kind: "operator", text: operator}) {
		return false
	}
	parser.position++
	return true
}

// compileExpressionRegex compiles a complete /pattern/flags text. The flags have
// their RE2 meaning, as in GitLab.
func compileExpressionRegex(text string) (*regexp.Regexp, error) {
	parts := expressionRegexSyntax.FindStringSubmatch(strings.ReplaceAll(text, `\/`, "/"))
	if parts == nil {
		return nil, errors.New("expected a single-line /pattern/ with optional i, s, m, or U flags")
	}
	pattern, flags := parts[1], parts[2]
	if flags != "" {
		pattern = "(?" + flags + ")" + pattern
	}
	return regexp.Compile(pattern)
}

// expressionPresent reports whether a value is neither null, false, nor blank.
func expressionPresent(value any) bool {
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text) != ""
	}
	return value != nil && value != false
}

func expressionText(value any) string {
	if value == nil {
		return ""
	}
	return fmt.Sprint(value)
}

// expressionEqual compares by type, except that a boolean equals its text.
func expressionEqual(left, right any) bool {
	_, leftRegex := left.(*regexp.Regexp)
	_, rightRegex := right.(*regexp.Regexp)
	if left == nil || right == nil || leftRegex != rightRegex {
		return left == right
	}
	return expressionText(left) == expressionText(right)
}

// expressionMatches uses a string on the right as a regular expression when it
// holds a valid /pattern/, and otherwise searches it for the left text.
func expressionMatches(left, right any) (bool, error) {
	text := expressionText(left)
	switch right := right.(type) {
	case nil:
		return false, nil
	case string:
		pattern, err := compileExpressionRegex(right)
		if err != nil {
			return strings.Contains(right, text), nil
		}
		return pattern.MatchString(text), nil
	case *regexp.Regexp:
		return right.MatchString(text), nil
	default:
		return false, errors.New("rules:if regex comparisons require a /pattern/ or string on the right")
	}
}
