package gitlab

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/azinke/nodra/pkg/workflow"
)

func lowerCommand(job, defaults map[string]any, environment map[string]string, workspace, shell string) (workflow.Command, error) {
	script, err := stringList(job["script"], "script")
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
	return stringList(value, key)
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func imageName(value any, environment map[string]string) (string, error) {
	if value == nil {
		return "", nil
	}
	switch image := value.(type) {
	case string:
		if strings.TrimSpace(image) == "" {
			return "", errors.New("image name must not be empty")
		}
		return expandString(image, environment), nil
	case map[string]any:
		if len(image) != 1 {
			return "", errors.New("image mappings support only the name field in this milestone")
		}
		name, ok := image["name"].(string)
		if !ok || strings.TrimSpace(name) == "" {
			return "", errors.New("image mapping requires a non-empty name")
		}
		return expandString(name, environment), nil
	default:
		return "", errors.New("image must be a string or {name: IMAGE}")
	}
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
	duration, err := time.ParseDuration(text)
	if err != nil || duration <= 0 {
		return 0, fmt.Errorf("timeout %q must be a positive Go duration", text)
	}
	return duration, nil
}
