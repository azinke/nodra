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

	"github.com/azinke/nodra/pkg/backend/oci"
	"github.com/azinke/nodra/pkg/engine"
	"gopkg.in/yaml.v3"
)

const maxRunnerConfigBytes = 1 << 20

type runnerConfig struct {
	FallbackToAuto bool                     `yaml:"fallback_to_auto" json:",omitempty"`
	Pools          map[string]runnerPool    `yaml:"pools"`
	Runners        map[string]runnerProfile `yaml:"runners"`
}

type runnerPool struct {
	Capacity runnerBudget `yaml:"capacity"`
	Devices  []string     `yaml:"devices"`
}

type runnerBudget struct {
	CPU    cpuQuantity    `yaml:"cpu"`
	Memory memoryQuantity `yaml:"memory"`
}

type runnerResources struct {
	CPU       cpuQuantity    `yaml:"cpu"`
	Memory    memoryQuantity `yaml:"memory"`
	Exclusive []string       `yaml:"exclusive"`
}

type runnerOCI struct {
	Runtime            string         `yaml:"runtime"`
	DefaultImage       string         `yaml:"default_image"`
	Platform           string         `yaml:"platform"`
	Privileged         bool           `yaml:"privileged"`
	PrivilegedServices []string       `yaml:"privileged_services"`
	Mounts             []runnerMount  `yaml:"mounts"`
	Devices            []runnerDevice `yaml:"devices"`
	SecurityOptions    []string       `yaml:"security_opt"`
}

type runnerMount struct {
	Source   string `yaml:"source"`
	Target   string `yaml:"target"`
	ReadOnly *bool  `yaml:"read_only"`
}

type runnerDevice struct {
	Source      string `yaml:"source"`
	Target      string `yaml:"target"`
	Permissions string `yaml:"permissions"`
	resolved    string
	resolveErr  error
	info        os.FileInfo
}

type runnerProfile struct {
	Executor      string           `yaml:"executor"`
	Tags          []string         `yaml:"tags"`
	RunUntagged   bool             `yaml:"run_untagged"`
	Concurrency   int              `yaml:"concurrency"`
	QueueLimit    int              `yaml:"queue_limit"`
	QueueTimeout  durationString   `yaml:"queue_timeout"`
	Workflows     []string         `yaml:"workflows"`
	Pool          string           `yaml:"pool"`
	Resources     *runnerResources `yaml:"resources"`
	Limits        *runnerBudget    `yaml:"limits"`
	ServiceLimits *runnerBudget    `yaml:"service_limits"`
	OCI           *runnerOCI       `yaml:"oci"`
	timeout       time.Duration
}

func (profile runnerProfile) ociOptions() oci.Options {
	options := oci.Options{
		RequireImage:       true,
		Runtime:            profile.OCI.Runtime,
		DefaultImage:       profile.OCI.DefaultImage,
		Platform:           profile.OCI.Platform,
		Privileged:         profile.OCI.Privileged,
		PrivilegedServices: profile.OCI.PrivilegedServices,
		SecurityOptions:    profile.OCI.SecurityOptions,
		Limits:             ociLimits(profile.Limits),
		ServiceLimits:      ociLimits(profile.ServiceLimits),
	}
	for _, mount := range profile.OCI.Mounts {
		readOnly := mount.ReadOnly == nil || *mount.ReadOnly
		options.Mounts = append(options.Mounts, oci.Mount{Source: mount.Source, Target: mount.Target, ReadOnly: readOnly})
	}
	for _, device := range profile.OCI.Devices {
		target, permissions := device.Target, device.Permissions
		if target == "" {
			target = device.Source
		}
		if permissions == "" {
			permissions = "rw"
		}
		options.Devices = append(options.Devices, oci.Device{Source: device.Source, Target: target, Permissions: permissions})
	}
	return options
}

type durationString string

func (value *durationString) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode || node.Tag != "!!str" {
		return errors.New("queue_timeout must be a duration string")
	}
	*value = durationString(node.Value)
	return nil
}

func loadRunners(workspace, file string) (*runnerConfig, error) {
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
	return decodeRunnerConfig(data)
}

