package gitlab

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/azinke/nodra/pkg/workflow"
)

const maxKeywordItems = 100

var stepNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// GitLab evaluates these patterns in order when an environment omits its tier.
var deploymentTierPatterns = []struct {
	tier    string
	pattern *regexp.Regexp
}{
	{"development", regexp.MustCompile(`(?i)dev|review|trunk`)},
	{"testing", regexp.MustCompile(`(?i)test|tst|int|ac(ce)?pt|qa|qc|control|quality`)},
	{"staging", regexp.MustCompile(`(?i)sta?g|mode?l|pre|demo|non`)},
	{"production", regexp.MustCompile(`(?i)pro?d|live`)},
}

func inferDeploymentTier(name string) string {
	for _, candidate := range deploymentTierPatterns {
		if candidate.pattern.MatchString(name) {
			return candidate.tier
		}
	}
	return "other"
}

type keywordError struct {
	keyword string
	err     error
}

func (err *keywordError) Error() string { return err.err.Error() }
func (err *keywordError) Unwrap() error { return err.err }

func atKeyword(keyword string, err error) error {
	if err == nil {
		return nil
	}
	var located *keywordError
	if errors.As(err, &located) {
		return err
	}
	return &keywordError{keyword: keyword, err: err}
}

// lowerKeywords keeps unavailable hosted capabilities in the workflow so that
// planning cannot accidentally turn a deployment or publication into a script.
func lowerKeywords(name string, raw map[string]any, env map[string]string, definitions map[string]variable, shell string, metadata *lowerMetadata, forwarding triggerVariables) (workflow.Job, []workflow.Diagnostic, error) {
	job := workflow.Job{}
	if env == nil {
		env = make(map[string]string)
	}
	var warnings []workflow.Diagnostic
	if _, trigger := raw["trigger"]; trigger {
		if _, exists := raw["dependencies"]; exists {
			return job, warnings, atKeyword("dependencies", errors.New("trigger dependencies require unsupported cross-pipeline artifact transfer"))
		}
		for _, key := range []string{
			"script", "before_script", "after_script", "image", "services", "tags", "retry", "timeout",
			"artifacts", "cache", "hooks", "secrets", "environment", "coverage",
			"release", "pages", "publish", "id_tokens", "identity", "dast_configuration",
		} {
			if _, exists := raw[key]; exists {
				return job, warnings, atKeyword(key, fmt.Errorf("trigger cannot be combined with %s; operational execution is not supported for local control jobs", key))
			}
		}
	}
	unavailable := func(keyword, reason string) {
		job.Requirements = append(job.Requirements, keyword)
		warnings = append(warnings, warning("gitlab.keyword.unavailable", fmt.Sprintf("job %q keyword %q requires %s; this job cannot run locally", name, keyword, reason), name))
	}
	var err error
	if value, exists := raw["tags"]; exists {
		job.Tags, err = runnerTags(value, env)
		if err != nil {
			return job, warnings, atKeyword("tags", err)
		}
	}
	if value, exists := raw["coverage"]; exists {
		job.Coverage, err = coveragePattern(value)
		if err != nil {
			return job, warnings, atKeyword("coverage", err)
		}
	}
	if value, exists := raw["environment"]; exists {
		job.Environment, err = environmentValue(value, env)
		if err != nil {
			return job, warnings, atKeyword("environment", err)
		}
		if job.Environment != nil {
			env["CI_ENVIRONMENT_NAME"] = job.Environment.Name
			env["CI_ENVIRONMENT_URL"] = job.Environment.URL
			env["CI_ENVIRONMENT_ACTION"] = job.Environment.Action
			if job.Environment.DeploymentTier != "" {
				env["CI_ENVIRONMENT_TIER"] = job.Environment.DeploymentTier
			}
			if _, exists := env["CI_ENVIRONMENT_SLUG"]; !exists {
				env["CI_ENVIRONMENT_SLUG"] = environmentSlug(job.Environment.Name)
			}
		}
	}
	if value, exists := raw["hooks"]; exists {
		job.Hooks, err = hooksValue(value, env, shell)
		if err != nil {
			return job, warnings, atKeyword("hooks", err)
		}
	}
	if value, exists := raw["secrets"]; exists {
		var providers []string
		job.Secrets, job.SecretFiles, providers, err = secretsValue(value)
		if err != nil {
			return job, warnings, atKeyword("secrets", err)
		}
		for _, provider := range providers {
			warnings = append(warnings, warning("gitlab.secrets.local", fmt.Sprintf("job %q secrets from %q use explicitly granted local values; the external provider is not contacted", name, provider), name))
		}
	}
	if _, trigger := raw["trigger"]; !trigger {
		var pagesWarnings []workflow.Diagnostic
		job.Pages, pagesWarnings, err = pagesValue(name, raw, env)
		if err != nil {
			return job, warnings, atKeyword("pages", err)
		}
		warnings = append(warnings, pagesWarnings...)
	}
	var release string
	if value, exists := raw["id_tokens"]; exists {
		if err := validateUnavailableKeyword("id_tokens", value); err != nil {
			return job, warnings, atKeyword("id_tokens", err)
		}
		warnings = append(warnings, warning("gitlab.id_tokens.ignored", fmt.Sprintf("job %q id_tokens are ignored locally; no identity tokens are generated", name), name))
	}
	for _, keyword := range []string{"release", "identity", "dast_configuration"} {
		if value, exists := raw[keyword]; exists {
			if err := validateUnavailableKeyword(keyword, value); err != nil {
				return job, warnings, atKeyword(keyword, err)
			}
			if keyword != "release" || metadata.localPublish == "" {
				unavailable(keyword, "the GitLab "+keyword+" service")
				continue
			}
			release, err = localReleaseCommand(metadata.localPublish, value, env)
			if err != nil {
				return job, warnings, atKeyword(keyword, err)
			}
		}
	}
	if release != "" && (raw["run"] != nil || raw["trigger"] != nil) {
		return job, warnings, atKeyword("release", errors.New("release requires a job script"))
	}
	if value, exists := raw["run"]; exists {
		for _, key := range []string{"script", "before_script", "after_script", "trigger"} {
			if _, mixed := raw[key]; mixed {
				return job, warnings, atKeyword(key, fmt.Errorf("run cannot be combined with %s (including inherited defaults)", key))
			}
		}
		var references bool
		job.Steps, references, err = runSteps(value, env, raw["image"], shell, metadata.stepResolver(name))
		if err != nil {
			return job, warnings, atKeyword("run", err)
		}
		if references {
			unavailable("run:step", "a predefined or remote step runner")
		}
		job.Action, err = imageValue(raw["image"], env)
		job.Action.Env = env
		err = atKeyword("image", err)
	} else if value, exists := raw["trigger"]; exists {
		if _, err := parseTrigger(value); err != nil {
			return job, warnings, atKeyword("trigger", err)
		}
		if metadata.trigger == nil {
			return job, warnings, atKeyword("trigger", errors.New("trigger requires the child-pipeline source loader"))
		}
		job.Trigger, err = metadata.trigger(name, value, env, forwarding.YAML, forwarding.Pipeline)
		err = atKeyword("trigger", err)
		job.Action.Env = env
	} else {
		job.Action, err = lowerCommandWithRelease(raw, env, shell, release)
	}
	if err != nil {
		return job, warnings, err
	}
	if job.Action.Image != "" {
		env["CI_JOB_IMAGE"] = job.Action.Image
	}
	if value, exists := raw["services"]; exists {
		var messages []string
		job.Services, messages, err = serviceValues(value, env, definitions, job.Secrets)
		for _, message := range messages {
			warnings = append(warnings, warning("gitlab.services.alias", message, name))
		}
	}
	warnings = append(warnings, ignoredKubernetes(name, raw)...)
	return job, warnings, atKeyword("services", err)
}

