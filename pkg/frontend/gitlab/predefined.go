package gitlab

import (
	"crypto/sha256"
	"maps"
	"math/big"
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

// parallelVariantPattern mirrors GitLab's Gitlab::Utils::Job::PARALLEL_VARIANT_REGEX.
// Ruby's \s has no vertical tab equivalent in RE2, so the class is spelled out.
var parallelVariantPattern = regexp.MustCompile(`([\x08\t\n\v\f\r :]+((\[.*\])|(\d+[\t\n\v\f\r :/\\]+\d+))){1,3}[\t\n\v\f\r ]*\z`)

var serverVariableNames = []string{"CI_SERVER_HOST", "CI_SERVER_FQDN", "CI_SERVER_PORT", "CI_SERVER_PROTOCOL", "CI_SERVER_URL"}

func serverDefaults(endpoint *url.URL, predefined map[string]string) map[string]string {
	defaults := make(map[string]string, len(predefined)+len(serverVariableNames))
	maps.Copy(defaults, predefined)
	port := endpoint.Port()
	if port == "" {
		port = "443"
		if endpoint.Scheme == "http" {
			port = "80"
		}
	}
	values := map[string]string{
		"CI_SERVER_HOST": endpoint.Hostname(), "CI_SERVER_FQDN": endpoint.Host,
		"CI_SERVER_PORT": port, "CI_SERVER_PROTOCOL": endpoint.Scheme,
		"CI_SERVER_URL": endpoint.Scheme + "://" + endpoint.Host,
	}
	for name, value := range values {
		if _, exists := defaults[name]; !exists {
			defaults[name] = value
		}
	}
	return defaults
}

// pipelineDefaults returns pipeline-level predefined variables: caller-derived
// predefined values plus those Nodra derives itself. They have the lowest
// precedence: YAML and supplied variables override them, and they are never
// forwarded to child pipelines as pipeline variables.
func pipelineDefaults(supplied, predefined map[string]string) map[string]string {
	defaults := make(map[string]string, len(predefined)+5)
	for key, value := range predefined {
		defaults[key] = value
	}
	defaults["CI"], defaults["GITLAB_CI"] = "true", "true"
	if _, exists := defaults["CI_PAGES_URL"]; !exists {
		defaults["CI_PAGES_URL"] = "http://localhost:8080/"
	}
	if _, exists := defaults["CI_PAGES_HOSTNAME"]; !exists {
		defaults["CI_PAGES_HOSTNAME"] = "localhost"
	}
	known := func(name string) (string, bool) {
		value, exists := supplied[name]
		if !exists {
			value, exists = predefined[name]
		}
		return value, exists
	}
	// Derive the slug only from a known ref; otherwise it remains undefined.
	if ref, exists := known("CI_COMMIT_REF_NAME"); exists {
		defaults["CI_COMMIT_REF_SLUG"] = slugify(ref)
	}
	for _, name := range []string{"CI_PROJECT_PATH", "CI_PROJECT_NAMESPACE"} {
		if value, exists := known(name); exists {
			defaults[name+"_SLUG"] = slugify(value)
		}
	}
	if server, _ := known("CI_SERVER_URL"); server != "" {
		if _, exists := defaults["CI_API_V4_URL"]; !exists {
			defaults["CI_API_V4_URL"] = server + "/api/v4"
		}
		project, _ := known("CI_PROJECT_PATH")
		if _, exists := defaults["CI_PROJECT_URL"]; !exists && project != "" {
			defaults["CI_PROJECT_URL"] = server + "/" + project
		}
	}
	return defaults
}

// withPipelineDefaults returns a copy of variables with absent pipeline
// defaults added, for load-time expansion such as include rules.
func withPipelineDefaults(variables, predefined map[string]string) map[string]string {
	result := pipelineDefaults(variables, predefined)
	for key, value := range variables {
		result[key] = value
	}
	return result
}

// jobGroupName returns GitLab's CI_JOB_GROUP_NAME for a job name.
func jobGroupName(name string) string {
	return strings.Trim(parallelVariantPattern.ReplaceAllLiteralString(name, ""), "\x00\t\n\v\f\r ")
}

// slugify implements GitLab's Gitlab::Utils.slugify used by CI_COMMIT_REF_SLUG
// and CI_JOB_NAME_SLUG.
func slugify(value string) string {
	slug := lowerAlphanumeric(value)
	if len(slug) > 63 {
		slug = slug[:63]
	}
	return strings.Trim(slug, "-.")
}

// environmentSlug implements GitLab's Gitlab::Slug::Environment.
func environmentSlug(name string) string {
	slug := lowerAlphanumeric(name)
	if slug == "" || slug[0] < 'a' || slug[0] > 'z' {
		slug = "env-" + slug
	}
	for strings.Contains(slug, "--") {
		slug = strings.ReplaceAll(slug, "--", "-")
	}
	if len(slug) <= 24 && slug == name {
		return strings.TrimSuffix(slug, "-")
	}
	if len(slug) > 17 {
		slug = slug[:17]
	}
	if !strings.HasSuffix(slug, "-") {
		slug += "-"
	}
	digest := sha256.Sum256([]byte(name))
	suffix := new(big.Int).SetBytes(digest[:]).Text(36)
	if len(suffix) > 6 {
		suffix = suffix[len(suffix)-6:]
	}
	return slug + suffix
}

// lowerAlphanumeric lowercases value like Ruby's String#downcase and replaces
// every character outside [a-z0-9] with a dash.
func lowerAlphanumeric(value string) string {
	var builder strings.Builder
	builder.Grow(len(value))
	for _, character := range value {
		if character == '\u0130' {
			// Ruby's full case mapping turns U+0130 into "i" plus a combining dot.
			builder.WriteString("i-")
			continue
		}
		character = unicode.ToLower(character)
		if character >= 'a' && character <= 'z' || character >= '0' && character <= '9' {
			builder.WriteRune(character)
		} else {
			builder.WriteByte('-')
		}
	}
	return builder.String()
}
