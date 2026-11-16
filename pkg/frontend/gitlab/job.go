package gitlab

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/azinke/nodra/pkg/workflow"
)

const (
	maxNestedScriptDepth    = 10
	maxNestedScriptItems    = 100_000
	maxTimeoutLength        = 256
	maxTimeoutComponents    = 32
	gitLabHumanTimeoutLimit = 30 * 24 * time.Hour
)

func lowerCommand(job, defaults map[string]any, environment map[string]string, workspace, shell string) (workflow.Command, error) {
	script, err := flattenNestedStringList(job["script"], "script", maxNestedScriptDepth)
	if err != nil {
		return workflow.Command{}, err
	}
	if len(script) == 0 {
		return workflow.Command{}, errors.New("job requires a non-empty script")
	}
	before, err := scriptLines(job, defaults, "before_script")
	if err != nil {
		return workflow.Command{}, err
	}
	after, err := scriptLines(job, defaults, "after_script")
	if err != nil {
		return workflow.Command{}, err
	}
	main := append(before, script...)
	body := strings.Join(main, "\n")
	var args []string
	if len(after) == 0 {
		args = []string{"-e", "-c", body}
	} else {
		shellCommand := shellQuote(shell)
		args = []string{"-c", shellCommand + " -e -c " + shellQuote(body) +
			"; status=$?; " + shellCommand + " -e -c " + shellQuote(strings.Join(after, "\n")) +
			" || :; exit \"$status\""}
	}
	image, err := imageName(job["image"], environment)
	if err != nil {
		return workflow.Command{}, err
	}
	return workflow.Command{
		Path: shell, Args: args, Dir: workspace, Env: environment, Image: image,
	}, nil
}

func scriptLines(job, defaults map[string]any, key string) ([]string, error) {
	value, exists := job[key]
	if !exists {
		value = defaults[key]
	}
	if value == nil {
		return nil, nil
	}
	return flattenNestedStringList(value, key, maxNestedScriptDepth)
}

