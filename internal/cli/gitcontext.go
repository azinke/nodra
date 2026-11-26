package cli

import (
	"bytes"
	"context"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/azinke/nodra/pkg/engine"
)

// beforeSHA is GitLab's CI_COMMIT_BEFORE_SHA sentinel for pipelines without a
// push "before" commit; it stays 40 zeros even in SHA-256 repositories.
const beforeSHA = "0000000000000000000000000000000000000000"

// maxCommitMessageBytes matches GitLab's default CI commit-message size limit.
const maxCommitMessageBytes = 100_000

// gitContextTimeout bounds the whole derivation so a slow repository (for
// example a partial clone that would fetch missing objects) cannot stall loads.
const gitContextTimeout = 10 * time.Second

// gitRepositoryEnv lists inherited variables that would make git inspect a
// repository other than the one containing the project directory, as happens
// when nod runs from a Git hook.
var gitRepositoryEnv = map[string]bool{
	"GIT_DIR": true, "GIT_WORK_TREE": true, "GIT_INDEX_FILE": true, "GIT_COMMON_DIR": true,
	"GIT_OBJECT_DIRECTORY": true, "GIT_ALTERNATE_OBJECT_DIRECTORIES": true, "GIT_NAMESPACE": true,
	"GIT_PREFIX": true,
}

var tagSignaturePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?s)-----BEGIN PGP SIGNATURE-----(.*)-----END PGP SIGNATURE-----`),
	regexp.MustCompile(`(?s)-----BEGIN PGP MESSAGE-----(.*)-----END PGP MESSAGE-----`),
	regexp.MustCompile(`(?s)-----BEGIN SSH SIGNATURE-----(.*)-----END SSH SIGNATURE-----`),
	regexp.MustCompile(`(?s)-----BEGIN SIGNED MESSAGE-----(.*)-----END SIGNED MESSAGE-----`),
}

// gitContextRequest describes the pipeline whose commit context is derived.
type gitContextRequest struct {
	dir string
	// ref is the caller's ref name when refKnown; it is never replaced.
	ref      string
	refKnown bool
	// kind restricts an explicit ref to "branch" or "tag" when the caller
	// already supplied CI_COMMIT_BRANCH or CI_COMMIT_TAG.
	kind         string
	mergeRequest bool
	// sha is a caller-supplied CI_COMMIT_SHA; commit metadata then describes
	// that commit rather than the ref's or HEAD's.
	sha string
	// project is a caller-supplied CI_PROJECT_PATH when projectKnown; it
	// replaces the origin remote as the source of project variables.
	project      string
	projectKnown bool
}

// newGitContextRequest reads the caller-supplied pipeline identity so that Git
// deduction never pairs it with contradicting values taken from HEAD.
func newGitContextRequest(dir string, supplied map[string]string, invocation engine.InvocationContext) gitContextRequest {
	request := gitContextRequest{dir: dir, sha: supplied["CI_COMMIT_SHA"]}
	request.project, request.projectKnown = supplied["CI_PROJECT_PATH"]
	event, ok := supplied["CI_PIPELINE_SOURCE"]
	if !ok {
		event = invocation.Event
	}
	request.mergeRequest = event == "merge_request_event"
	if tag := supplied["CI_COMMIT_TAG"]; tag != "" && !request.mergeRequest {
		request.kind, request.ref, request.refKnown = "tag", tag, true
	} else if branch := supplied["CI_COMMIT_BRANCH"]; branch != "" || request.mergeRequest {
		request.kind = "branch"
		if branch != "" {
			request.ref, request.refKnown = branch, true
		}
	}
	if invocation.Ref != "" {
		request.ref, request.refKnown = invocation.Ref, true
	}
	if ref, ok := supplied["CI_COMMIT_REF_NAME"]; ok {
		request.ref, request.refKnown = ref, true
	}
	return request
}

// gitContextVariables derives GitLab commit variables and a default pipeline
// source from the Git repository containing request.dir. An explicit ref is
// never replaced: its commit is read
// from the exactly matching local branch or tag, and nothing commit-specific is
// derived when that ref is missing or ambiguous. Without an explicit ref, HEAD's
// branch (or its only tag when detached) supplies the ref. Merge-request
// pipelines get neither CI_COMMIT_BRANCH nor CI_COMMIT_TAG, as in GitLab.
// A supplied CI_COMMIT_SHA selects the commit described by the metadata; HEAD
// then supplies a ref only when it is that commit.
// Outside a repository, or when git is unavailable, the result is empty.
func gitContextVariables(ctx context.Context, request gitContextRequest) map[string]string {
	ctx, cancel := context.WithTimeout(ctx, gitContextTimeout)
	defer cancel()
	env := gitContextEnvironment()
	git := func(args ...string) (string, bool) {
		var stdout bytes.Buffer
		command := exec.CommandContext(ctx, "git", append([]string{"-C", request.dir}, args...)...)
		command.Env = env
		command.Stdout = &stdout
		if command.Run() != nil {
			return "", false
		}
		return stdout.String(), true
	}
	peel := func(object string) (string, bool) {
		output, ok := git("rev-parse", "--verify", "--quiet", "--end-of-options", object+"^{commit}")
		return strings.TrimSpace(output), ok
	}
	// exactRef resolves only an existing ref, so revision expressions such as
	// "main~1" never masquerade as branch or tag names.
	exactRef := func(name string) (string, bool) {
		output, ok := git("show-ref", "--verify", "--hash", name)
		if !ok {
			return "", false
		}
		return peel(strings.TrimSpace(output))
	}
	variables := make(map[string]string)
	if _, ok := git("rev-parse", "--git-dir"); ok {
		variables["CI_PIPELINE_SOURCE"] = "push"
	}
	if head, ok := git("symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"); ok {
		if branch, found := strings.CutPrefix(strings.TrimSpace(head), "refs/remotes/origin/"); found && branch != "" {
			variables["CI_DEFAULT_BRANCH"] = branch
		}
	}
	project := request.project
	if !request.projectKnown {
		if origin, ok := git("config", "--get", "remote.origin.url"); ok {
			project = originProjectPath(origin)
		}
	}
	for key, value := range projectVariables(project) {
		variables[key] = value
	}
	pinned := ""
	if request.sha != "" {
		var ok bool
		if pinned, ok = peel(request.sha); !ok {
			if request.refKnown && request.ref != "" {
				variables["CI_COMMIT_REF_NAME"] = request.ref
			}
			return variables
		}
	}
	ref, kind, commit := request.ref, "", ""
	if request.refKnown && ref == "" {
		if pinned == "" {
			return variables
		}
		commit = pinned
	} else if request.refKnown {
		variables["CI_COMMIT_REF_NAME"] = ref
		branch, isBranch := "", false
		if request.kind != "tag" {
			branch, isBranch = exactRef("refs/heads/" + ref)
		}
		tag, isTag := "", false
		if request.kind != "branch" {
			tag, isTag = exactRef("refs/tags/" + ref)
		}
		switch {
		case isBranch && !isTag:
			commit, kind = branch, "branch"
		case isTag && !isBranch:
			commit, kind = tag, "tag"
		case pinned == "":
			return variables
		}
		if pinned != "" {
			commit = pinned
		}
	} else {
		head, ok := peel("HEAD")
		if !ok && pinned == "" {
			return variables
		}
		commit = head
		if pinned != "" {
			commit = pinned
		}
		ref, kind = headRef(git, request.kind, commit == head)
		if ref != "" {
			variables["CI_COMMIT_REF_NAME"] = ref
		}
	}
	raw, ok := git("cat-file", "commit", commit)
	if !ok {
		return variables
	}
	variables["CI_COMMIT_SHA"] = commit
	variables["CI_COMMIT_SHORT_SHA"] = commit[:min(8, len(commit))]
	variables["CI_COMMIT_BEFORE_SHA"] = beforeSHA
	switch {
	case request.mergeRequest:
	case kind == "branch":
		variables["CI_COMMIT_BRANCH"] = ref
	case kind == "tag":
		variables["CI_COMMIT_TAG"] = ref
		message := ""
		if object, ok := git("cat-file", "-t", "refs/tags/"+ref); ok && strings.TrimSpace(object) == "tag" {
			if tag, ok := git("cat-file", "tag", "refs/tags/"+ref); ok {
				_, message, _ = strings.Cut(tag, "\n\n")
			}
		}
		for _, pattern := range tagSignaturePatterns {
			message = pattern.ReplaceAllLiteralString(message, "")
		}
		variables["CI_COMMIT_TAG_MESSAGE"] = message
	}
	header, message, _ := strings.Cut(raw, "\n\n")
	for _, line := range strings.Split(header, "\n") {
		if author, found := strings.CutPrefix(line, "author "); found {
			if end := strings.LastIndex(author, "> "); end >= 0 {
				variables["CI_COMMIT_AUTHOR"] = author[:end+1]
			}
		} else if committer, found := strings.CutPrefix(line, "committer "); found {
			if end := strings.LastIndex(committer, "> "); end >= 0 {
				if timestamp, ok := gitTimestamp(committer[end+2:]); ok {
					variables["CI_COMMIT_TIMESTAMP"] = timestamp
				}
			}
		}
	}
	for key, value := range commitMessageVariables(message) {
		variables[key] = value
	}
	return variables
}

// projectVariableNames lists the project identity variables derived from a
// project path.
var projectVariableNames = []string{"CI_PROJECT_PATH", "CI_PROJECT_NAMESPACE", "CI_PROJECT_ROOT_NAMESPACE", "CI_PROJECT_NAME"}

// originProjectPath returns the GROUP/PROJECT path of a Git remote URL in URL
// form (https://host/group/project.git) or scp-like form
// (git@host:group/project.git). Local paths, file URLs, and paths without a
// namespace yield "".
func originProjectPath(remote string) string {
	remote = strings.TrimSpace(remote)
	var path string
	if strings.Contains(remote, "://") {
		parsed, err := url.Parse(remote)
		if err != nil || parsed.Host == "" || strings.EqualFold(parsed.Scheme, "file") {
			return ""
		}
		path = parsed.Path
	} else {
		// Git treats "host:path" as scp-like only when no slash precedes the
		// first colon; a single-letter host is a Windows drive.
		host, rest, found := strings.Cut(remote, ":")
		if !found || strings.Contains(host, "/") {
			return ""
		}
		if host = host[strings.LastIndex(host, "@")+1:]; len(host) <= 1 {
			return ""
		}
		path = rest
	}
	path = strings.Trim(path, "/")
	path = strings.TrimSuffix(path, ".git")
	path = strings.TrimSuffix(path, "/")
	if len(path) > 1024 || !remoteProjectPath.MatchString(path) {
		return ""
	}
	for segment := range strings.SplitSeq(path, "/") {
		if segment == "." || segment == ".." {
			return ""
		}
	}
	return path
}

// projectVariables derives GitLab's project identity variables from a
// GROUP/PROJECT path; an empty path yields none.
func projectVariables(project string) map[string]string {
	index := strings.LastIndex(project, "/")
	if index <= 0 {
		return nil
	}
	root, _, _ := strings.Cut(project, "/")
	return map[string]string{
		"CI_PROJECT_PATH": project, "CI_PROJECT_NAMESPACE": project[:index],
		"CI_PROJECT_ROOT_NAMESPACE": root, "CI_PROJECT_NAME": project[index+1:],
	}
}

// headRef returns HEAD's branch, or its only tag when detached, unless the
// described commit is not HEAD. for-each-ref is used instead of "git tag"
// because porcelain output follows user settings such as column.ui.
func headRef(git func(...string) (string, bool), restrict string, isHead bool) (string, string) {
	if !isHead {
		return "", ""
	}
	if name, ok := git("symbolic-ref", "--quiet", "HEAD"); ok {
		if branch, found := strings.CutPrefix(strings.TrimSpace(name), "refs/heads/"); found {
			return branch, "branch"
		}
		return "", ""
	}
	if restrict == "branch" {
		return "", ""
	}
	tags, ok := git("for-each-ref", "--points-at=HEAD", "--format=%(refname:strip=2)", "refs/tags")
	if names := strings.Split(strings.TrimSuffix(tags, "\n"), "\n"); ok && len(names) == 1 && names[0] != "" {
		return names[0], "tag"
	}
	return "", ""
}

// gitTimestamp formats a Git "<seconds> <+hhmm>" date like Ruby's
// Time#xmlschema after GitLab's strptime("%s %z"): the commit's offset is
// kept, "-0000" becomes "Z", and an unusable offset falls back to UTC.
func gitTimestamp(value string) (string, bool) {
	fields := strings.Fields(value)
	if len(fields) == 0 {
		return "", false
	}
	seconds, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return "", false
	}
	instant := time.Unix(seconds, 0).UTC()
	if len(fields) < 2 || fields[1] == "-0000" {
		return instant.Format("2006-01-02T15:04:05Z"), true
	}
	zone, err := time.Parse("-0700", fields[1])
	if err != nil {
		return instant.Format("2006-01-02T15:04:05Z"), true
	}
	_, offset := zone.Zone()
	return instant.In(time.FixedZone("", offset)).Format("2006-01-02T15:04:05-07:00"), true
}

// commitMessageVariables mirrors GitLab's Commit#full_title, Commit#description,
// and the CI builder's byte truncation of message fields.
func commitMessageVariables(message string) map[string]string {
	const noMessage = "No commit message"
	blank := strings.TrimSpace(message) == ""
	title, description := noMessage, noMessage
	if !blank {
		title, _, _ = strings.Cut(message, "\n")
		title, _, _ = strings.Cut(title, "\r")
	}
	switch {
	case utf8.RuneCountInString(title) >= 100:
		description = message
	case !blank:
		description = ""
		if _, rest, found := strings.Cut(message, "\n"); found {
			description = strings.TrimSuffix(strings.TrimSuffix(rest, "\n"), "\r")
		}
	}
	truncated := len(message) > maxCommitMessageBytes
	if truncated {
		message = truncateBytes(message)
		title = truncateBytes(title)
		description = truncateBytes(description)
	}
	return map[string]string{
		"CI_COMMIT_MESSAGE":              message,
		"CI_COMMIT_MESSAGE_IS_TRUNCATED": strconv.FormatBool(truncated),
		"CI_COMMIT_TITLE":                title,
		"CI_COMMIT_DESCRIPTION":          description,
	}
}

func truncateBytes(value string) string {
	if len(value) > maxCommitMessageBytes {
		return value[:maxCommitMessageBytes]
	}
	return value
}