func boundedStrings(value any, field string, maximum int) ([]string, error) {
	switch value.(type) {
	case []any, []string:
	default:
		return nil, fmt.Errorf("%s must be an array of strings", field)
	}
	var items []string
	var err error
	if list, ok := value.([]string); ok {
		items = append([]string(nil), list...)
	} else {
		items, err = stringList(value, field)
	}
	if err != nil {
		return nil, err
	}
	if len(items) == 0 || len(items) > maximum {
		return nil, fmt.Errorf("%s must contain from 1 to %d entries", field, maximum)
	}
	for _, item := range items {
		if strings.TrimSpace(item) == "" || len(item) > 1024 || strings.ContainsRune(item, 0) {
			return nil, fmt.Errorf("%s entries must be non-empty, NUL-free strings of at most 1024 bytes", field)
		}
	}
	return items, nil
}

func runnerTags(value any, env map[string]string) ([]string, error) {
	switch list := value.(type) {
	case []any:
		if len(list) == 0 {
			return []string{}, nil
		}
	case []string:
		if len(list) == 0 {
			return []string{}, nil
		}
	}
	tags, err := boundedStrings(value, "tags", 49)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	for i, tag := range tags {
		tag, err = expandStringBounded(tag, env)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(tag) == "" || len(tag) > 255 || strings.ContainsRune(tag, 0) {
			return nil, errors.New("tags must expand to non-empty, NUL-free strings of at most 255 bytes")
		}
		if seen[tag] {
			return nil, fmt.Errorf("duplicate runner tag %q", tag)
		}
		seen[tag], tags[i] = true, tag
	}
	return tags, nil
}

