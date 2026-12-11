package gitlab

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/pathglob"
	"github.com/azinke/nodra/pkg/workflow"
)

const (
	maxCaches            = 4
	maxCacheKeyFiles     = 2
	maxCacheFallbackKeys = 5
	cacheKeyHashLength   = 40
	defaultCacheKey      = "default"
)

var (
	artifactKeywords = set("paths", "exclude", "when", "untracked", "reports", "name", "expire_in", "expose_as", "public", "access")
	cacheKeywords    = set("key", "paths", "policy", "when", "fallback_keys", "untracked", "unprotect")
	cacheKeyKeywords = set("files", "files_commits", "prefix")
)

// artifactOutput lowers job artifacts, retaining opaque reports separately
// from ordinary output selection and dotenv variable injection.
func artifactOutput(value any, environment map[string]string) (*workflow.ArtifactSpec, []string, error) {
	if value == nil {
		return nil, nil, nil
	}
	config := configMap(value)
	if config == nil {
		return nil, nil, errors.New("artifacts must be a mapping")
	}
	for key := range config {
		if !artifactKeywords[key] {
			return nil, nil, fmt.Errorf("artifacts keyword %q is not supported", key)
		}
	}
	untracked, err := untrackedValue(config["untracked"], "artifacts")
	if err != nil {
		return nil, nil, err
	}
	spec, err := artifactMetadata(config, environment)
	if err != nil {
		return nil, nil, err
	}
	paths, err := workspacePatterns(config["paths"], "artifacts:paths", environment)
	if err != nil {
		return nil, nil, err
	}
	exclude, err := workspacePatterns(config["exclude"], "artifacts:exclude", environment)
	if err != nil {
		return nil, nil, err
	}
	when, err := uploadCondition(config["when"], "artifacts:when")
	if err != nil {
		return nil, nil, err
	}
	spec.Untracked = untracked
	if len(paths) == 0 && len(spec.DotenvReports) == 0 && len(spec.Reports) == 0 && !spec.Untracked {
		return nil, nil, nil
	}
	spec.Paths, spec.Exclude, spec.When = paths, exclude, when
	return spec, nil, nil
}

// linkArtifacts selects the artifact producers a job downloads using GitLab
// rules: earlier-stage jobs by default, needed jobs (unless
// needs:artifacts is false) with needs, narrowed by dependencies. Every
// dependency declaring artifact paths qualifies: the engine starts a job only
// after all of its planned dependencies finished, and absent or unpublished
// producers (optional needs, skipped or failed jobs) are omitted at runtime.
// Jobs declaring dotenv reports also provide variables to their consumers.
func linkArtifacts(
	job *workflow.Job,
	raw map[string]any,
	needsPresent bool,
	noArtifacts map[string]bool,
	included []workflow.Job,
	baseIDs map[string]string,
	rawJobs map[string]map[string]any,
) error {
	ordered := make(map[string]bool, len(job.Dependencies))
	for _, dependency := range job.Dependencies {
		ordered[dependency.JobID] = true
	}
	var allowed map[string]bool
	if value, exists := raw["dependencies"]; exists {
		names, ok := value.([]any)
		if !ok {
			return errors.New("dependencies must be a list of job names")
		}
		allowed = make(map[string]bool, len(names))
		for _, item := range names {
			name, ok := item.(string)
			if !ok || name == "" {
				return errors.New("dependencies entries must be job names")
			}
			if _, defined := rawJobs[name]; (!defined || strings.HasPrefix(name, ".")) && baseIDs[name] == "" {
				return fmt.Errorf("dependencies refers to undefined job %q", name)
			}
			for _, candidate := range included {
				if candidate.ID != name && baseIDs[candidate.ID] != name {
					continue
				}
				if !ordered[candidate.ID] {
					if needsPresent {
						return fmt.Errorf("dependency %q must also be listed in needs", candidate.ID)
					}
					return fmt.Errorf("dependency %q must belong to an earlier stage", candidate.ID)
				}
				allowed[candidate.ID] = true
			}
		}
	}

	stageOrder := make(map[string]int, len(included))
	for _, candidate := range included {
		if candidate.Artifacts != nil &&
			(len(candidate.Artifacts.Paths) > 0 || candidate.Artifacts.Untracked || len(candidate.Artifacts.DotenvReports) > 0) &&
			candidate.Group != nil {
			stageOrder[candidate.ID] = candidate.Group.Order
		}
	}
	var producers []string
	for _, dependency := range job.Dependencies {
		if noArtifacts[dependency.JobID] ||
			(allowed != nil && !allowed[dependency.JobID]) {
			continue
		}
		if _, produces := stageOrder[dependency.JobID]; produces {
			producers = append(producers, dependency.JobID)
		}
	}
	if len(producers) == 0 {
		return nil
	}
	// Later stages are materialized last so their files win, as in GitLab.
	sort.SliceStable(producers, func(i, j int) bool { return stageOrder[producers[i]] < stageOrder[producers[j]] })
	if _, err := artifact.NewInput(producers); err != nil {
		return fmt.Errorf("artifact downloads: %w; restrict them with dependencies", err)
	}
	if job.Artifacts == nil {
		job.Artifacts = &workflow.ArtifactSpec{}
	}
	for _, producer := range producers {
		for _, candidate := range included {
			if candidate.ID == producer && candidate.Artifacts != nil {
				job.Artifacts.DotenvInputs = append(job.Artifacts.DotenvInputs, candidate.Artifacts.DotenvReports...)
				break
			}
		}
	}
	job.Artifacts.Producers = producers
	return nil
}

