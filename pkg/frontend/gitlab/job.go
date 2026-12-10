package gitlab

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"time"

	"github.com/azinke/nodra/pkg/workflow"
)

const (
	maxNestedScriptDepth    = 10
	maxNestedScriptItems    = 100_000
	maxScriptPreviewRunes   = 256
	maxTimeoutLength        = 256
	maxTimeoutComponents    = 32
	gitLabHumanTimeoutLimit = 30 * 24 * time.Hour
)

func lowerCommand(job map[string]any, environment map[string]string, shell string) (workflow.Command, error) {
	return lowerCommandWithRelease(job, environment, shell, "")
}

func lowerCommandWithRelease(job map[string]any, environment map[string]string, shell, release string) (workflow.Command, error) {
	script, err := flattenNestedStringList(job["script"], "script", maxNestedScriptDepth)
	if err != nil {
		return workflow.Command{}, atKeyword("script", err)
	}
	if len(script) == 0 {
		return workflow.Command{}, atKeyword("script", errors.New("job requires a non-empty script"))
	}
	before, err := flattenNestedStringList(job["before_script"], "before_script", maxNestedScriptDepth)
	if err != nil {
		return workflow.Command{}, atKeyword("before_script", err)
	}
	after, err := flattenNestedStringList(job["after_script"], "after_script", maxNestedScriptDepth)
	if err != nil {
		return workflow.Command{}, atKeyword("after_script", err)
	}
	main := append(before, script...)
	previews := scriptPreviewLines(main, len(after) > 0 || release != "")
	body, lineStarts, lineEnds := scriptWithPreviews(main, previews)
	var args []string
	if len(after) == 0 && release == "" {
		args = []string{"-e", "-c", body}
	} else {
		shellCommand := `"$0"`
		if shell != "" {
			shellCommand = shellQuote(shell)
		}
		run := shellCommand + " -e -c " + shellQuote(body) + "; status=$?; "
		if release != "" {
			run += "if [ \"$status\" -eq 0 ]; then { " + release + "; }; status=$?; fi; "
		}
		if len(after) > 0 {
			run += "if [ \"$status\" -eq 0 ]; then CI_JOB_STATUS=success; else CI_JOB_STATUS=failed; fi; export CI_JOB_STATUS; " +
				shellCommand + " -e -c " + shellQuote(strings.Join(after, "\n")) + " || :; "
		}
		args = []string{"-c", run + "exit \"$status\""}
	}
	command, err := imageValue(job["image"], environment)
	if err != nil {
		return workflow.Command{}, atKeyword("image", err)
	}
	command = scriptCommand(command, shell, args, environment)
	command.Preview = strings.Join(previews, "\n")
	command.PreviewAtRuntime = true
	command.PreviewLineStarts = lineStarts
	command.PreviewLineEnds = lineEnds
	return command, nil
}

func scriptPreview(commands []string, more bool) string {
	return strings.Join(scriptPreviewLines(commands, more), "\n")
}

func scriptPreviewLines(commands []string, more bool) []string {
	previews := make([]string, 0, len(commands))
	for _, command := range commands {
		preview, _, multiline := strings.Cut(strings.TrimSpace(command), "\n")
		preview = strings.TrimSpace(preview)
		count := 0
		for index := range preview {
			if count == maxScriptPreviewRunes {
				preview = preview[:index] + "..."
				break
			}
			count++
		}
		if multiline {
			preview += " # collapsed multi-line command"
		}
		previews = append(previews, preview)
	}
	if len(previews) == 0 {
		return []string{"(empty script)"}
	}
	if more && !strings.HasSuffix(previews[len(previews)-1], " # collapsed multi-line command") {
		previews[len(previews)-1] += " # collapsed multi-line command"
	}
	return previews
}