func coveragePattern(value any) (string, error) {
	pattern, ok := value.(string)
	if !ok || len(pattern) < 3 || len(pattern) > 4096 || pattern[0] != '/' || pattern[len(pattern)-1] != '/' {
		return "", errors.New("coverage must be a /RE2 expression/ of at most 4096 bytes")
	}
	pattern = pattern[1 : len(pattern)-1]
	if _, err := regexp.Compile(pattern); err != nil {
		return "", fmt.Errorf("coverage must be a valid RE2 expression: %w", err)
	}
	return pattern, nil
}

func environmentValue(value any, env map[string]string) (*workflow.Environment, error) {
	if value == nil {
		return nil, nil
	}
	mapping := configMap(value)
	if text, ok := value.(string); ok {
		mapping = map[string]any{"name": text}
	}
	if mapping == nil {
		return nil, errors.New("environment must be a name or mapping")
	}
	result := &workflow.Environment{Action: "start"}
	for key := range mapping {
		switch key {
		case "name", "url", "action", "on_stop", "auto_stop_in", "deployment_tier":
		case "kubernetes":
			if err := validateEnvironmentKubernetes(mapping[key]); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("environment keyword %q is not supported", key)
		}
	}
	expansionEnv := make(map[string]string, len(env)+4)
	for key, value := range env {
		expansionEnv[key] = value
	}
	expansionEnv["CI_ENVIRONMENT_ACTION"] = result.Action
	for _, key := range []string{"name", "action", "deployment_tier", "url", "on_stop", "auto_stop_in"} {
		raw, exists := mapping[key]
		if !exists {
			continue
		}
		text, ok := raw.(string)
		if !ok || strings.TrimSpace(text) == "" || len(text) > 4096 {
			return nil, fmt.Errorf("environment:%s must be a non-empty string of at most 4096 bytes", key)
		}
		text, err := substituteVariables(text, func(name string) (string, bool, error) {
			value, provided := expansionEnv[name]
			if name == "CI_ENVIRONMENT_SLUG" && !provided {
				return "", false, errors.New("CI_ENVIRONMENT_SLUG cannot be used in environment:name because it is derived from the name")
			}
			return unknownAtPlanning.Replace(value), true, nil
		}, false, true)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(text) == "" || len(text) > 4096 || strings.ContainsRune(text, 0) {
			return nil, fmt.Errorf("environment:%s must expand to a non-empty NUL-free string of at most 4096 bytes", key)
		}
		switch key {
		case "name":
			if utf8.RuneCountInString(text) > 255 {
				return nil, errors.New("environment:name must not exceed 255 characters")
			}
			result.Name = text
			expansionEnv["CI_ENVIRONMENT_NAME"] = text
			if mapping["deployment_tier"] == nil {
				result.DeploymentTier = inferDeploymentTier(text)
				expansionEnv["CI_ENVIRONMENT_TIER"] = result.DeploymentTier
			}
			if _, exists := expansionEnv["CI_ENVIRONMENT_SLUG"]; !exists {
				expansionEnv["CI_ENVIRONMENT_SLUG"] = environmentSlug(text)
			}
		case "url":
			result.URL = text
		case "action":
			if !set("start", "stop", "prepare", "verify", "access")[text] {
				return nil, fmt.Errorf("environment:action %q is not supported", text)
			}
			result.Action = text
			expansionEnv["CI_ENVIRONMENT_ACTION"] = text
		case "deployment_tier":
			switch text {
			case "production", "staging", "testing", "development", "other":
			default:
				return nil, fmt.Errorf("environment:deployment_tier must be production, staging, testing, development or other, got %q", text)
			}
			result.DeploymentTier = text
			expansionEnv["CI_ENVIRONMENT_TIER"] = text
		case "on_stop":
			result.OnStop = text
		case "auto_stop_in":
			if text == "never" {
				result.AutoStopDisabled = true
				continue
			}
			duration, err := timeoutValue(text)
			if err != nil || duration <= 0 {
				return nil, errors.New("environment:auto_stop_in must be never or a positive duration")
			}
			result.AutoStopIn = duration
		}
	}
	if result.Name == "" {
		return nil, errors.New("environment requires a non-empty name")
	}
	return result, nil
}

