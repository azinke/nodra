// Package pathglob implements bounded, GitLab-compatible matching of relative
// path patterns and secure selection of workspace files.
package pathglob

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
)

const (
	maxGlobAlternatives = 32
	minGlobChecks       = 1_000_000
	maxGlobChecks       = 10_000_000
	globChecksPerEntry  = 100
)

// Budget bounds the number of component comparisons across matches.
// The zero value allows the minimum budget.
type Budget struct {
	count int
	limit int
}

// ScaleForEntries raises the budget for matching against entries candidates.
func (budget *Budget) ScaleForEntries(entries int) {
	limit := entries * globChecksPerEntry
	if limit < minGlobChecks {
		limit = minGlobChecks
	}
	if limit > maxGlobChecks {
		limit = maxGlobChecks
	}
	if limit > budget.limit {
		budget.limit = limit
	}
}

func (budget *Budget) consume() error {
	if budget.limit == 0 {
		budget.limit = minGlobChecks
	}
	budget.count++
	if budget.count > budget.limit {
		return fmt.Errorf("glob matching exceeds %d per-load comparisons", budget.limit)
	}
	return nil
}

// Pattern is a compiled GitLab-compatible path glob supporting *, ?, [...],
// ** and {a,b} alternatives over slash-separated relative paths.
type Pattern struct {
	alternatives [][]globComponent
}

type globComponent struct {
	deep bool
	re   *regexp.Regexp
}

// Validate rejects absolute, escaping and unsupported (extglob) patterns.
func Validate(pattern string) error {
	if pattern == "" || len(pattern) > 4096 || strings.IndexByte(pattern, 0) >= 0 {
		return errors.New("path pattern must be non-empty, contain no NUL, and be at most 4096 bytes")
	}
	if strings.HasPrefix(pattern, "/") || path.IsAbs(pattern) {
		return errors.New("path patterns must be relative to the workspace")
	}
	for _, component := range strings.Split(pattern, "/") {
		if component == ".." {
			return errors.New("path patterns must not escape the workspace")
		}
	}
	if strings.Contains(pattern, "@(") || strings.Contains(pattern, "+(") ||
		strings.Contains(pattern, "?(") || strings.Contains(pattern, "*(") ||
		strings.Contains(pattern, "!(") {
		return errors.New("extglob operators are not supported")
	}
	return nil
}

// Compile validates and compiles a relative path pattern.
func Compile(pattern string) (Pattern, error) {
	if err := Validate(pattern); err != nil {
		return Pattern{}, err
	}
	pattern = strings.TrimSuffix(pattern, "/")
	alternatives, err := expandBraces(pattern, maxGlobAlternatives)
	if err != nil {
		return Pattern{}, err
	}
	compiled := Pattern{alternatives: make([][]globComponent, len(alternatives))}
	for index, alternative := range alternatives {
		components := strings.Split(alternative, "/")
		compiled.alternatives[index] = make([]globComponent, len(components))
		for i, component := range components {
			if component == "**" {
				compiled.alternatives[index][i].deep = true
				continue
			}
			expression, err := globComponentExpression(component)
			if err != nil {
				return Pattern{}, fmt.Errorf("invalid glob component %q: %w", component, err)
			}
			compiled.alternatives[index][i].re = expression
		}
	}
	return compiled, nil
}

// Match reports whether a slash-separated relative candidate matches.
func (glob Pattern) Match(candidate string, checks *Budget) (bool, error) {
	return glob.match(candidate, false, checks)
}

// match reports whether candidate matches. With prefix, it reports whether
// candidate or any path beneath it can match.
func (glob Pattern) match(candidate string, prefix bool, checks *Budget) (bool, error) {
	for _, alternative := range glob.alternatives {
		matched, err := matchPathParts(alternative, strings.Split(candidate, "/"), prefix, checks)
		if err != nil {
			return false, err
		}
		if matched {
			return true, nil
		}
	}
	return false, nil
}

