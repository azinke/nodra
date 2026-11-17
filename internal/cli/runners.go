package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"gopkg.in/yaml.v3"
)

const maxRunnerConfigBytes = 1 << 20

type runnerConfig struct {
	Runners map[string]runnerProfile `yaml:"runners"`
}

type runnerProfile struct {
	Backend      string         `yaml:"backend"`
	Tags         []string       `yaml:"tags"`
	RunUntagged  bool           `yaml:"run_untagged"`
	Concurrency  int            `yaml:"concurrency"`
	QueueLimit   int            `yaml:"queue_limit"`
	QueueTimeout durationString `yaml:"queue_timeout"`
	Workflows    []string       `yaml:"workflows"`
}

type durationString string

func (value *durationString) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode || node.Tag != "!!str" {
		return errors.New("queue_timeout must be a duration string")
	}
	*value = durationString(node.Value)
	return nil
}

func loadRunners(workspace, file string) (map[string]engine.RunnerProfile, error) {
	if file == "" {
		return nil, nil
	}
	if !filepath.IsAbs(file) {
		file = filepath.Join(workspace, file)
	}
	info, err := os.Stat(file)
	if err != nil {
		return nil, fmt.Errorf("inspect runner configuration: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("runner configuration must be a regular file")
	}
	if info.Size() > maxRunnerConfigBytes {
		return nil, errors.New("runner configuration exceeds 1 MiB")
	}
	input, err := os.Open(file)
	if err != nil {
		return nil, fmt.Errorf("open runner configuration: %w", err)
	}
	defer input.Close()
	data, err := io.ReadAll(io.LimitReader(input, maxRunnerConfigBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read runner configuration: %w", err)
	}
	if len(data) > maxRunnerConfigBytes {
		return nil, errors.New("runner configuration exceeds 1 MiB")
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	var config runnerConfig
	if err := decoder.Decode(&config); err != nil {
		return nil, fmt.Errorf("decode runner configuration: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, errors.New("runner configuration must contain exactly one YAML document")
	}
	if len(config.Runners) == 0 {
		return nil, errors.New("runner configuration must define at least one runner")
	}
	runners := make(map[string]engine.RunnerProfile, len(config.Runners))
	names := make([]string, 0, len(config.Runners))
	for name := range config.Runners {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		profile := config.Runners[name]
		if strings.TrimSpace(name) != name || name == "" || strings.ContainsAny(name, "\r\n\t") {
			return nil, errors.New("runner names must be nonempty and contain no surrounding whitespace or controls")
		}
		if profile.Backend == "" || strings.TrimSpace(profile.Backend) != profile.Backend {
			return nil, fmt.Errorf("runner %q requires a backend", name)
		}
		if profile.Backend != "local" {
			return nil, fmt.Errorf("runner %q backend %q is not configured", name, profile.Backend)
		}
		if profile.Concurrency < 1 || profile.QueueLimit < 0 {
			return nil, fmt.Errorf("runner %q requires positive concurrency and nonnegative queue_limit", name)
		}
		timeout := time.Duration(0)
		if profile.QueueTimeout != "" {
			timeout, err = time.ParseDuration(string(profile.QueueTimeout))
			if err != nil || timeout < 0 {
				return nil, fmt.Errorf("runner %q queue_timeout must be a nonnegative duration string", name)
			}
		}
		if profile.QueueLimit > 0 && timeout == 0 {
			return nil, fmt.Errorf("runner %q requires positive queue_timeout when queue_limit is set", name)
		}
		for _, values := range [][]string{profile.Tags, profile.Workflows} {
			seen := make(map[string]bool, len(values))
			for _, value := range values {
				if value == "" || strings.TrimSpace(value) != value || seen[value] {
					return nil, fmt.Errorf("runner %q tags and workflows must contain unique nonempty values", name)
				}
				seen[value] = true
			}
		}
		runners[name] = engine.RunnerProfile{
			Backend: profile.Backend, Tags: profile.Tags, RunUntagged: profile.RunUntagged,
			Concurrency: profile.Concurrency, QueueLimit: profile.QueueLimit, QueueTimeout: timeout,
			Workflows: profile.Workflows,
		}
	}
	return runners, nil
}