// cacheSpecs lowers a cache mapping or a list of up to four cache mappings.
// Entries without paths cache nothing, as in GitLab, and are dropped.
func cacheSpecs(value any, environment map[string]string, files fs.FS) ([]workflow.CacheSpec, error) {
	if value == nil {
		return nil, nil
	}
	var entries []any
	switch typed := value.(type) {
	case map[string]any:
		entries = []any{typed}
	case []any:
		entries = typed
	default:
		return nil, errors.New("cache must be a mapping or a list of mappings")
	}
	if len(entries) > maxCaches {
		return nil, fmt.Errorf("cache lists must contain at most %d caches", maxCaches)
	}
	var specs []workflow.CacheSpec
	for _, entry := range entries {
		config := configMap(entry)
		if config == nil {
			return nil, errors.New("cache entries must be mappings")
		}
		spec, err := cacheSpec(config, environment, files)
		if err != nil {
			return nil, err
		}
		if len(spec.Paths) > 0 || spec.Untracked {
			specs = append(specs, spec)
		}
	}
	return specs, nil
}

func cacheSpec(config map[string]any, environment map[string]string, files fs.FS) (workflow.CacheSpec, error) {
	for key := range config {
		if !cacheKeywords[key] {
			return workflow.CacheSpec{}, fmt.Errorf("cache keyword %q is not supported", key)
		}
	}
	untracked, err := untrackedValue(config["untracked"], "cache")
	if err != nil {
		return workflow.CacheSpec{}, err
	}
	if raw, exists := config["unprotect"]; exists {
		if _, ok := raw.(bool); !ok {
			return workflow.CacheSpec{}, errors.New("cache:unprotect must be a boolean")
		}
	}
	paths, err := workspacePatterns(config["paths"], "cache:paths", environment)
	if err != nil {
		return workflow.CacheSpec{}, err
	}
	key, err := cacheKey(config["key"], environment, files)
	if err != nil {
		return workflow.CacheSpec{}, err
	}
	fallbacks, err := stringList(config["fallback_keys"], "cache:fallback_keys")
	if err != nil {
		return workflow.CacheSpec{}, err
	}
	if len(fallbacks) > maxCacheFallbackKeys {
		return workflow.CacheSpec{}, fmt.Errorf("cache:fallback_keys must contain at most %d keys", maxCacheFallbackKeys)
	}
	var fallbackKeys []string
	for _, fallback := range fallbacks {
		key, err := validCacheKey(fallback, environment)
		if err != nil {
			return workflow.CacheSpec{}, err
		}
		if key != "" {
			fallbackKeys = append(fallbackKeys, key)
		}
	}
	policy := workflow.CachePullPush
	if raw, exists := config["policy"]; exists {
		text, ok := raw.(string)
		if !ok {
			return workflow.CacheSpec{}, errors.New("cache:policy must be pull, push, or pull-push")
		}
		if text, err = expandStringBounded(text, environment); err != nil {
			return workflow.CacheSpec{}, err
		}
		policy = workflow.CachePolicy(text)
		if policy != workflow.CachePull && policy != workflow.CachePush && policy != workflow.CachePullPush {
			return workflow.CacheSpec{}, fmt.Errorf("cache:policy %q must be pull, push, or pull-push", text)
		}
	}
	when, err := uploadCondition(config["when"], "cache:when")
	if err != nil {
		return workflow.CacheSpec{}, err
	}
	if when == "" {
		when = artifact.OnSuccess
	}
	return workflow.CacheSpec{Key: key, FallbackKeys: fallbackKeys, Paths: paths, Policy: policy, When: when, Untracked: untracked}, nil
}

