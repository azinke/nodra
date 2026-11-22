package gitlab

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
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
	return value, nil
}

func validateExpression(expression string) error {
	tokens, err := tokenizeExpression(expression)
	if err != nil {
		return err
	}
	for _, token := range tokens {
		if token.kind != "regex" {
			continue
		}
		pattern := strings.TrimPrefix(token.text, "(?i)")
		if len(pattern) <= 1 {
			return errors.New("rules:if regular expressions must contain more than one character")
		}
		if _, err := regexp.Compile(token.text); err != nil {
			return fmt.Errorf("invalid rules:if regular expression: %w", err)
		}
	}
	_, err = evaluateExpressionTokens(tokens, nil)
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
		if strings.HasPrefix(expression[i:], "&&") || strings.HasPrefix(expression[i:], "||") ||
			strings.HasPrefix(expression[i:], "==") || strings.HasPrefix(expression[i:], "!=") ||
			strings.HasPrefix(expression[i:], "=~") || strings.HasPrefix(expression[i:], "!~") {
			tokens = append(tokens, expressionToken{kind: "operator", text: expression[i : i+2]})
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
			tokens = append(tokens, expressionToken{kind: "literal", text: value.String()})
		case '/':
			start := i + 1
			i++
			escaped := false
			for i < len(expression) {
				if !escaped && expression[i] == '/' {
					break
				}
				if expression[i] == '\\' && !escaped {
					escaped = true
				} else {
					escaped = false
				}
				i++
			}
			if i == len(expression) {
				return nil, errors.New("unterminated regular expression in rules:if")
			}
			value := expression[start:i]
			i++
			if i < len(expression) && expression[i] == 'i' {
				value = "(?i)" + value
				i++
			}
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

type expressionValue struct {
	text    string
	defined bool
	kind    string
}

type expressionParser struct {
	tokens      []expressionToken
	position    int
	environment map[string]string
}

func (parser *expressionParser) parseOr() (bool, error) {
	left, err := parser.parseAnd()
	for err == nil && parser.accept("||") {
		right, parseErr := parser.parseAnd()
		if parseErr != nil {
			return false, parseErr
		}
		left = left || right
	}
	return left, err
}

func (parser *expressionParser) parseAnd() (bool, error) {
	left, err := parser.parseUnary()
	for err == nil && parser.accept("&&") {
		right, parseErr := parser.parseUnary()
		if parseErr != nil {
			return false, parseErr
		}
		left = left && right
	}
	return left, err
}

func (parser *expressionParser) parseUnary() (bool, error) {
	if parser.accept("!") {
		value, err := parser.parseUnary()
		return !value, err
	}
	return parser.parseComparison()
}

func (parser *expressionParser) parseComparison() (bool, error) {
	left, err := parser.parseValue()
	if err != nil {
		return false, err
	}
	if parser.position == len(parser.tokens) {
		return left.defined && left.text != "" && left.text != "false", nil
	}
	operator := parser.tokens[parser.position].text
	if operator != "==" && operator != "!=" && operator != "=~" && operator != "!~" {
		return left.defined && left.text != "" && left.text != "false", nil
	}
	parser.position++
	right, err := parser.parseValue()
	if err != nil {
		return false, err
	}
	switch operator {
	case "==":
		if right.kind == "null" {
			return !left.defined, nil
		}
		return left.defined && left.text == right.text, nil
	case "!=":
		if right.kind == "null" {
			return left.defined, nil
		}
		return !left.defined || left.text != right.text, nil
	case "=~", "!~":
		if !left.defined {
			return operator == "!~", nil
		}
		pattern := right.text
		if right.kind != "regex" && right.kind != "variable" {
			return false, errors.New("rules:if regex comparisons require a /pattern/ or variable on the right")
		}
		if right.kind == "regex" && len(strings.TrimPrefix(pattern, "(?i)")) <= 1 {
			return false, errors.New("rules:if regular expressions must contain more than one character")
		}
		matched, err := regexp.MatchString(pattern, left.text)
		if err != nil {
			return false, fmt.Errorf("invalid rules:if regular expression: %w", err)
		}
		if operator == "!~" {
			matched = !matched
		}
		return matched, nil
	}
	return false, nil
}

func (parser *expressionParser) parseValue() (expressionValue, error) {
	if parser.position >= len(parser.tokens) {
		return expressionValue{}, errors.New("incomplete rules:if expression")
	}
	token := parser.tokens[parser.position]
	if token.text == "(" {
		parser.position++
		value, err := parser.parseOr()
		if err != nil {
			return expressionValue{}, err
		}
		if !parser.accept(")") {
			return expressionValue{}, errors.New("missing closing parenthesis in rules:if")
		}
		return expressionValue{text: strconv.FormatBool(value), defined: true}, nil
	}
	parser.position++
	switch token.kind {
	case "variable":
		value, ok := parser.environment[token.text]
		return expressionValue{text: value, defined: ok, kind: "variable"}, nil
	case "regex":
		return expressionValue{text: token.text, defined: true, kind: "regex"}, nil
	case "literal":
		if token.text == "null" {
			return expressionValue{kind: "null"}, nil
		}
		return expressionValue{text: token.text, defined: true, kind: "literal"}, nil
	default:
		return expressionValue{}, fmt.Errorf("unexpected token %q in rules:if", token.text)
	}
}

func (parser *expressionParser) accept(text string) bool {
	if parser.position >= len(parser.tokens) || parser.tokens[parser.position].text != text {
		return false
	}
	parser.position++
	return true
}