func validateEnvironmentKubernetes(value any) error {
	if value == nil {
		return nil
	}
	mapping := configMap(value)
	if mapping == nil {
		return errors.New("environment:kubernetes must be a mapping")
	}
	for key, raw := range mapping {
		switch key {
		case "agent", "namespace", "flux_resource_path":
			if text, ok := raw.(string); !ok || strings.TrimSpace(text) == "" || len(text) > 4096 {
				return fmt.Errorf("environment:kubernetes:%s must be a non-empty string of at most 4096 bytes", key)
			}
		case "managed_resources":
			resources := configMap(raw)
			if _, ok := resources["enabled"].(bool); !ok || len(resources) != 1 {
				return errors.New("environment:kubernetes:managed_resources supports only an enabled boolean")
			}
		case "dashboard":
			dashboard := configMap(raw)
			if len(dashboard) == 0 {
				return errors.New("environment:kubernetes:dashboard must be a non-empty mapping")
			}
			for field, raw := range dashboard {
				text, ok := raw.(string)
				if !set("namespace", "flux_resource_path")[field] || !ok || strings.TrimSpace(text) == "" || len(text) > 4096 {
					return errors.New("environment:kubernetes:dashboard supports non-empty namespace and flux_resource_path strings")
				}
			}
		default:
			return fmt.Errorf("environment:kubernetes keyword %q is not supported", key)
		}
	}
	return nil
}

// validateExecutorKubernetes checks the Kubernetes executor options of an image
// or a service.
func validateExecutorKubernetes(keyword string, value any) error {
	if value == nil {
		return nil
	}
	mapping := configMap(value)
	if mapping == nil {
		return fmt.Errorf("%s:kubernetes must be a mapping", keyword)
	}
	for key, raw := range mapping {
		if key != "user" {
			return fmt.Errorf("%s:kubernetes:%s is not supported", keyword, key)
		}
		if _, ok := integerValue(raw); ok {
			continue
		}
		if text, ok := raw.(string); !ok || text == "" || len(text) > 255 || strings.ContainsRune(text, 0) {
			return fmt.Errorf("%s:kubernetes:user must be an integer or a non-empty, NUL-free string of at most 255 bytes", keyword)
		}
	}
	return nil
}

func ignoredKubernetes(name string, raw map[string]any) []workflow.Diagnostic {
	services, _ := raw["services"].([]any)
	var warnings []workflow.Diagnostic
	for _, item := range []struct {
		keyword string
		entries []any
		reason  string
	}{
		{"environment", []any{raw["environment"]}, "no cluster resources or dashboards are managed"},
		{"image", []any{raw["image"]}, "it applies only to the Kubernetes executor"},
		{"services", services, "it applies only to the Kubernetes executor"},
	} {
		if slices.ContainsFunc(item.entries, func(entry any) bool { return configMap(entry)["kubernetes"] != nil }) {
			warnings = append(warnings, warning("gitlab."+item.keyword+".ignored", fmt.Sprintf("job %q %s:kubernetes is ignored locally; %s", name, item.keyword, item.reason), name))
		}
	}
	return warnings
}