// cacheKey resolves content-based files keys and source-history files_commits
// keys. History is supplied by the caller, never by executing Git here.
func cacheKey(value any, environment map[string]string, files fs.FS) (string, error) {
	switch key := value.(type) {
	case nil:
		return defaultCacheKey, nil
	case string:
		if key == "" {
			return defaultCacheKey, nil
		}
		expanded, err := validCacheKey(key, environment)
		if expanded == "" && err == nil {
			expanded = defaultCacheKey
		}
		return expanded, err
	case map[string]any:
		for name := range key {
			if !cacheKeyKeywords[name] {
				return "", fmt.Errorf("cache:key keyword %q is not supported", name)
			}
		}
		field := "files"
		if _, exists := key["files_commits"]; exists {
			field = "files_commits"
			if _, exists := key["files"]; exists {
				return "", errors.New("cache:key cannot combine files and files_commits")
			}
		}
		names, err := stringList(key[field], "cache:key:"+field)
		if err != nil {
			return "", err
		}
		if len(names) == 0 || len(names) > maxCacheKeyFiles {
			return "", fmt.Errorf("cache:key:%s must list between 1 and %d files", field, maxCacheKeyFiles)
		}
		var hash string
		if field == "files_commits" {
			hash, err = hashCacheKeyCommits(files, names)
		} else {
			hash, err = hashCacheKeyFiles(files, names)
		}
		if err != nil {
			return "", err
		}
		if raw, exists := key["prefix"]; exists {
			prefix, ok := raw.(string)
			if !ok {
				return "", errors.New("cache:key:prefix must be a string")
			}
			if prefix != "" {
				hash = prefix + "-" + hash
			}
		}
		return validCacheKey(hash, environment)
	default:
		return "", errors.New("cache:key must be a string or a mapping with files or files_commits")
	}
}