// matchPathParts matches candidate components against pattern. With prefix,
// a candidate that runs out of components first also matches, since deeper
// paths may still complete the pattern.
func matchPathParts(pattern []globComponent, candidate []string, prefix bool, checks *Budget) (bool, error) {
	type state struct{ patternIndex, candidateIndex int }
	memo := make(map[state]bool)
	known := make(map[state]bool)
	var match func(int, int) (bool, error)
	match = func(patternIndex, candidateIndex int) (bool, error) {
		if err := checks.consume(); err != nil {
			return false, err
		}
		current := state{patternIndex, candidateIndex}
		if known[current] {
			return memo[current], nil
		}
		known[current] = true
		if candidateIndex == len(candidate) && prefix {
			memo[current] = true
			return true, nil
		}
		if patternIndex == len(pattern) {
			memo[current] = candidateIndex == len(candidate)
			return memo[current], nil
		}
		if pattern[patternIndex].deep {
			for index := candidateIndex; index <= len(candidate); index++ {
				matched, err := match(patternIndex+1, index)
				if err != nil {
					return false, err
				}
				if matched {
					memo[current] = true
					return true, nil
				}
			}
			return false, nil
		}
		if candidateIndex >= len(candidate) {
			return false, nil
		}
		if pattern[patternIndex].re.MatchString(candidate[candidateIndex]) {
			var err error
			memo[current], err = match(patternIndex+1, candidateIndex+1)
			return memo[current], err
		}
		return false, nil
	}
	return match(0, 0)
}

func globComponentExpression(component string) (*regexp.Regexp, error) {
	if _, err := path.Match(component, ""); err != nil {
		return nil, err
	}
	var expression strings.Builder
	expression.WriteByte('^')
	for i := 0; i < len(component); i++ {
		switch component[i] {
		case '*':
			expression.WriteString(".*")
		case '?':
			expression.WriteByte('.')
		case '[':
			end := strings.IndexByte(component[i+1:], ']')
			if end < 0 {
				return nil, fmt.Errorf("unterminated character class")
			}
			end += i + 1
			class := component[i+1 : end]
			expression.WriteByte('[')
			if strings.HasPrefix(class, "!") {
				expression.WriteByte('^')
				class = class[1:]
			}
			expression.WriteString(class)
			expression.WriteByte(']')
			i = end
		case '\\':
			if i+1 == len(component) {
				return nil, errors.New("trailing escape")
			}
			i++
			expression.WriteString(regexp.QuoteMeta(component[i : i+1]))
		default:
			expression.WriteString(regexp.QuoteMeta(component[i : i+1]))
		}
	}
	expression.WriteByte('$')
	return regexp.Compile(expression.String())
}

func expandBraces(pattern string, maximum int) ([]string, error) {
	start := firstUnescapedBrace(pattern)
	if start < 0 {
		for i := 0; i < len(pattern); i++ {
			if pattern[i] == '\\' {
				i++
				continue
			}
			if pattern[i] == '}' {
				return nil, fmt.Errorf("unmatched brace in glob %q", pattern)
			}
		}
		return []string{pattern}, nil
	}
	end, err := matchingBrace(pattern, start)
	if err != nil {
		return nil, err
	}
	choices := splitBraceChoices(pattern[start+1 : end])
	if len(choices) < 2 {
		return nil, fmt.Errorf("brace glob %q must contain comma-separated alternatives", pattern)
	}
	var result []string
	for _, choice := range choices {
		expanded, err := expandBraces(pattern[:start]+choice+pattern[end+1:], maximum-len(result))
		if err != nil {
			return nil, err
		}
		result = append(result, expanded...)
		if len(result) > maximum {
			return nil, fmt.Errorf("glob %q expands to more than %d alternatives", pattern, maximum)
		}
	}
	return result, nil
}

func firstUnescapedBrace(pattern string) int {
	for i := 0; i < len(pattern); i++ {
		if pattern[i] == '\\' {
			i++
			continue
		}
		if pattern[i] == '{' {
			return i
		}
	}
	return -1
}

func matchingBrace(pattern string, start int) (int, error) {
	depth := 0
	for index := start; index < len(pattern); index++ {
		if pattern[index] == '\\' {
			index++
			continue
		}
		switch pattern[index] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return index, nil
			}
		}
	}
	return 0, fmt.Errorf("unmatched brace in glob %q", pattern)
}

func splitBraceChoices(value string) []string {
	var choices []string
	start, depth := 0, 0
	for index := 0; index < len(value); index++ {
		if value[index] == '\\' {
			index++
			continue
		}
		switch value[index] {
		case '{':
			depth++
		case '}':
			depth--
		case ',':
			if depth == 0 {
				choices = append(choices, value[start:index])
				start = index + 1
			}
		}
	}
	return append(choices, value[start:])
}