func scriptWithPreviews(commands, previews []string) (string, []int, []int) {
	lineStarts := make([]int, len(commands))
	lineEnds := make([]int, len(commands))
	line := 1
	for index, command := range commands {
		lineStarts[index] = line
		lineEnds[index] = line + strings.Count(command, "\n")
		line = lineEnds[index] + 1
	}
	fallback := fmt.Sprintf(`__NODRA_PREVIEW_INDEX=0; while [ "$__NODRA_PREVIEW_INDEX" -lt %d ]; do printf '\036NODRA_TRACE\036i%%s\n' "$__NODRA_PREVIEW_INDEX" >&1; __NODRA_PREVIEW_INDEX=$((__NODRA_PREVIEW_INDEX + 1)); done`, len(previews))
	// Backends may wrap the body (for example in eval), which offsets $LINENO;
	// report lines relative to the body's first line.
	// Bash 4.1+ can allocate a descriptor without clobbering script-owned FDs.
	// Keep markers out of command substitutions, pipelines, and redirected files.
	prefix := `case "${BASH_VERSION:-}" in ''|[123].*|4.0.*) ` + fallback + `; exec 2>&1 ;; *) exec 2>&1; exec {__NODRA_PREVIEW_FD}>&1; __NODRA_PREVIEW_BASE=$LINENO; __NODRA_PREVIEW_TRACE() { if [ -z "${FUNCNAME[1]:-}" ]; then printf '\036NODRA_TRACE\036%s\n' "$(($1 - __NODRA_PREVIEW_BASE + 1))" >&"$__NODRA_PREVIEW_FD"; fi; }; set -T; trap '__NODRA_PREVIEW_TRACE "$LINENO"' DEBUG ;; esac; `
	return prefix + strings.Join(commands, "\n"), lineStarts, lineEnds
}