func flattenNestedStringList(value any, field string, maxDepth int) ([]string, error) {
	if value == nil {
		return nil, nil
	}

	capacity := 0
	switch list := value.(type) {
	case []any:
		capacity = min(len(list), maxNestedScriptItems)
	case []string:
		capacity = min(len(list), maxNestedScriptItems)
	}
	result := make([]string, 0, capacity)
	visited := 0
	var visit func(any, int) error
	visit = func(current any, depth int) error {
		visited++
		if visited > maxNestedScriptItems {
			return fmt.Errorf("%s exceeds the maximum of %d nested values", field, maxNestedScriptItems)
		}

		switch item := current.(type) {
		case string:
			result = append(result, item)
		case []any:
			if depth >= maxDepth {
				return fmt.Errorf("%s arrays must be nested no more than %d levels", field, maxDepth)
			}
			for _, child := range item {
				if err := visit(child, depth+1); err != nil {
					return err
				}
			}
		case []string:
			if depth >= maxDepth {
				return fmt.Errorf("%s arrays must be nested no more than %d levels", field, maxDepth)
			}
			for _, child := range item {
				if err := visit(child, depth+1); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("%s entries must be strings or nested arrays of strings", field)
		}
		return nil
	}

	if err := visit(value, 0); err != nil {
		return nil, err
	}
	return result, nil
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func imageName(value any, environment map[string]string) (string, error) {
	if value == nil {
		return "", nil
	}
	var name string
	switch image := value.(type) {
	case string:
		name = image
	case map[string]any:
		if len(image) != 1 {
			return "", errors.New("image mappings support only the name field in this milestone")
		}
		var ok bool
		name, ok = image["name"].(string)
		if !ok {
			return "", errors.New("image mapping requires a non-empty name")
		}
	default:
		return "", errors.New("image must be a string or {name: IMAGE}")
	}
	if strings.TrimSpace(name) == "" {
		return "", errors.New("image name must not be empty")
	}
	name, err := expandStringBounded(name, environment)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(name) == "" {
		return "", errors.New("expanded image name must not be empty")
	}
	return name, nil
}

func retryCount(value any) (int, error) {
	if value == nil {
		return 0, nil
	}
	if mapping := configMap(value); mapping != nil {
		for key := range mapping {
			if !hasKey(set("max", "when"), key) {
				return 0, fmt.Errorf("retry keyword %q is not supported", key)
			}
		}
		if reasons, exists := mapping["when"]; exists {
			list, err := stringList(reasons, "retry:when")
			if err != nil {
				return 0, err
			}
			for _, reason := range list {
				if reason != "script_failure" {
					return 0, fmt.Errorf("retry:when %q is not supported", reason)
				}
			}
			if len(list) != 1 {
				return 0, errors.New("retry:when must contain only script_failure")
			}
		} else if maximum, _ := mapping["max"].(int); maximum > 0 {
			return 0, errors.New("retry mappings with max > 0 must specify when: script_failure")
		}
		maximum, exists := mapping["max"]
		if !exists {
			maximum = 0
		}
		value = maximum
	}
	count, ok := value.(int)
	if !ok || count < 0 || count > 2 {
		return 0, errors.New("retry must be 0 or a mapping with max from 0 to 2 and when: script_failure")
	}
	if count > 0 {
		return 0, errors.New("retry integer values include runner failures; use {max: N, when: script_failure} for supported retries")
	}
	return count, nil
}

func timeoutValue(value any) (time.Duration, error) {
	if value == nil {
		return 0, nil
	}
	text, ok := value.(string)
	if !ok {
		return 0, errors.New("timeout must be a duration string")
	}
	if duration, err := time.ParseDuration(text); err == nil && duration > 0 {
		return duration, nil
	}
	if len(text) > maxTimeoutLength {
		return 0, fmt.Errorf("human-readable timeout exceeds the maximum length of %d", maxTimeoutLength)
	}

	duration, err := parseHumanTimeout(text)
	if err != nil {
		return 0, fmt.Errorf("timeout %q must be a positive Go or human-readable duration", text)
	}
	return duration, nil
}

func parseHumanTimeout(text string) (time.Duration, error) {
	if hasInvalidDurationHyphen(text) {
		return 0, errors.New("negative duration components are not supported")
	}
	if strings.EqualFold(strings.TrimSpace(text), "a") || strings.EqualFold(strings.TrimSpace(text), "an") {
		return 0, errors.New("duration has no quantity")
	}
	if strings.Contains(text, ":") {
		return parseColonTimeout(text)
	}

	tokens := humanDurationTokens(text)
	if len(tokens) == 0 {
		return 0, errors.New("empty duration")
	}

	total := new(big.Rat)
	components := 0
	for index := 0; index < len(tokens); {
		token := strings.Trim(tokens[index], ",")
		if token == "" || token == "and" || token == "with" || token == "plus" {
			index++
			continue
		}

		amount, unit, hasUnit := "1", token, false
		if _, isUnit := humanDurationUnit(token); isUnit {
			if components != 0 {
				return 0, errors.New("duration unit has no quantity")
			}
			hasUnit = true
			index++
		} else {
			var err error
			amount, unit, hasUnit, err = splitHumanDurationToken(token)
			if err != nil {
				return 0, err
			}
			index++
		}
		if !hasUnit {
			for index < len(tokens) {
				next := strings.Trim(tokens[index], ",")
				if next == "" || next == "and" || next == "with" || next == "plus" {
					index++
					continue
				}
				if _, exists := humanDurationUnit(next); exists {
					unit = next
					hasUnit = true
					index++
				} else if _, _, _, err := splitHumanDurationToken(next); err == nil {
					return 0, errors.New("ambiguous adjacent duration quantities")
				}
				break
			}
		}
		if !hasUnit {
			unit = "seconds"
		}
		unitNanos, exists := humanDurationUnit(unit)
		if !exists {
			return 0, errors.New("unknown duration unit")
		}

		rational, ok := new(big.Rat).SetString(amount)
		if !ok || rational.Sign() < 0 {
			return 0, errors.New("duration component must not be negative")
		}
		rational.Mul(rational, new(big.Rat).SetInt64(unitNanos))
		total.Add(total, rational)
		components++
		if components > maxTimeoutComponents {
			return 0, errors.New("too many duration components")
		}
	}
	if components == 0 {
		return 0, errors.New("duration has no components")
	}

	return finishHumanTimeout(total)
}

func parseColonTimeout(text string) (time.Duration, error) {
	fields := strings.Split(strings.ReplaceAll(text, " ", ""), ":")
	if len(fields) < 2 || len(fields) > 6 {
		return 0, errors.New("invalid colon-formatted duration")
	}

	unitNanos := []int64{
		int64(time.Second),
		int64(time.Minute),
		int64(time.Hour),
		int64(24 * time.Hour),
		int64(30 * 24 * time.Hour),
		int64(31_557_600 * time.Second),
	}
	total := new(big.Rat)
	for index, field := range fields {
		if index != len(fields)-1 && strings.Contains(field, ".") {
			return 0, errors.New("only the final colon-formatted component may be fractional")
		}
		if _, _, _, err := splitHumanDurationToken(field); err != nil {
			return 0, err
		}
		amount, ok := new(big.Rat).SetString(field)
		if !ok || amount.Sign() < 0 {
			return 0, errors.New("invalid colon-formatted component")
		}
		unitIndex := len(fields) - index - 1
		amount.Mul(amount, new(big.Rat).SetInt64(unitNanos[unitIndex]))
		total.Add(total, amount)
	}
	return finishHumanTimeout(total)
}

func finishHumanTimeout(total *big.Rat) (time.Duration, error) {
	limit := new(big.Rat).SetInt64(int64(gitLabHumanTimeoutLimit))
	if total.Cmp(limit) >= 0 {
		return 0, errors.New("duration must be below the GitLab timeout limit")
	}
	nanoseconds := new(big.Int).Quo(total.Num(), total.Denom())
	if !nanoseconds.IsInt64() || nanoseconds.Sign() <= 0 {
		return 0, errors.New("duration is outside the positive time.Duration range")
	}
	return time.Duration(nanoseconds.Int64()), nil
}

func hasInvalidDurationHyphen(text string) bool {
	for index := 0; index < len(text); index++ {
		if text[index] != '-' {
			continue
		}
		if index == 0 || index+1 == len(text) ||
			!isASCIIAlpha(text[index-1]) || !isASCIIAlpha(text[index+1]) {
			return true
		}
	}
	return false
}

func isASCIIAlpha(value byte) bool {
	return value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z'
}

func humanDurationTokens(text string) []string {
	words := strings.Fields(strings.ReplaceAll(strings.ToLower(text), "-", " "))
	tokens := make([]string, 0, len(words))
	for index := 0; index < len(words); {
		word := strings.Trim(words[index], ",")
		if !isHumanNumberWord(word) {
			tokens = appendCompactHumanTokens(tokens, word)
			index++
			continue
		}

		numberWords := []string{word}
		next := index + 1
		for next < len(words) {
			candidate := strings.Trim(words[next], ",")
			if isHumanNumberWord(candidate) {
				numberWords = append(numberWords, candidate)
				next++
				continue
			}
			if candidate == "and" && next+1 < len(words) &&
				isHumanNumberWord(strings.Trim(words[next+1], ",")) {
				numberWords = append(numberWords, candidate)
				next++
				continue
			}
			break
		}
		if number, ok := humanNumber(numberWords); ok {
			tokens = appendCompactHumanTokens(tokens, number)
		} else {
			for _, numberWord := range numberWords {
				tokens = appendCompactHumanTokens(tokens, numberWord)
			}
		}
		index = next
	}
	return tokens
}

func appendCompactHumanTokens(tokens []string, token string) []string {
	parts, ok := splitCompactHumanToken(token)
	if !ok {
		return append(tokens, token)
	}
	return append(tokens, parts...)
}

func splitCompactHumanToken(token string) ([]string, bool) {
	position := 0
	var parts []string
	for position < len(token) {
		start := position
		for position < len(token) && token[position] >= '0' && token[position] <= '9' {
			position++
		}
		if position < len(token) && token[position] == '.' {
			position++
			fractionStart := position
			for position < len(token) && token[position] >= '0' && token[position] <= '9' {
				position++
			}
			if fractionStart == position {
				return nil, false
			}
		}
		if start == position {
			return nil, false
		}
		amount := token[start:position]
		if position == len(token) {
			parts = append(parts, amount)
			break
		}

		unit := longestHumanDurationUnitPrefix(token[position:])
		if unit == "" {
			return nil, false
		}
		position += len(unit)
		parts = append(parts, amount+unit)
		if position < len(token) && token[position] != '.' &&
			(token[position] < '0' || token[position] > '9') {
			return nil, false
		}
	}
	return parts, len(parts) != 0
}

func longestHumanDurationUnitPrefix(text string) string {
	var longest string
	for _, unit := range []string{
		"seconds", "second", "secs", "sec", "s",
		"minutes", "minute", "mins", "min", "m",
		"hours", "hour", "hrs", "hr", "h",
		"days", "day", "dy", "d",
		"weeks", "week", "wks", "wk", "w",
		"months", "month", "mos", "mo",
		"years", "year", "yrs", "yr", "y",
	} {
		if strings.HasPrefix(text, unit) && len(unit) > len(longest) {
			longest = unit
		}
	}
	return longest
}

func isHumanNumberWord(word string) bool {
	switch word {
	case "a", "an", "zero", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine",
		"ten", "eleven", "twelve", "thirteen", "fourteen", "fifteen", "sixteen", "seventeen",
		"eighteen", "nineteen", "ninteen", "twenty", "thirty", "forty", "fourty", "fifty",
		"sixty", "seventy", "eighty", "ninety", "hundred", "thousand", "million", "billion",
		"trillion":
		return true
	default:
		return false
	}
}

func humanNumber(words []string) (string, bool) {
	total := new(big.Int)
	current := new(big.Int)
	sawNumber := false
	for _, word := range words {
		if word == "and" {
			continue
		}
		sawNumber = true
		if small, ok := humanSmallNumber(word); ok {
			current.Add(current, big.NewInt(small))
			continue
		}
		switch word {
		case "hundred":
			if current.Sign() == 0 {
				current.SetInt64(1)
			}
			current.Mul(current, big.NewInt(100))
		case "thousand", "million", "billion", "trillion":
			if current.Sign() == 0 {
				current.SetInt64(1)
			}
			scale := new(big.Int)
			scale.Exp(big.NewInt(1000), big.NewInt(humanMagnitude(word)), nil)
			total.Add(total, new(big.Int).Mul(current, scale))
			current.SetInt64(0)
		default:
			return "", false
		}
	}
	if !sawNumber {
		return "", false
	}
	total.Add(total, current)
	if !total.IsInt64() {
		return "", false
	}
	return total.String(), true
}

func humanSmallNumber(word string) (int64, bool) {
	switch word {
	case "a", "an", "one":
		return 1, true
	case "zero":
		return 0, true
	case "two":
		return 2, true
	case "three":
		return 3, true
	case "four":
		return 4, true
	case "five":
		return 5, true
	case "six":
		return 6, true
	case "seven":
		return 7, true
	case "eight":
		return 8, true
	case "nine":
		return 9, true
	case "ten":
		return 10, true
	case "eleven":
		return 11, true
	case "twelve":
		return 12, true
	case "thirteen":
		return 13, true
	case "fourteen":
		return 14, true
	case "fifteen":
		return 15, true
	case "sixteen":
		return 16, true
	case "seventeen":
		return 17, true
	case "eighteen":
		return 18, true
	case "nineteen", "ninteen":
		return 19, true
	case "twenty":
		return 20, true
	case "thirty":
		return 30, true
	case "forty", "fourty":
		return 40, true
	case "fifty":
		return 50, true
	case "sixty":
		return 60, true
	case "seventy":
		return 70, true
	case "eighty":
		return 80, true
	case "ninety":
		return 90, true
	default:
		return 0, false
	}
}

func humanMagnitude(word string) int64 {
	switch word {
	case "thousand":
		return 1
	case "million":
		return 2
	case "billion":
		return 3
	case "trillion":
		return 4
	default:
		return 0
	}
}

func splitHumanDurationToken(token string) (amount, unit string, hasUnit bool, err error) {
	index := 0
	for index < len(token) && token[index] >= '0' && token[index] <= '9' {
		index++
	}
	if index < len(token) && token[index] == '.' {
		index++
		fractionStart := index
		for index < len(token) && token[index] >= '0' && token[index] <= '9' {
			index++
		}
		if index == 1 || fractionStart == index {
			return "", "", false, errors.New("invalid decimal duration component")
		}
	}
	if index == 0 {
		return "", "", false, errors.New("invalid duration component")
	}
	amount = token[:index]
	if index < len(token) {
		unit = token[index:]
		hasUnit = true
		if _, exists := humanDurationUnit(unit); !exists {
			return "", "", false, errors.New("unknown duration unit")
		}
	}
	return amount, unit, hasUnit, nil
}

func humanDurationUnit(unit string) (int64, bool) {
	switch unit {
	case "s", "sec", "secs", "second", "seconds":
		return int64(time.Second), true
	case "m", "min", "mins", "minute", "minutes":
		return int64(time.Minute), true
	case "h", "hr", "hrs", "hour", "hours":
		return int64(time.Hour), true
	case "d", "dy", "day", "days":
		return int64(24 * time.Hour), true
	case "w", "wk", "wks", "week", "weeks":
		return int64(7 * 24 * time.Hour), true
	case "mo", "mos", "month", "months":
		return int64(30 * 24 * time.Hour), true
	case "y", "yr", "yrs", "year", "years":
		return int64(31_557_600 * time.Second), true
	default:
		return 0, false
	}
}
