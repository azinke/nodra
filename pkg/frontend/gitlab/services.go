package gitlab

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/azinke/nodra/pkg/workflow"
)

const (
	serviceDomainLabel = `[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?`
	serviceDomain      = serviceDomainLabel + `(?:\.` + serviceDomainLabel + `)*`
	servicePathPart    = `[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*`
)

var serviceImagePattern = regexp.MustCompile(`^((?:` + serviceDomain + `(?::[0-9]+)?/)?` +
	servicePathPart + `(?:/` + servicePathPart + `)*)(?::[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?` +
	`(?:@sha256:[A-Fa-f0-9]{64})?$`)

type serviceDefinition struct {
	name                            string
	alias                           string
	variables                       map[string]string
	command, entrypoint, pullPolicy []string
	ports                           []int
	platform, user                  string
}

func parseServices(value any) ([]serviceDefinition, error) {
	if value == nil {
		return nil, nil
	}
	var entries []any
	switch list := value.(type) {
	case []any:
		entries = list
	case []string:
		entries = make([]any, len(list))
		for i, entry := range list {
			entries[i] = entry
		}
	default:
		return nil, errors.New("services must be a list")
	}
	if len(entries) > maxKeywordItems {
		return nil, fmt.Errorf("services must contain at most %d entries", maxKeywordItems)
	}
	var result []serviceDefinition
	for index, value := range entries {
		if value == nil {
			continue
		}
		var service serviceDefinition
		switch entry := value.(type) {
		case string:
			service.name = entry
		case map[string]any:
			keys := make([]string, 0, len(entry))
			for key := range entry {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				if key == "kubernetes" {
					return nil, errors.New("services:kubernetes requires the unavailable Kubernetes executor; OCI cannot apply Kubernetes options")
				}
				if key != "name" && key != "alias" && key != "variables" && key != "command" && key != "entrypoint" && key != "pull_policy" && key != "ports" && key != "docker" {
					return nil, fmt.Errorf("services:%s is not supported", key)
				}
			}
			var ok bool
			service.name, ok = entry["name"].(string)
			if !ok {
				return nil, fmt.Errorf("services entry %d requires a string name", index+1)
			}
			if raw, exists := entry["alias"]; exists && raw != nil {
				service.alias, ok = raw.(string)
				if !ok {
					return nil, fmt.Errorf("services entry %d alias must be a string", index+1)
				}
				if strings.ContainsRune(service.alias, 0) {
					return nil, fmt.Errorf("services entry %d alias must not contain NUL bytes", index+1)
				}
			}
			var err error
			service.command, err = serviceStringList(entry["command"], "command", false)
			if err != nil {
				return nil, err
			}
			service.entrypoint, err = serviceStringList(entry["entrypoint"], "entrypoint", false)
			if err != nil {
				return nil, err
			}
			service.pullPolicy, err = serviceStringList(entry["pull_policy"], "pull_policy", true)
			if err != nil {
				return nil, err
			}
			for _, policy := range service.pullPolicy {
				if policy != "always" && policy != "if-not-present" && policy != "never" {
					return nil, errors.New("services:pull_policy must be always, if-not-present or never")
				}
			}
			service.ports, err = servicePorts(entry["ports"])
			if err != nil {
				return nil, err
			}
			if raw := entry["docker"]; raw != nil {
				options, ok := raw.(map[string]any)
				if !ok {
					return nil, errors.New("services:docker must be a mapping")
				}
				for key, raw := range options {
					if key != "platform" && key != "user" {
						return nil, fmt.Errorf("services:docker:%s is not supported", key)
					}
					value, ok := raw.(string)
					if !ok || value == "" || strings.ContainsRune(value, 0) {
						return nil, fmt.Errorf("services:docker:%s must be a nonempty, NUL-free string", key)
					}
					if key == "platform" {
						service.platform = value
					} else {
						service.user = value
					}
				}
			}
			service.variables, err = parseServiceVariables(entry["variables"])
			if err != nil {
				return nil, fmt.Errorf("services entry %d: %w", index+1, err)
			}
		default:
			return nil, fmt.Errorf("services entry %d must be an image string or a mapping", index+1)
		}
		if strings.TrimSpace(service.name) == "" || strings.ContainsRune(service.name, 0) {
			return nil, fmt.Errorf("services entry %d requires a nonempty, NUL-free image name", index+1)
		}
		result = append(result, service)
	}
	return result, nil
}

func serviceStringList(value any, key string, scalar bool) ([]string, error) {
	if value == nil {
		return nil, nil
	}
	if text, ok := value.(string); scalar && ok {
		value = []any{text}
	}
	var entries []any
	switch list := value.(type) {
	case []any:
		entries = list
	case []string:
		for _, text := range list {
			entries = append(entries, text)
		}
	default:
		return nil, fmt.Errorf("services:%s must be a string list", key)
	}
	if len(entries) > maxKeywordItems || (scalar && len(entries) == 0) {
		return nil, fmt.Errorf("services:%s requires 1 to %d policies or at most %d arguments", key, maxKeywordItems, maxKeywordItems)
	}
	result := make([]string, 0, len(entries))
	for _, raw := range entries {
		text, ok := raw.(string)
		if !ok || strings.ContainsRune(text, 0) {
			return nil, fmt.Errorf("services:%s requires NUL-free strings", key)
		}
		result = append(result, text)
	}
	return result, nil
}