func decodeRunnerConfig(data []byte) (*runnerConfig, error) {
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
	for name, pool := range config.Pools {
		if err := validRunnerName(name); err != nil {
			return nil, fmt.Errorf("pool %q: %w", name, err)
		}
		if pool.Capacity.CPU <= 0 || pool.Capacity.Memory <= 0 {
			return nil, fmt.Errorf("pool %q requires positive CPU and memory capacity", name)
		}
		if err := uniqueRunnerValues(pool.Devices); err != nil {
			return nil, fmt.Errorf("pool %q devices: %w", name, err)
		}
	}
	names := make([]string, 0, len(config.Runners))
	for name := range config.Runners {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		var err error
		profile := config.Runners[name]
		if err := validRunnerName(name); err != nil {
			return nil, fmt.Errorf("runner %q: %w", name, err)
		}
		switch profile.Executor {
		case "auto":
			if profile.Pool != "" || profile.Resources != nil || profile.Limits != nil ||
				profile.ServiceLimits != nil || profile.OCI != nil {
				return nil, fmt.Errorf("automatic runner %q cannot configure OCI or resource options", name)
			}
		case "shell":
			if profile.OCI != nil || profile.Limits != nil || profile.ServiceLimits != nil {
				return nil, fmt.Errorf("shell runner %q cannot configure OCI options or limits", name)
			}
		case "oci":
			if profile.OCI == nil {
				profile.OCI = &runnerOCI{}
			}
		default:
			return nil, fmt.Errorf("runner %q executor must be auto, shell, or oci", name)
		}
		if profile.Concurrency < 1 || profile.QueueLimit < 0 {
			return nil, fmt.Errorf("runner %q requires positive concurrency and nonnegative queue_limit", name)
		}
		timeout := time.Duration(0)
		if profile.QueueLimit > 0 {
			timeout = 8 * time.Hour
		}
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
			if err := uniqueRunnerValues(values); err != nil {
				return nil, fmt.Errorf("runner %q tags and workflows: %w", name, err)
			}
		}
		if profile.ServiceLimits != nil && (profile.ServiceLimits.CPU <= 0 || profile.ServiceLimits.Memory <= 0) {
			return nil, fmt.Errorf("runner %q service_limits require positive CPU and memory", name)
		}
		if profile.Limits != nil && profile.Limits.CPU == 0 && profile.Limits.Memory == 0 {
			return nil, fmt.Errorf("runner %q limits must specify CPU or memory", name)
		}
		if profile.Pool == "" {
			if profile.Resources != nil {
				return nil, fmt.Errorf("runner %q resources require a pool", name)
			}
			if profile.OCI != nil && len(profile.OCI.Devices) > 0 {
				return nil, fmt.Errorf("runner %q devices require a shared pool for exclusive allocation", name)
			}
		} else {
			pool, ok := config.Pools[profile.Pool]
			if !ok {
				return nil, fmt.Errorf("runner %q refers to unknown pool %q", name, profile.Pool)
			}
			if profile.Resources == nil || profile.Resources.CPU <= 0 || profile.Resources.Memory <= 0 {
				return nil, fmt.Errorf("runner %q requires positive CPU and memory resources", name)
			}
			if profile.Resources.CPU > pool.Capacity.CPU || profile.Resources.Memory > pool.Capacity.Memory {
				return nil, fmt.Errorf("runner %q resources exceed pool %q capacity", name, profile.Pool)
			}
			if err := uniqueRunnerValues(profile.Resources.Exclusive); err != nil {
				return nil, fmt.Errorf("runner %q exclusive resources: %w", name, err)
			}
			for _, resource := range profile.Resources.Exclusive {
				if !slices.Contains(pool.Devices, resource) {
					return nil, fmt.Errorf("runner %q exclusive resource %q is not declared in pool %q", name, resource, profile.Pool)
				}
			}
			if profile.Executor == "oci" {
				if profile.Limits == nil || profile.Limits.CPU <= 0 || profile.Limits.Memory <= 0 {
					return nil, fmt.Errorf("pooled OCI runner %q requires positive CPU and memory limits", name)
				}
				if profile.Limits.CPU > profile.Resources.CPU || profile.Limits.Memory > profile.Resources.Memory {
					return nil, fmt.Errorf("runner %q limits exceed its reserved resources", name)
				}
			}
		}
		if profile.OCI != nil && profile.RunUntagged {
			elevated := profile.OCI.Privileged || len(profile.OCI.PrivilegedServices) > 0 || len(profile.OCI.Devices) > 0 || len(profile.OCI.SecurityOptions) > 0
			for _, mount := range profile.OCI.Mounts {
				elevated = elevated || (mount.ReadOnly != nil && !*mount.ReadOnly)
			}
			if elevated {
				return nil, fmt.Errorf("runner %q with privileged access, privileged services, devices, security options or writable mounts cannot run untagged jobs", name)
			}
		}
		if profile.OCI != nil {
			if err := oci.ValidateOptions(profile.ociOptions()); err != nil {
				return nil, fmt.Errorf("runner %q: %w", name, err)
			}
		}
		profile.timeout = timeout
		config.Runners[name] = profile
	}
	return &config, nil
}

func validRunnerName(value string) error {
	if value == "" || strings.TrimSpace(value) != value || strings.ContainsAny(value, "\x00\r\n\t") {
		return errors.New("name must be nonempty and contain no surrounding whitespace or controls")
	}
	return nil
}

func uniqueRunnerValues(values []string) error {
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		if err := validRunnerName(value); err != nil || seen[value] {
			return errors.New("values must be unique, nonempty and contain no surrounding whitespace or controls")
		}
		seen[value] = true
	}
	return nil
}

func (config *runnerConfig) profiles() map[string]engine.RunnerProfile {
	if config == nil {
		return nil
	}
	profiles := make(map[string]engine.RunnerProfile, len(config.Runners))
	for name, profile := range config.Runners {
		backend := "local"
		if profile.Executor != "auto" {
			backend = profile.Executor + "/" + name
		}
		profiles[name] = engine.RunnerProfile{
			Backend: backend, Tags: profile.Tags, RunUntagged: profile.RunUntagged,
			Concurrency: profile.Concurrency, QueueLimit: profile.QueueLimit, QueueTimeout: profile.timeout,
			Workflows: profile.Workflows,
		}
	}
	return profiles
}
