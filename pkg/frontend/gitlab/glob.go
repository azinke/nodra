package gitlab

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	maxRepositoryEntries = 100_000
	maxGlobAlternatives  = 32
	minGlobChecks        = 1_000_000
	maxGlobChecks        = 10_000_000
	globChecksPerEntry   = 100
)

type globCheckBudget struct {
	count int
	limit int
}

func (budget *globCheckBudget) scaleForEntries(entries int) {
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

func (budget *globCheckBudget) consume() error {
	budget.count++
	if budget.count > budget.limit {
		return fmt.Errorf("glob matching exceeds %d per-load comparisons", budget.limit)
	}
	return nil
}

type repositoryPath struct {
	name      string
	directory bool
}

type repositoryIndex struct {
	paths   []repositoryPath
	matches map[string]bool
}

type gitLabGlob struct {
	alternatives [][]globComponent
}

type globComponent struct {
	deep bool
	re   *regexp.Regexp
}

func (loader *sourceLoader) repositoryIndex() (*repositoryIndex, error) {
	if loader.index != nil {
		return loader.index, nil
	}
	index := &repositoryIndex{paths: make([]repositoryPath, 0, 256), matches: make(map[string]bool)}
	err := filepath.WalkDir(loader.root, func(pathname string, entry fs.DirEntry, walkErr error) error {
		if err := loader.ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return fmt.Errorf("scan repository path %q: %w", pathname, walkErr)
		}
		if pathname == loader.root {
			return nil
		}
		relative, err := filepath.Rel(loader.root, pathname)
		if err != nil {
			return fmt.Errorf("resolve repository path %q: %w", pathname, err)
		}
		name := filepath.ToSlash(relative)
		if entry.IsDir() && (name == ".git" || strings.HasPrefix(name, ".git/")) {
			return filepath.SkipDir
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		index.paths = append(index.paths, repositoryPath{name: name, directory: entry.IsDir()})
		if len(index.paths) > maxRepositoryEntries {
			return errors.New("repository scan exceeds 100000 paths")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(index.paths, func(i, j int) bool { return index.paths[i].name < index.paths[j].name })
	loader.globChecks.scaleForEntries(len(index.paths))
	loader.index = index
	return index, nil
}

func validateLocalPattern(pattern string) error {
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

func compileGitLabGlob(pattern string) (gitLabGlob, error) {
	if err := validateLocalPattern(pattern); err != nil {
		return gitLabGlob{}, err
	}
	pattern = strings.TrimSuffix(pattern, "/")
	alternatives, err := expandBraces(pattern, maxGlobAlternatives)
	if err != nil {
		return gitLabGlob{}, err
	}
	compiled := gitLabGlob{alternatives: make([][]globComponent, len(alternatives))}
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
				return gitLabGlob{}, fmt.Errorf("invalid glob component %q: %w", component, err)
			}
			compiled.alternatives[index][i].re = expression
		}
	}
	return compiled, nil
}

func (glob gitLabGlob) match(candidate string, checks *globCheckBudget) (bool, error) {
	for _, alternative := range glob.alternatives {
		matched, err := matchPathParts(alternative, strings.Split(candidate, "/"), checks)
		if err != nil {
			return false, err
		}
		if matched {
			return true, nil
		}
	}
	return false, nil
}

func matchPathParts(pattern []globComponent, candidate []string, checks *globCheckBudget) (bool, error) {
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

func (index *repositoryIndex) exists(pattern string, checks *globCheckBudget) (bool, error) {
	if matched, exists := index.matches[pattern]; exists {
		return matched, nil
	}
	glob, err := compileGitLabGlob(pattern)
	if err != nil {
		return false, err
	}
	for _, entry := range index.paths {
		matched, err := glob.match(entry.name, checks)
		if err != nil {
			return false, err
		}
		if matched {
			index.matches[pattern] = true
			return true, nil
		}
	}
	index.matches[pattern] = false
	return false, nil
}