func servicePorts(value any) ([]int, error) {
	if value == nil {
		return nil, nil
	}
	var entries []any
	switch ports := value.(type) {
	case []any:
		entries = ports
	case []int:
		entries = make([]any, len(ports))
		for i, port := range ports {
			entries[i] = port
		}
	case []string:
		entries = make([]any, len(ports))
		for i, port := range ports {
			entries[i] = port
		}
	default:
		return nil, errors.New("services:ports must be a list")
	}
	if len(entries) == 0 || len(entries) > maxKeywordItems {
		return nil, fmt.Errorf("services:ports requires from 1 to %d entries", maxKeywordItems)
	}
	result := make([]int, 0, len(entries))
	seen := make(map[int]bool)
	for _, raw := range entries {
		port := 0
		switch value := raw.(type) {
		case int:
			port = value
		case int64:
			port = int(value)
		case float64:
			if value != float64(int(value)) {
				return nil, errors.New("services:ports entries must be TCP port integers")
			}
			port = int(value)
		case string:
			text := strings.TrimSpace(value)
			if colon := strings.LastIndexByte(text, ':'); colon >= 0 {
				host := text[:colon]
				text = text[colon+1:]
				if host != "" {
					hostPort, err := strconv.Atoi(host)
					if err != nil || hostPort < 1 || hostPort > 65535 {
						return nil, errors.New("services:ports entries must use a TCP host port and container port")
					}
				}
			}
			text = strings.TrimSuffix(text, "/tcp")
			if text == "" || strings.Contains(text, "/") {
				return nil, errors.New("services:ports entries must be TCP port integers")
			}
			parsed, err := strconv.Atoi(text)
			if err != nil {
				return nil, errors.New("services:ports entries must be TCP port integers")
			}
			port = parsed
		default:
			return nil, errors.New("services:ports entries must be TCP port integers")
		}
		if port < 1 || port > 65535 {
			return nil, errors.New("services:ports entries must be TCP ports from 1 to 65535")
		}
		if !seen[port] {
			seen[port] = true
			result = append(result, port)
		}
	}
	return result, nil
}

func parseServiceVariables(value any) (map[string]string, error) {
	if value == nil {
		return nil, nil
	}
	mapping := configMap(value)
	if mapping == nil {
		return nil, errors.New("services:variables must be a mapping")
	}
	result := make(map[string]string, len(mapping))
	for name, raw := range mapping {
		if !variableNamePattern.MatchString(name) {
			return nil, fmt.Errorf("invalid services variable name %q", name)
		}
		value, ok := variableScalar(raw)
		if !ok || strings.ContainsRune(value, 0) {
			return nil, fmt.Errorf("services variable %q must be a NUL-free scalar", name)
		}
		result[name] = value
	}
	return result, nil
}