func hooksValue(value any, env map[string]string, shell string) (*workflow.Hooks, error) {
	mapping := configMap(value)
	if mapping == nil {
		return nil, errors.New("hooks must be a mapping")
	}
	allowed := set("pre_get_sources_script", "post_get_sources_script", "pre_build_script", "post_build_script")
	for key := range mapping {
		if !allowed[key] {
			return nil, errors.New("hooks supports only pre_get_sources_script, post_get_sources_script, pre_build_script and post_build_script")
		}
	}
	if len(mapping) == 0 {
		return nil, errors.New("hooks must contain at least one supported script")
	}
	hooks := &workflow.Hooks{}
	fields := []struct {
		key string
		out *[]workflow.Command
	}{
		{"pre_get_sources_script", &hooks.PreGetSources},
		{"post_get_sources_script", &hooks.PostGetSources},
		{"pre_build_script", &hooks.PreBuild},
		{"post_build_script", &hooks.PostBuild},
	}
	for _, field := range fields {
		value, exists := mapping[field.key]
		if !exists {
			continue
		}
		commands, err := flattenNestedStringList(value, "hooks:"+field.key, maxNestedScriptDepth)
		if err != nil || len(commands) == 0 {
			return nil, fmt.Errorf("hooks:%s requires a non-empty script", field.key)
		}
		previews := scriptPreviewLines(commands, false)
		body, lineStarts, lineEnds := scriptWithPreviews(commands)
		command := scriptCommand(workflow.Command{}, shell, []string{"-e", "-c", body}, env)
		command.Preview = strings.Join(previews, "\n")
		command.PreviewAtRuntime = true
		command.PreviewLineStarts = lineStarts
		command.PreviewLineEnds = lineEnds
		*field.out = append(*field.out, command)
	}
	return hooks, nil
}

func secretsValue(value any) (map[string]string, []string, []string, error) {
	mapping := configMap(value)
	if len(mapping) == 0 || len(mapping) > maxKeywordItems {
		return nil, nil, nil, errors.New("secrets must contain from 1 to 100 destination mappings")
	}
	bindings := make(map[string]string)
	fileDestinations := make([]string, 0)
	providers := make(map[string]bool)
	for destination, value := range mapping {
		if !variableNamePattern.MatchString(destination) {
			return nil, nil, nil, fmt.Errorf("invalid secret destination %q", destination)
		}
		definition := configMap(value)
		if definition == nil {
			return nil, nil, nil, fmt.Errorf("secrets:%s must be a provider mapping", destination)
		}
		provider := ""
		file := true
		for key, raw := range definition {
			switch key {
			case "file":
				var ok bool
				file, ok = raw.(bool)
				if !ok {
					return nil, nil, nil, errors.New("secrets:file must be a boolean")
				}
			case "token":
				if text, ok := raw.(string); !ok || text == "" {
					return nil, nil, nil, errors.New("secrets:token must be a non-empty string")
				}
			case "nodra", "vault", "gcp_secret_manager", "azure_key_vault", "aws_secrets_manager":
				if provider != "" {
					return nil, nil, nil, errors.New("each secret must declare exactly one provider")
				}
				provider = key
			default:
				return nil, nil, nil, fmt.Errorf("secret provider keyword %q is not supported", key)
			}
		}
		if provider == "" {
			return nil, nil, nil, errors.New("each secret must declare a provider")
		}
		binding := destination
		if provider != "nodra" {
			if err := validateSecretProvider(provider, definition[provider]); err != nil {
				return nil, nil, nil, err
			}
			providers[provider] = true
		} else {
			var ok bool
			binding, ok = definition["nodra"].(string)
			if !ok || strings.TrimSpace(binding) == "" || len(binding) > 255 || strings.ContainsRune(binding, 0) {
				return nil, nil, nil, errors.New("secrets:nodra requires a non-empty logical binding of at most 255 bytes")
			}
			if _, exists := definition["token"]; exists {
				return nil, nil, nil, errors.New("secrets:nodra does not support token")
			}
		}
		if _, exists := bindings[binding]; exists {
			return nil, nil, nil, fmt.Errorf("secret binding %q is mapped more than once", binding)
		}
		bindings[binding] = destination
		if file {
			fileDestinations = append(fileDestinations, destination)
		}
	}
	names := make([]string, 0, len(providers))
	for provider := range providers {
		names = append(names, provider)
	}
	sort.Strings(names)
	sort.Strings(fileDestinations)
	return bindings, fileDestinations, names, nil
}