func hashCacheKeyCommits(files fs.FS, names []string) (string, error) {
	paths := make([]string, 0, len(names))
	for _, name := range names {
		clean := path.Clean(strings.TrimPrefix(name, workflow.WorkspacePlaceholder+"/"))
		if !fs.ValidPath(clean) || clean == "." {
			return "", fmt.Errorf("cache:key:files_commits entry %q must be a relative path inside the workspace", name)
		}
		paths = append(paths, clean)
	}
	history, ok := files.(interface {
		cacheFileCommits([]string) ([]string, error)
	})
	if !ok {
		return "", errors.New("cache:key:files_commits requires a source Git-history callback")
	}
	commits, err := history.cacheFileCommits(paths)
	if err != nil {
		return "", fmt.Errorf("cache:key:files_commits: %w", err)
	}
	if len(commits) == 0 {
		return defaultCacheKey, nil
	}
	digest := sha1.New()
	for _, commit := range commits {
		if len(commit) != 40 && len(commit) != 64 {
			return "", errors.New("cache:key:files_commits history returned an invalid commit SHA")
		}
		if _, err := hex.DecodeString(commit); err != nil {
			return "", errors.New("cache:key:files_commits history returned an invalid commit SHA")
		}
		io.WriteString(digest, commit)
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// hashCacheKeyFiles returns a content digest of the existing regular files
// among names, or the default key when none exist.
func hashCacheKeyFiles(files fs.FS, names []string) (string, error) {
	digest := sha256.New()
	found := false
	for _, name := range names {
		clean := path.Clean(strings.TrimPrefix(name, workflow.WorkspacePlaceholder+"/"))
		if !fs.ValidPath(clean) || clean == "." {
			return "", fmt.Errorf("cache:key:files entry %q must be a relative path inside the workspace", name)
		}
		info, err := fs.Stat(files, clean)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("inspect cache:key:files entry %q: %w", name, err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		file, err := files.Open(clean)
		if err != nil {
			return "", fmt.Errorf("open cache:key:files entry %q: %w", name, err)
		}
		fmt.Fprintf(digest, "%s\x00%d\x00", clean, info.Size())
		_, readErr := io.Copy(digest, file)
		if err := errors.Join(readErr, file.Close()); err != nil {
			return "", fmt.Errorf("read cache:key:files entry %q: %w", name, err)
		}
		found = true
	}
	if !found {
		return defaultCacheKey, nil
	}
	return hex.EncodeToString(digest.Sum(nil))[:cacheKeyHashLength], nil
}

// validCacheKey rejects keys GitLab rejects as written, then expands
// variables and replaces path separators they introduce (such as a branch
// name in $CI_COMMIT_REF_NAME), as GitLab accepts those keys. A key that
// expands to nothing yields "" so callers can apply their default.
func validCacheKey(key string, environment map[string]string) (string, error) {
	lower := strings.ToLower(key)
	if strings.Contains(key, "/") || strings.Contains(lower, "%2f") || strings.Trim(strings.ReplaceAll(lower, "%2e", "."), ".") == "" {
		return "", fmt.Errorf("cache key %q must be non-empty, must not contain / or %%2F, and must not consist only of dots", key)
	}
	expanded, err := expandStringBounded(key, environment)
	if err != nil {
		return "", err
	}
	expanded = strings.NewReplacer("/", "-", "\\", "-").Replace(strings.TrimSpace(expanded))
	if expanded == "" {
		return "", nil
	}
	if !workflow.ValidCacheKey(expanded) {
		return "", fmt.Errorf("cache key %q expands to %q, which must be non-empty, at most 255 bytes, NUL-free, and not . or ..", key, expanded)
	}
	return expanded, nil
}

// workspacePatterns expands variables in a list of workspace path patterns.
// A leading $CI_PROJECT_DIR/ or ./ is dropped as patterns are workspace-relative.
func workspacePatterns(value any, field string, environment map[string]string) ([]string, error) {
	items, err := stringList(value, field)
	if err != nil {
		return nil, err
	}
	patterns := make([]string, 0, len(items))
	for _, item := range items {
		pattern, err := expandStringBounded(item, environment)
		if err != nil {
			return nil, err
		}
		for _, root := range []string{workflow.WorkspacePlaceholder, environment["CI_PROJECT_DIR"]} {
			if root != "" {
				pattern = strings.TrimPrefix(pattern, strings.TrimSuffix(root, "/")+"/")
			}
		}
		for strings.HasPrefix(pattern, "./") {
			pattern = strings.TrimLeft(pattern[2:], "/")
		}
		if _, err := pathglob.Compile(pattern); err != nil {
			return nil, fmt.Errorf("%s pattern %q: %w", field, item, err)
		}
		patterns = append(patterns, pattern)
	}
	return patterns, nil
}

func uploadCondition(value any, field string) (artifact.When, error) {
	if value == nil {
		return "", nil
	}
	text, _ := value.(string)
	switch when := artifact.When(text); when {
	case artifact.OnSuccess, artifact.OnFailure, artifact.Always:
		return when, nil
	default:
		return "", fmt.Errorf("%s must be on_success, on_failure, or always", field)
	}
}

func untrackedValue(value any, field string) (bool, error) {
	if value == nil {
		return false, nil
	}
	untracked, ok := value.(bool)
	if !ok {
		return false, fmt.Errorf("%s:untracked must be a boolean", field)
	}
	return untracked, nil
}
