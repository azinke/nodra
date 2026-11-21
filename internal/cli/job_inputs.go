package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

func parseJobInputs(cmd *cobra.Command) (map[string]map[string]any, error) {
	entries, err := cmd.Flags().GetStringArray("job-input")
	if err != nil {
		return nil, fmt.Errorf("read job-input flags: %w", err)
	}
	result := make(map[string]map[string]any)
	for _, entry := range entries {
		target, value, ok := strings.Cut(entry, "=")
		separator := strings.LastIndexByte(target, '/')
		if !ok || separator < 1 || separator == len(target)-1 {
			return nil, fmt.Errorf("job input %q must be JOB/NAME=YAML_VALUE", entry)
		}
		job, name := target[:separator], target[separator+1:]
		if strings.TrimSpace(job) == "" || strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("job input %q must be JOB/NAME=YAML_VALUE", entry)
		}
		if result[job] == nil {
			result[job] = make(map[string]any)
		}
		if _, exists := result[job][name]; exists {
			return nil, fmt.Errorf("job input %q was provided more than once", target)
		}
		var decoded any
		if err := yaml.Unmarshal([]byte(value), &decoded); err != nil {
			return nil, fmt.Errorf("parse job input %q: %w", target, err)
		}
		result[job][name] = decoded
	}
	return result, nil
}