func validateSecretProvider(provider string, value any) error {
	if provider == "vault" {
		if text, ok := value.(string); ok && strings.TrimSpace(text) != "" && len(text) <= 4096 {
			return nil
		}
	}
	mapping := configMap(value)
	fields := map[string][]string{
		"vault":               {"engine", "path", "field"},
		"gcp_secret_manager":  {"name", "version"},
		"azure_key_vault":     {"name", "version"},
		"aws_secrets_manager": {"secret_id", "version_id", "version_stage", "region", "role_arn", "role_session_name", "field"},
	}
	if len(mapping) == 0 {
		return fmt.Errorf("secrets:%s must be a non-empty provider mapping", provider)
	}
	for key, value := range mapping {
		allowed := false
		for _, candidate := range fields[provider] {
			allowed = allowed || candidate == key
		}
		if !allowed {
			return fmt.Errorf("secrets:%s keyword %q is not supported", provider, key)
		}
		if provider == "vault" && key == "engine" {
			engine := configMap(value)
			if len(engine) == 0 {
				return errors.New("secrets:vault:engine must be a mapping")
			}
			for field, raw := range engine {
				text, ok := raw.(string)
				if (field != "name" && field != "path") || !ok || text == "" {
					return errors.New("secrets:vault:engine supports non-empty name and path strings")
				}
			}
		} else if version, ok := integerValue(value); provider == "gcp_secret_manager" && key == "version" && ok && version > 0 {
			continue
		} else if text, ok := value.(string); !ok || strings.TrimSpace(text) == "" || len(text) > 4096 {
			return fmt.Errorf("secrets:%s:%s must be a non-empty string", provider, key)
		}
	}
	required := []string{"name"}
	switch provider {
	case "vault":
		required = []string{"path", "field"}
	case "aws_secrets_manager":
		required = []string{"secret_id"}
	}
	for _, key := range required {
		if _, exists := mapping[key]; !exists {
			return fmt.Errorf("secrets:%s requires %s", provider, key)
		}
	}
	return nil
}

func validateUnavailableKeyword(keyword string, value any) error {
	nonemptyString := func(value any) bool {
		text, ok := value.(string)
		return ok && strings.TrimSpace(text) != "" && len(text) <= 4096
	}
	switch keyword {
	case "identity":
		if !nonemptyString(value) || value != "google_cloud" {
			return errors.New("identity supports only google_cloud")
		}
		return nil
	case "publish":
		if !nonemptyString(value) {
			return errors.New("publish must be a non-empty path string")
		}
		return nil
	case "pages":
		if _, ok := value.(bool); ok {
			return nil
		}
	}
	mapping := configMap(value)
	if len(mapping) == 0 || len(mapping) > maxKeywordItems {
		return fmt.Errorf("%s must be a non-empty mapping of at most 100 entries", keyword)
	}
	if keyword == "id_tokens" {
		for name, raw := range mapping {
			token := configMap(raw)
			if !variableNamePattern.MatchString(name) || token == nil || len(token) != 1 {
				return errors.New("id_tokens entries require valid environment names and an aud field")
			}
			if nonemptyString(token["aud"]) {
				continue
			}
			if _, err := boundedStrings(token["aud"], "id_tokens:aud", maxKeywordItems); err != nil {
				return err
			}
		}
		return nil
	}
	allowed := map[string]map[string]bool{
		"release":            set("tag_name", "tag_message", "name", "description", "ref", "milestones", "released_at", "assets"),
		"pages":              set("publish", "path_prefix", "expire_in"),
		"dast_configuration": set("site_profile", "scanner_profile"),
	}
	for key, raw := range mapping {
		if !allowed[keyword][key] {
			return fmt.Errorf("%s keyword %q is not supported", keyword, key)
		}
		if keyword == "release" && key == "milestones" {
			if _, err := boundedStrings(raw, "release:milestones", maxKeywordItems); err != nil {
				return err
			}
		} else if keyword == "release" && key == "assets" {
			if err := validateReleaseAssets(raw); err != nil {
				return err
			}
		} else if !nonemptyString(raw) {
			return fmt.Errorf("%s:%s must be a non-empty string", keyword, key)
		}
	}
	if keyword == "release" && !nonemptyString(mapping["tag_name"]) {
		return errors.New("release requires tag_name")
	}
	return nil
}

