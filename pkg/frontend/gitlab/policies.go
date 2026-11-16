package gitlab

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/azinke/nodra/pkg/workflow"
)

func allowFailurePolicy(value any) (bool, []int, error) {
	if enabled, ok := value.(bool); ok {
		return enabled, nil, nil
	}
	mapping := configMap(value)
	if mapping == nil {
		return false, nil, errors.New("allow_failure must be a boolean or {exit_codes: CODE_OR_CODES}")
	}
	for key := range mapping {
		if key != "exit_codes" {
			return false, nil, fmt.Errorf("allow_failure keyword %q is not supported", key)
		}
	}
	rawCodes, exists := mapping["exit_codes"]
	if !exists {
		return false, nil, errors.New("allow_failure mapping requires exit_codes")
	}
	codes, err := integerCodes(rawCodes, "allow_failure:exit_codes")
	if err != nil {
		return false, nil, err
	}
	return false, codes, nil
}

func startInValue(value any, environment map[string]string) (time.Duration, error) {
	text, ok := value.(string)
	if !ok {
		return 0, errors.New("start_in must be a duration string")
	}
	text, err := expandStringBounded(text, environment)
	if err != nil {
		return 0, err
	}
	if seconds, parseErr := strconv.ParseInt(text, 10, 64); parseErr == nil {
		if seconds < 1 || seconds > int64((7*24*time.Hour)/time.Second) {
			return 0, errors.New("start_in must be from 1 second to 1 week")
		}
		return time.Duration(seconds) * time.Second, nil
	}
	delay, err := timeoutValue(text)
	if err != nil {
		return 0, fmt.Errorf("start_in: %w", err)
	}
	if delay < time.Second || delay > 7*24*time.Hour {
		return 0, errors.New("start_in must be from 1 second to 1 week")
	}
	return delay, nil
}

func resourceGroupValue(value any, environment map[string]string) (string, error) {
	name, ok := value.(string)
	if !ok {
		return "", errors.New("resource_group must be a string")
	}
	name, err := expandStringBounded(name, environment)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(name) == "" || len(name) > 255 || strings.IndexByte(name, 0) >= 0 {
		return "", errors.New("resource_group must expand to a non-empty, NUL-free string of at most 255 bytes")
	}
	return name, nil
}

func autoCancelPolicy(value any, defaults bool) (workflow.AutoCancelPolicy, error) {
	mapping := configMap(value)
	if mapping == nil {
		return workflow.AutoCancelPolicy{}, errors.New("auto_cancel must be a mapping")
	}
	policy := workflow.AutoCancelPolicy{}
	if defaults {
		policy.OnNewCommit = workflow.AutoCancelConservative
		policy.OnJobFailure = workflow.AutoCancelOnJobFailureNone
	}
	for key, raw := range mapping {
		text, ok := raw.(string)
		if !ok {
			return workflow.AutoCancelPolicy{}, fmt.Errorf("auto_cancel:%s must be a string", key)
		}
		switch key {
		case "on_new_commit":
			switch text {
			case string(workflow.AutoCancelConservative):
				policy.OnNewCommit = workflow.AutoCancelConservative
			case string(workflow.AutoCancelInterruptible):
				policy.OnNewCommit = workflow.AutoCancelInterruptible
			case string(workflow.AutoCancelNone):
				policy.OnNewCommit = workflow.AutoCancelNone
			default:
				return workflow.AutoCancelPolicy{}, fmt.Errorf("auto_cancel:on_new_commit %q is not supported", text)
			}
		case "on_job_failure":
			switch text {
			case string(workflow.AutoCancelOnJobFailureAll):
				policy.OnJobFailure = workflow.AutoCancelOnJobFailureAll
			case string(workflow.AutoCancelOnJobFailureNone):
				policy.OnJobFailure = workflow.AutoCancelOnJobFailureNone
			default:
				return workflow.AutoCancelPolicy{}, fmt.Errorf("auto_cancel:on_job_failure %q is not supported", text)
			}
		default:
			return workflow.AutoCancelPolicy{}, fmt.Errorf("auto_cancel keyword %q is not supported", key)
		}
	}
	return policy, nil
}