func serviceValues(value any, env map[string]string, jobDefinitions map[string]variable, secrets map[string]string) ([]workflow.Service, []string, error) {
	definitions, err := parseServices(value)
	if err != nil {
		return nil, nil, err
	}
	secretNames := make(map[string]bool, len(secrets))
	for _, destination := range secrets {
		secretNames[strings.ToUpper(destination)] = true
	}
	var result []workflow.Service
	var warnings []string
	usedAliases := make(map[string]int)
	total := 0
	for index, definition := range definitions {
		image, err := expandServiceValue(definition.name, env, jobDefinitions, nil, secretNames)
		if err != nil {
			return nil, nil, fmt.Errorf("services image: %w", err)
		}
		if len(image) > 512 {
			return nil, nil, errors.New("services image exceeds 512 bytes")
		}
		matches := serviceImagePattern.FindStringSubmatch(image)
		if matches == nil {
			return nil, nil, fmt.Errorf("services image %q is not a supported image reference", image)
		}
		repository := matches[1]
		if slash := strings.IndexByte(repository, '/'); slash >= 0 {
			if port := strings.LastIndexByte(repository[:slash], ':'); port >= 0 {
				repository = repository[:port] + repository[slash:]
			}
		}
		primary := strings.ReplaceAll(repository, "/", "__")
		secondary := strings.ReplaceAll(repository, "/", "-")
		aliases := []string{primary}
		if secondary != primary {
			aliases = append(aliases, secondary)
		}
		generatedCount := len(aliases)
		explicit, err := expandServiceValue(definition.alias, env, jobDefinitions, nil, secretNames)
		if err != nil {
			return nil, nil, fmt.Errorf("services alias: %w", err)
		}
		explicitAliases := strings.Fields(strings.ReplaceAll(explicit, ",", " "))
		if len(explicitAliases) > maxKeywordItems {
			return nil, nil, fmt.Errorf("services alias must contain at most %d names", maxKeywordItems)
		}
		aliases = append(aliases, explicitAliases...)

		service := workflow.Service{
			Image: image, Command: definition.command, Entrypoint: definition.entrypoint,
			PullPolicy: definition.pullPolicy,
			Ports:      definition.ports,
		}
		service.Platform, err = expandServiceValue(definition.platform, env, jobDefinitions, nil, secretNames)
		if err != nil {
			return nil, nil, fmt.Errorf("services docker platform: %w", err)
		}
		service.User, err = expandServiceValue(definition.user, env, jobDefinitions, nil, secretNames)
		if err != nil {
			return nil, nil, fmt.Errorf("services docker user: %w", err)
		}
		for _, values := range [][]string{service.Command, service.Entrypoint, {service.Platform, service.User}} {
			for _, value := range values {
				total += len(value)
			}
		}
		localAliases := make(map[string]bool)
		invalidGenerated := false
		for aliasIndex, alias := range aliases {
			key := strings.ToLower(alias)
			if !workflow.ValidServiceAlias(alias) || key == "build" {
				if aliasIndex < generatedCount {
					invalidGenerated = true
					warnings = append(warnings, fmt.Sprintf("generated service %d alias %q is invalid or reserved and is skipped", index+1, alias))
					continue
				}
				if key == "build" {
					return nil, nil, errors.New(`services alias "build" is reserved for the job container`)
				}
				return nil, nil, fmt.Errorf("invalid services alias %q", alias)
			}
			if localAliases[key] {
				continue
			}
			localAliases[key] = true
			if previous, exists := usedAliases[key]; exists {
				warnings = append(warnings, fmt.Sprintf("service %d alias %q is already used by service %d and is skipped", index+1, alias, previous+1))
				continue
			}
			usedAliases[key] = index
			service.Aliases = append(service.Aliases, alias)
		}
		if len(service.Aliases) == 0 {
			if invalidGenerated && len(explicitAliases) == 0 {
				return nil, nil, fmt.Errorf("service %d requires a valid explicit alias", index+1)
			}
			warnings = append(warnings, fmt.Sprintf("service %d has no available aliases and is skipped", index+1))
			continue
		}

		if len(definition.variables) > 0 {
			service.Variables = make(map[string]string, len(definition.variables))
			for name, value := range definition.variables {
				expanded, err := expandServiceValue(value, env, jobDefinitions, definition.variables, secretNames)
				if err != nil {
					return nil, nil, fmt.Errorf("services variable %q: %w", name, err)
				}
				total += len(name) + len(expanded)
				if total > MaxSourceBytes {
					return nil, nil, errors.New("expanded services exceed size limit")
				}
				service.Variables[name] = expanded
			}
		}
		total += len(image)
		for _, alias := range service.Aliases {
			total += len(alias)
		}
		if total > MaxSourceBytes {
			return nil, nil, errors.New("expanded services exceed size limit")
		}
		result = append(result, service)
	}
	return result, warnings, nil
}

// Runner expands eligible job variables before expanding service values once.
func expandServiceValue(value string, env map[string]string, definitions map[string]variable, overrides map[string]string, secretNames map[string]bool) (string, error) {
	return expandRunnerValueUsing(value, func(name string) (string, error) {
		if replacement, exists := overrides[name]; exists {
			return replacement, nil
		}
		replacement, exists := env[name]
		if !exists {
			if secretNames[strings.ToUpper(name)] {
				return "", fmt.Errorf("secret-provider variable %q is not available to services", name)
			}
			return "", nil
		}
		if definition, exists := definitions[name]; exists && definition.expand {
			return expandRunnerValue(replacement, env, secretNames)
		}
		return replacement, nil
	})
}

func expandRunnerValue(value string, env map[string]string, secretNames map[string]bool) (string, error) {
	return expandRunnerValueUsing(value, func(name string) (string, error) {
		replacement, exists := env[name]
		if !exists && secretNames[strings.ToUpper(name)] {
			return "", fmt.Errorf("secret-provider variable %q is not available to services", name)
		}
		return replacement, nil
	})
}

func expandRunnerValueUsing(value string, lookup func(string) (string, error)) (string, error) {
	if len(value) > MaxSourceBytes {
		return "", errors.New("expanded variables exceed size limit")
	}
	total := 0
	var expansionErr error
	expanded := os.Expand(value, func(name string) string {
		if expansionErr != nil {
			return ""
		}
		var replacement string
		switch name {
		case "$":
			replacement = "$"
		case "*", "#", "@", "!", "?", "0", "1", "2", "3", "4", "5", "6", "7", "8", "9":
		default:
			replacement, expansionErr = lookup(name)
			if expansionErr != nil {
				return ""
			}
		}
		if len(replacement) > MaxSourceBytes-total {
			expansionErr = errors.New("expanded variables exceed size limit")
			return ""
		}
		total += len(replacement)
		return replacement
	})
	if expansionErr != nil {
		return "", expansionErr
	}
	if len(expanded) > MaxSourceBytes {
		return "", errors.New("expanded variables exceed size limit")
	}
	return expanded, nil
}