func validateReleaseAssets(value any) error {
	mapping := configMap(value)
	if mapping == nil || len(mapping) != 1 {
		return errors.New("release:assets supports only links")
	}
	links, ok := mapping["links"].([]any)
	if !ok || len(links) == 0 || len(links) > maxKeywordItems {
		return errors.New("release:assets:links requires from 1 to 100 link mappings")
	}
	for _, raw := range links {
		link := configMap(raw)
		if link == nil {
			return errors.New("release asset links must be mappings")
		}
		for key, value := range link {
			text, ok := value.(string)
			if !set("name", "url", "filepath", "link_type")[key] || !ok || strings.TrimSpace(text) == "" || len(text) > 4096 {
				return errors.New("release asset links support non-empty name, url, filepath and link_type strings")
			}
		}
		for _, key := range []string{"name", "url"} {
			if _, exists := link[key]; !exists {
				return fmt.Errorf("release asset links require %s", key)
			}
		}
	}
	return nil
}

type triggerDefinition struct {
	Includes          []any
	Project           string
	Branch            string
	Inputs            map[string]any
	Strategy          string
	YAMLVariables     bool
	PipelineVariables bool
}

type triggerVariables struct {
	YAML     map[string]string
	Pipeline map[string]string
}

func expandForwardVariables(definitions map[string]variable, env map[string]string) (map[string]string, error) {
	result := make(map[string]string, len(definitions))
	total := 0
	for name, definition := range definitions {
		value := definition.value
		if definition.expand {
			var err error
			value, err = expandStringBounded(value, env)
			if err != nil {
				return nil, err
			}
		}
		total += len(name) + len(value)
		if total > 1<<20 {
			return nil, errors.New("trigger YAML variables exceed 1 MiB")
		}
		result[name] = value
	}
	return result, nil
}

