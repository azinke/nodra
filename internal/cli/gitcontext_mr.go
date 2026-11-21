package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/azinke/nodra/pkg/engine"
)

const maxGitChangedPaths = 100_000

type localMRBranch struct {
	name, ref, sha string
}

// localMRRef accepts actual local branches or remote-tracking branches, never
// tags, revision expressions, or hosted merge-request identifiers.
func localMRRef(ctx context.Context, dir, name string) (localMRBranch, error) {
	if name == "" || len(name) > 1024 || strings.IndexByte(name, 0) >= 0 {
		return localMRBranch{}, errors.New("MR branch ref must be non-empty, NUL-free, and at most 1024 bytes")
	}
	candidates := []string{name}
	if !strings.HasPrefix(name, "refs/") {
		candidates = []string{"refs/heads/" + name, "refs/remotes/" + name, "refs/remotes/origin/" + name}
	}
	var result localMRBranch
	for _, ref := range candidates {
		branch, ok := strings.CutPrefix(ref, "refs/heads/")
		if !ok {
			remote, remoteOK := strings.CutPrefix(ref, "refs/remotes/")
			if !remoteOK {
				continue
			}
			_, branch, ok = strings.Cut(remote, "/")
			if !ok || branch == "HEAD" {
				continue
			}
		}
		if _, err := localContextGit(ctx, dir, "check-ref-format", ref); err != nil {
			continue
		}
		output, err := localContextGit(ctx, dir, "show-ref", "--verify", "--hash", ref)
		if err != nil {
			continue
		}
		sha, err := localContextGit(ctx, dir, "rev-parse", "--verify", "--quiet", "--end-of-options", strings.TrimSpace(output)+"^{commit}")
		if err != nil {
			continue
		}
		sha = strings.TrimSpace(sha)
		if result.ref != "" && result.sha != sha {
			return localMRBranch{}, fmt.Errorf("MR branch ref %q is ambiguous; use a full refs/heads/ or refs/remotes/ ref", name)
		}
		if result.ref == "" {
			result = localMRBranch{name: branch, ref: ref, sha: sha}
		}
	}
	if result.ref == "" {
		return result, fmt.Errorf("MR branch ref %q does not resolve to a local branch or remote-tracking branch", name)
	}
	return result, nil
}

func localMRContext(ctx context.Context, request gitContextRequest, targetRef string, invocation engine.InvocationContext) (map[string]string, engine.InvocationContext, error) {
	ctx, cancel := context.WithTimeout(ctx, gitContextTimeout)
	defer cancel()
	sourceRef := request.ref
	if !request.refKnown {
		output, err := localContextGit(ctx, request.dir, "symbolic-ref", "--quiet", "HEAD")
		if err != nil {
			return nil, invocation, errors.New("--mr requires a checked-out source branch or an explicit --ref")
		}
		sourceRef = strings.TrimSpace(output)
	}
	source, err := localMRRef(ctx, request.dir, sourceRef)
	if err != nil {
		return nil, invocation, fmt.Errorf("--mr source: %w", err)
	}
	target, err := localMRRef(ctx, request.dir, targetRef)
	if err != nil {
		return nil, invocation, fmt.Errorf("--mr target: %w", err)
	}
	if request.sha != "" {
		output, err := localContextGit(ctx, request.dir, "rev-parse", "--verify", "--quiet", "--end-of-options", request.sha+"^{commit}")
		if err != nil {
			return nil, invocation, fmt.Errorf("--mr source commit: %w", err)
		}
		source.sha = strings.TrimSpace(output)
	}
	base, err := localContextGit(ctx, request.dir, "merge-base", source.sha, target.sha)
	if err != nil {
		return nil, invocation, fmt.Errorf("--mr requires local source and target history with a merge base: %w", err)
	}
	base = strings.TrimSpace(base)
	request.ref, request.refKnown, request.kind, request.sha, request.mergeRequest = source.name, true, "branch", source.sha, true
	variables := gitContextVariables(ctx, request)
	if variables["CI_COMMIT_SHA"] != source.sha {
		return nil, invocation, errors.New("--mr could not read source commit metadata from local Git")
	}
	variables["CI_PIPELINE_SOURCE"] = "merge_request_event"
	variables["CI_MERGE_REQUEST_SOURCE_BRANCH_NAME"] = source.name
	variables["CI_MERGE_REQUEST_TARGET_BRANCH_NAME"] = target.name
	variables["CI_MERGE_REQUEST_DIFF_BASE_SHA"] = base
	variables["CI_MERGE_REQUEST_EVENT_TYPE"] = "detached"
	// These two SHAs are empty for GitLab detached MR pipelines.
	variables["CI_MERGE_REQUEST_SOURCE_BRANCH_SHA"] = ""
	variables["CI_MERGE_REQUEST_TARGET_BRANCH_SHA"] = ""
	if invocation.Ref == "" {
		invocation.Ref = source.name
	}
	if invocation.Event == "" {
		invocation.Event = "merge_request_event"
	}
	working, err := localWorkingPaths(ctx, request.dir)
	if err != nil {
		return nil, invocation, fmt.Errorf("--mr working-tree changes: %w", err)
	}
	if invocation.ChangedPaths == nil {
		invocation.ChangedPaths, err = localDiffPaths(ctx, request.dir, base, source.sha, working)
		if err != nil {
			return nil, invocation, err
		}
	}
	targetPaths, err := localDiffPaths(ctx, request.dir, target.sha, source.sha, working)
	if err != nil {
		return nil, invocation, err
	}
	if invocation.ChangesByRef == nil {
		invocation.ChangesByRef = make(map[string][]string)
	}
	for _, alias := range []string{targetRef, target.ref, target.name, "refs/heads/" + target.name} {
		if _, exists := invocation.ChangesByRef[alias]; !exists {
			invocation.ChangesByRef[alias] = targetPaths
		}
	}
	return variables, invocation, nil
}

func localWorkingPaths(ctx context.Context, dir string) ([]string, error) {
	var paths []string
	for _, args := range [][]string{
		{"diff", "--no-ext-diff", "--name-only", "--no-renames", "-z", "HEAD", "--"},
		{"diff", "--no-ext-diff", "--name-only", "--no-renames", "-z", "--"},
		{"diff", "--no-ext-diff", "--cached", "--name-only", "--no-renames", "-z", "--"},
		{"ls-files", "--others", "--exclude-standard", "-z"},
	} {
		output, err := localContextGit(ctx, dir, args...)
		if err != nil {
			return nil, err
		}
		paths, err = appendGitPaths(paths, output)
		if err != nil {
			return nil, err
		}
	}
	return paths, nil
}

func localDiffPaths(ctx context.Context, dir, base, source string, working []string) ([]string, error) {
	output, err := localContextGit(ctx, dir, "diff", "--no-ext-diff", "--name-only", "--no-renames", "-z", base, source, "--")
	if err != nil {
		return nil, fmt.Errorf("--mr committed changes: %w", err)
	}
	return appendGitPaths(slices.Clone(working), output)
}

func appendGitPaths(paths []string, output string) ([]string, error) {
	if paths == nil {
		paths = []string{}
	}
	if output != "" && !strings.HasSuffix(output, "\x00") {
		return nil, errors.New("local Git returned an incomplete NUL-delimited path list")
	}
	for _, name := range strings.Split(strings.TrimSuffix(output, "\x00"), "\x00") {
		if name != "" {
			paths = append(paths, name)
		}
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)
	if len(paths) > maxGitChangedPaths {
		return nil, errors.New("local Git changes exceed the path limit")
	}
	return paths, nil
}