func scriptCommand(command workflow.Command, shell string, args []string, environment map[string]string) workflow.Command {
	if shell == "" {
		shell = "bash"
		command.UseImageShell = true
	}
	command.Path, command.Args, command.Env = shell, args, environment
	return command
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

func imageValue(value any, environment map[string]string) (workflow.Command, error) {
	if value == nil {
		return workflow.Command{}, nil
	}
	var name string
	var entrypoint []string
	options := workflow.ImageOptions{ShellStdin: true}
	switch image := value.(type) {
	case string:
		name = image
	case map[string]any:
		for key := range image {
			switch key {
			case "name", "entrypoint", "pull_policy", "docker":
			case "kubernetes":
				return workflow.Command{}, errors.New("image:kubernetes requires the Kubernetes executor")
			default:
				return workflow.Command{}, fmt.Errorf("image keyword %q is not supported", key)
			}
		}
		var ok bool
		name, ok = image["name"].(string)
		if !ok {
			return workflow.Command{}, errors.New("image mapping requires a non-empty name")
		}
		if value, exists := image["entrypoint"]; exists {
			switch list := value.(type) {
			case []any:
				entrypoint = make([]string, len(list))
				for i, item := range list {
					text, ok := item.(string)
					if !ok {
						return workflow.Command{}, errors.New("image:entrypoint entries must be strings")
					}
					entrypoint[i] = text
				}
			case []string:
				entrypoint = append([]string(nil), list...)
			default:
				return workflow.Command{}, errors.New("image:entrypoint must be a non-empty array of strings")
			}
			if len(entrypoint) == 0 || entrypoint[0] == "" && len(entrypoint) != 1 {
				return workflow.Command{}, errors.New("image:entrypoint must be non-empty, or [\"\"] to reset the entrypoint")
			}
			for _, arg := range entrypoint {
				if strings.ContainsRune(arg, 0) {
					return workflow.Command{}, errors.New("image:entrypoint entries must not contain NUL bytes")
				}
			}
		}
		if value, exists := image["pull_policy"]; exists {
			var err error
			options.PullPolicy, err = stringList(value, "image:pull_policy")
			if err != nil {
				return workflow.Command{}, err
			}
			if len(options.PullPolicy) == 0 || len(options.PullPolicy) > maxKeywordItems {
				return workflow.Command{}, errors.New("image:pull_policy requires 1 to 100 policies")
			}
			for _, policy := range options.PullPolicy {
				switch policy {
				case "always", "if-not-present", "never":
				default:
					return workflow.Command{}, errors.New("image:pull_policy must be always, if-not-present or never")
				}
			}
		}
		if value, exists := image["docker"]; exists {
			docker := configMap(value)
			if docker == nil {
				return workflow.Command{}, errors.New("image:docker must be a mapping")
			}
			for key, raw := range docker {
				if key != "platform" && key != "user" {
					return workflow.Command{}, fmt.Errorf("image:docker:%s is not supported", key)
				}
				text, ok := raw.(string)
				if !ok {
					return workflow.Command{}, fmt.Errorf("image:docker:%s must be a string", key)
				}
				text, err := expandStringBounded(text, environment)
				if err != nil {
					return workflow.Command{}, fmt.Errorf("expand image:docker:%s: %w", key, err)
				}
				if text == "" || len(text) > 255 || strings.ContainsAny(text, "\x00\r\n\t ") {
					return workflow.Command{}, fmt.Errorf("image:docker:%s must expand to a non-empty string of at most 255 bytes without spaces or controls", key)
				}
				if key == "platform" {
					options.Platform = text
				} else {
					options.User = text
				}
			}
		}
	default:
		return workflow.Command{}, errors.New("image must be a string or a mapping with a name")
	}
	if strings.TrimSpace(name) == "" {
		return workflow.Command{}, errors.New("image name must not be empty")
	}
	name, err := expandStringBounded(name, environment)
	if err != nil {
		return workflow.Command{}, err
	}
	if strings.TrimSpace(name) == "" {
		return workflow.Command{}, errors.New("expanded image name must not be empty")
	}
	return workflow.Command{Image: name, ImageEntrypoint: entrypoint, ImageOptions: &options}, nil
}

func retryPolicy(value any) (int, *workflow.RetryPolicy, []string, error) {
	if value == nil {
		return 0, nil, nil, errors.New("retry must not be null")
	}
	maximum := value
	var reasons []string
	var codes []int
	hasWhen, hasExitCodes := false, false
	if mapping := configMap(value); mapping != nil {
		for key := range mapping {
			if !hasKey(set("max", "when", "exit_codes"), key) {
				return 0, nil, nil, fmt.Errorf("retry keyword %q is not supported", key)
			}
		}
		if rawReasons, exists := mapping["when"]; exists {
			hasWhen = true
			list, err := stringList(rawReasons, "retry:when")
			if err != nil {
				return 0, nil, nil, err
			}
			if len(list) == 0 {
				return 0, nil, nil, errors.New("retry:when must contain at least one failure type")
			}
			for _, reason := range list {
				if strings.TrimSpace(reason) == "" {
					return 0, nil, nil, errors.New("retry:when failure types must not be blank")
				}
			}
			reasons = list
		}
		if rawCodes, exists := mapping["exit_codes"]; exists {
			hasExitCodes = true
			var err error
			codes, err = integerCodes(rawCodes, "retry:exit_codes")
			if err != nil {
				return 0, nil, nil, err
			}
		}
		rawMaximum, exists := mapping["max"]
		if !exists {
			rawMaximum = 0
		}
		maximum = rawMaximum
	}
	count, ok := integerValue(maximum)
	if !ok || count < 0 || count > 2 {
		return 0, nil, nil, errors.New("retry must be an integer or mapping with max from 0 to 2")
	}
	if count == 0 && !hasWhen && !hasExitCodes {
		return 0, nil, nil, nil
	}

	if !hasWhen && !hasExitCodes {
		reasons = []string{"always"}
	}
	policy := &workflow.RetryPolicy{ExitCodes: codes}
	seen := make(map[workflow.FailureKind]bool, len(reasons)+2)
	var ignored []string
	seenIgnored := make(map[string]bool)
	for _, reason := range reasons {
		switch reason {
		case "always":
			for _, kind := range []workflow.FailureKind{workflow.FailureScript, workflow.FailureJobTimeout} {
				if !seen[kind] {
					policy.When = append(policy.When, kind)
					seen[kind] = true
				}
			}
		case "script_failure":
			if !seen[workflow.FailureScript] {
				policy.When = append(policy.When, workflow.FailureScript)
				seen[workflow.FailureScript] = true
			}
		case "job_execution_timeout", "stuck_or_timeout_failure":
			if !seen[workflow.FailureJobTimeout] {
				policy.When = append(policy.When, workflow.FailureJobTimeout)
				seen[workflow.FailureJobTimeout] = true
			}
		case "runner_system_failure":
			if !seen[workflow.FailureRunnerSystem] {
				policy.When = append(policy.When, workflow.FailureRunnerSystem)
				seen[workflow.FailureRunnerSystem] = true
			}
		default:
			if !seenIgnored[reason] {
				ignored = append(ignored, reason)
				seenIgnored[reason] = true
			}
		}
	}
	if count == 0 {
		return 0, nil, ignored, nil
	}
	if len(policy.When) == 0 && len(policy.ExitCodes) == 0 {
		if len(ignored) > 0 {
			return 0, nil, ignored, nil
		}
		return 0, nil, nil, errors.New("retry requires at least one retry selector")
	}
	return count, policy, ignored, nil
}

func integerCodes(value any, field string) ([]int, error) {
	if code, ok := integerValue(value); ok {
		return []int{code}, nil
	}
	var values []any
	switch list := value.(type) {
	case []any:
		values = list
	case []int:
		values = make([]any, len(list))
		for i, code := range list {
			values[i] = code
		}
	default:
		return nil, fmt.Errorf("%s must be an integer or non-empty array of integers", field)
	}
	if len(values) == 0 {
		return nil, fmt.Errorf("%s must contain at least one exit code", field)
	}
	codes := make([]int, 0, len(values))
	seen := make(map[int]bool, len(values))
	for _, value := range values {
		code, ok := integerValue(value)
		if !ok {
			return nil, fmt.Errorf("%s entries must be integers", field)
		}
		if seen[code] {
			return nil, fmt.Errorf("%s entries must be unique", field)
		}
		seen[code] = true
		codes = append(codes, code)
	}
	return codes, nil
}

func integerValue(value any) (int, bool) {
	switch number := value.(type) {
	case int:
		return number, true
	case int8:
		return int(number), true
	case int16:
		return int(number), true
	case int32:
		return int(number), true
	case int64:
		if int64(int(number)) == number {
			return int(number), true
		}
	case uint:
		if uint(int(number)) == number {
			return int(number), true
		}
	case uint8:
		return int(number), true
	case uint16:
		return int(number), true
	case uint32:
		if uint32(int(number)) == number {
			return int(number), true
		}
	case uint64:
		if uint64(int(number)) == number {
			return int(number), true
		}
	case float64:
		if number >= float64(math.MinInt) && number < float64(math.MaxInt) && math.Trunc(number) == number {
			return int(number), true
		}
	}
	return 0, false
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

	duration, err := parseHumanTimeout(text, gitLabHumanTimeoutLimit)
	if err != nil {
		return 0, fmt.Errorf("timeout %q must be a positive Go or human-readable duration", text)
	}
	return duration, nil
}

func parseHumanTimeout(text string, limit time.Duration) (time.Duration, error) {
	if hasInvalidDurationHyphen(text) {
		return 0, errors.New("negative duration components are not supported")
	}
	if strings.EqualFold(strings.TrimSpace(text), "a") || strings.EqualFold(strings.TrimSpace(text), "an") {
		return 0, errors.New("duration has no quantity")
	}
	if strings.Contains(text, ":") {
		return parseColonTimeout(text, limit)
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

	return finishHumanTimeout(total, limit)
}

func parseColonTimeout(text string, limit time.Duration) (time.Duration, error) {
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
	return finishHumanTimeout(total, limit)
}

func finishHumanTimeout(total *big.Rat, limit time.Duration) (time.Duration, error) {
	bound := new(big.Rat).SetInt64(int64(limit))
	if total.Cmp(bound) >= 0 {
		return 0, errors.New("duration must be below the GitLab limit")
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