func parseTrigger(value any) (triggerDefinition, error) {
	result := triggerDefinition{YAMLVariables: true}
	mapping := configMap(value)
	if project, ok := value.(string); ok {
		mapping = map[string]any{"project": project}
	}
	if mapping == nil {
		return result, errors.New("trigger must be a project string or a source mapping")
	}
	for key, raw := range mapping {
		switch key {
		case "project", "branch":
			text, ok := raw.(string)
			if !ok || strings.TrimSpace(text) == "" || len(text) > 4096 || strings.ContainsRune(text, 0) {
				return result, fmt.Errorf("trigger:%s must be a bounded, nonempty string", key)
			}
			if key == "project" {
				result.Project = text
			} else {
				result.Branch = text
			}
		case "inputs":
			inputs := configMap(raw)
			if inputs == nil {
				return result, errors.New("trigger:inputs must be a mapping")
			}
			result.Inputs = cloneMap(inputs)
		case "include":
			switch list := raw.(type) {
			case []any:
				result.Includes = append([]any(nil), list...)
			default:
				result.Includes = []any{raw}
			}
		case "strategy":
			strategy, ok := raw.(string)
			if !ok || !set("", "mirror", "depend")[strategy] {
				return result, errors.New("trigger:strategy must be mirror or depend (or omitted)")
			}
			result.Strategy = strategy
		case "forward":
			forward := configMap(raw)
			if forward == nil {
				return result, errors.New("trigger:forward must be a mapping")
			}
			for key, raw := range forward {
				enabled, ok := raw.(bool)
				if !ok || !set("yaml_variables", "pipeline_variables")[key] {
					return result, errors.New("trigger:forward supports only yaml_variables and pipeline_variables booleans")
				}
				if key == "yaml_variables" {
					result.YAMLVariables = enabled
				} else {
					result.PipelineVariables = enabled
				}
			}
		default:
			return result, fmt.Errorf("trigger keyword %q is not supported", key)
		}
	}
	if result.Project != "" {
		if len(result.Includes) != 0 {
			return result, errors.New("trigger:project cannot be combined with include")
		}
		return result, nil
	}
	if result.Branch != "" {
		return result, errors.New("trigger:branch requires project")
	}
	if result.Inputs != nil {
		return result, errors.New("child pipeline inputs belong to trigger:include:inputs; trigger:inputs requires project")
	}
	if len(result.Includes) == 0 || len(result.Includes) > maxKeywordItems {
		return result, errors.New("trigger:include requires from 1 to 100 local includes")
	}
	for i, raw := range result.Includes {
		include := configMap(raw)
		if text, ok := raw.(string); ok {
			include = map[string]any{"local": text}
		}
		if include == nil {
			return result, errors.New("trigger:include entries must be paths or source mappings")
		}
		source := ""
		for key := range include {
			if !set("local", "remote", "project", "template", "component", "artifact", "job", "file", "ref", "inputs", "rules", "integrity")[key] {
				return result, fmt.Errorf("trigger:include:%s is not a supported child source", key)
			}
			if set("local", "remote", "project", "template", "component", "artifact")[key] {
				if source != "" {
					return result, errors.New("trigger:include entries require exactly one source kind")
				}
				source = key
			}
		}
		path, ok := include[source].(string)
		if !ok || strings.TrimSpace(path) == "" || len(path) > 4096 || strings.ContainsRune(path, 0) {
			return result, errors.New("trigger:include requires a non-empty source path")
		}
		if source == "artifact" {
			job, ok := include["job"].(string)
			if !ok {
				return result, errors.New("trigger:include:artifact requires a producer job")
			}
			artifact := workflow.ChildSource{Identity: "artifact", Artifacts: []workflow.SourceArtifact{{JobID: job, Path: path}}}
			if err := artifact.Validate(); err != nil {
				return result, err
			}
			for key := range include {
				if key != "artifact" && key != "job" && key != "inputs" {
					return result, fmt.Errorf("trigger:include:artifact cannot be combined with %s", key)
				}
			}
		} else if _, exists := include["job"]; exists {
			return result, errors.New("trigger:include:job requires artifact")
		}
		if file, exists := include["file"]; exists {
			if source != "project" {
				return result, errors.New("trigger:include:file requires a project source")
			}
			switch file := file.(type) {
			case string:
				if text := file; text == "" || len(text) > 4096 {
					return result, errors.New("trigger:include:file requires a non-empty path")
				}
			default:
				if _, err := boundedStrings(file, "trigger:include:file", maxKeywordItems); err != nil {
					return result, err
				}
			}
		} else if source == "project" {
			return result, errors.New("trigger:include:project requires file")
		}
		if ref, exists := include["ref"]; exists {
			if text, ok := ref.(string); source != "project" || !ok || text == "" || len(text) > 1024 {
				return result, errors.New("trigger:include:ref requires a project source and non-empty ref")
			}
		}
		if rules, exists := include["rules"]; exists {
			list, ok := rules.([]any)
			if !ok || len(list) > maxKeywordItems {
				return result, errors.New("trigger:include:rules must be an array of at most 100 rules")
			}
			flattened, err := flattenRules(list)
			if err != nil {
				return result, fmt.Errorf("trigger:include:rules: %w", err)
			}
			if len(flattened) > maxKeywordItems {
				return result, errors.New("trigger:include:rules must be an array of at most 100 rules")
			}
		}
		if integrity, exists := include["integrity"]; exists {
			if text, ok := integrity.(string); source != "remote" || !ok || text == "" || len(text) > 1024 {
				return result, errors.New("trigger:include:integrity requires a remote source and non-empty digest")
			}
		}
		if inputs, exists := include["inputs"]; exists && configMap(inputs) == nil {
			return result, errors.New("trigger:include:inputs must be a mapping")
		}
		result.Includes[i] = cloneMap(include)
	}
	return result, nil
}
