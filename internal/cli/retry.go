package cli

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/azinke/nodra/internal/cli/logs"
	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/pkg/engine"
	gitlabfrontend "github.com/azinke/nodra/pkg/frontend/gitlab"
	"github.com/azinke/nodra/pkg/storage"
	"github.com/azinke/nodra/pkg/workflow"
	"gopkg.in/yaml.v3"
)

type retryFingerprintInput struct {
	Frontend         string
	MappedWorkspaces map[string]string       `json:",omitempty"`
	ProjectArtifacts *projectArtifactConfig  `json:",omitempty"`
	RuntimeVariables *variableSourceIdentity `json:",omitempty"`
	WorkflowIdentity string
	SourceDigest     string
	WorkspaceDigest  string
	RunnerDigest     string
	Sources          []engine.Source
	Plan             engine.PlanSnapshot
	ExecutionPlan    json.RawMessage
	Environment      map[string]string
	BaseEnvironment  map[string]string
	Predefined       map[string]string
	Inputs           map[string]any
	JobInputs        map[string]map[string]any
	Context          engine.InvocationContext
	Runners          *runnerConfig
	Grants           []engine.SecretGrant
	ChildGrants      map[string][]engine.SecretGrant
	SecretMappings   map[string]string
	SecurityOptions  []string
	Shell            string
	Settings         struct {
		Backend                  string
		Isolation                string
		WorkspaceSeed            string
		ContainerGitSeed         bool `json:",omitempty"`
		Concurrency              int
		GracePeriod              string
		Pages                    bool
		Offline                  bool
		NoGitContext             bool
		SecretProvider           string
		StorageRoot              string
		ScratchRoot              string
		ArtifactMaxFiles         int
		ArtifactMaxFileSize      int64
		ArtifactMaxTotalSize     int64
		GitLabMaxInputs          int
		GitLabMaxExtendsDepth    int `json:",omitempty"`
		GitLabMaxSourceFiles     int `json:",omitempty"`
		GitLabAllowDuplicateKeys bool
		PagesMaxSiteSize         int64
		CacheMaxSize             int64 `json:",omitempty"`
	}
}

func executionFingerprint(
	ctx context.Context,
	store storage.Store,
	scope string,
	frontend string,
	workflowIdentity string,
	file string,
	loaded engine.LoadResult,
	plan *engine.Plan,
	environment, predefined map[string]string,
	baseEnvironment map[string]string,
	inputs map[string]any,
	jobInputs map[string]map[string]any,
	invocation engine.InvocationContext,
	runners *runnerConfig,
	grants []engine.SecretGrant,
	childGrants map[string][]engine.SecretGrant,
	runID string,
	shell string,
	runnerFile string,
	workspaceHash string,
	securityOptions []string,
	s settings.Settings,
	mapped map[string]string,
	projectArtifacts *projectArtifactConfig,
	runtimeVariables *variableSourceIdentity,
	publicationEndpoint string,
	containerGitSeed bool,
) (string, error) {
	var sourceDigest string
	if file != "" {
		content, err := os.ReadFile(file)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) || frontend == "json" || frontend == "gitlab" {
				return "", fmt.Errorf("read workflow for retry validation: %w", err)
			}
		} else {
			digest := sha256.Sum256(content)
			sourceDigest = hex.EncodeToString(digest[:])
		}
	}
	runnerDigest, err := sourceFileDigest(runnerFile)
	if err != nil {
		return "", fmt.Errorf("read runner configuration for retry validation: %w", err)
	}

	sources := append([]engine.Source(nil), loaded.Sources...)
	sort.Slice(sources, func(i, j int) bool {
		if sources[i].Identity == sources[j].Identity {
			return sources[i].Digest < sources[j].Digest
		}
		return sources[i].Identity < sources[j].Identity
	})
	executionPlan, err := json.Marshal(planForFingerprint(plan))
	if err != nil {
		return "", fmt.Errorf("encode executable plan for retry validation: %w", err)
	}
	ids := append([]string{runID}, nestedRunIDs(plan)...)
	executionPlan = engine.NormalizeRunIDs(executionPlan, ids)
	grants = sortedGrants(grants)
	childGrants = cloneSortedGrants(childGrants)
	fingerprintInputs, err := retryInputValues(inputs)
	if err != nil {
		return "", fmt.Errorf("encode retry input values: %w", err)
	}
	input := retryFingerprintInput{
		Frontend: frontend, WorkflowIdentity: workflowIdentity,
		RuntimeVariables: runtimeVariables,
		MappedWorkspaces: mapped,
		SourceDigest:     sourceDigest, WorkspaceDigest: workspaceHash, RunnerDigest: runnerDigest,
		Sources: sources, Plan: engine.NewPlanSnapshot(plan),
		ExecutionPlan: executionPlan,
		Environment:   environment, Predefined: predefined, Inputs: fingerprintInputs,
		JobInputs:       jobInputs,
		BaseEnvironment: baseEnvironment,
		Context:         invocation, Runners: runners, Grants: grants, ChildGrants: childGrants,
		SecretMappings: s.SecretEnv, Shell: shell,
		SecurityOptions: append([]string(nil), securityOptions...),
	}

	if projectArtifacts != nil && mayUseProjectArtifacts(input.Plan) {
		input.ProjectArtifacts = projectArtifacts
	}
	normalizeRunIDs(&input.Plan)
	input.Settings.Backend = s.Backend
	input.Settings.Isolation = s.Isolation
	input.Settings.WorkspaceSeed = s.WorkspaceSeed
	input.Settings.ContainerGitSeed = containerGitSeed
	input.Settings.Concurrency = s.Concurrency
	input.Settings.GracePeriod = s.GracePeriod.String()
	input.Settings.Pages = s.Pages
	input.Settings.Offline = s.Offline
	input.Settings.NoGitContext = s.NoGitContext
	input.Settings.SecretProvider = s.SecretProvider
	input.Settings.StorageRoot = s.StorageRoot
	input.Settings.ScratchRoot = s.ScratchRoot
	input.Settings.ArtifactMaxFiles = s.ArtifactMaxFiles
	input.Settings.ArtifactMaxFileSize = s.ArtifactMaxFileSize
	input.Settings.ArtifactMaxTotalSize = s.ArtifactMaxTotalSize
	input.Settings.GitLabMaxInputs = s.GitLabMaxInputs
	if s.GitLabMaxExtendsDepth != gitlabfrontend.DefaultMaxExtendsDepth {
		input.Settings.GitLabMaxExtendsDepth = s.GitLabMaxExtendsDepth
	}
	if s.GitLabMaxSourceFiles != gitlabfrontend.DefaultMaxSourceFiles {
		input.Settings.GitLabMaxSourceFiles = s.GitLabMaxSourceFiles
	}
	input.Settings.GitLabAllowDuplicateKeys = s.GitLabAllowDuplicateKeys
	input.Settings.PagesMaxSiteSize = s.PagesMaxSiteSize
	if s.CacheMaxSize != storage.MaxCacheBytes {
		input.Settings.CacheMaxSize = s.CacheMaxSize
	}
	encoded, err := json.Marshal(input)
	if err != nil {
		return "", fmt.Errorf("encode retry validation data: %w", err)
	}
	if publicationEndpoint != "" {
		encoded = bytes.ReplaceAll(encoded, []byte(publicationEndpoint), []byte("nod:local-publication"))
	}
	key, err := retryFingerprintKey(store, scope)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	if _, err := mac.Write(encoded); err != nil {
		return "", fmt.Errorf("compute retry fingerprint: %w", err)
	}
	return "hmac-sha256:" + hex.EncodeToString(mac.Sum(nil)), nil
}

func retryInputValues(inputs map[string]any) (map[string]any, error) {
	var convert func(any) (any, error)
	convert = func(value any) (any, error) {
		switch value := value.(type) {
		case map[any]any:
			encoded, err := yaml.Marshal(value)
			if err != nil {
				return nil, err
			}
			return struct {
				YAML string `json:"yamlMixedKeyMap"`
			}{YAML: string(encoded)}, nil
		case map[string]any:
			result := make(map[string]any, len(value))
			for key, child := range value {
				converted, err := convert(child)
				if err != nil {
					return nil, err
				}
				result[key] = converted
			}
			return result, nil
		case []any:
			result := make([]any, len(value))
			for i, child := range value {
				converted, err := convert(child)
				if err != nil {
					return nil, err
				}
				result[i] = converted
			}
			return result, nil
		default:
			return value, nil
		}
	}
	if inputs == nil {
		return nil, nil
	}
	result, err := convert(inputs)
	if err != nil {
		return nil, err
	}
	return result.(map[string]any), nil
}

func workspaceDigest(ctx context.Context, root string, excluded ...string) (string, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	excludedRoots := make([]string, 0, len(excluded))
	for _, path := range excluded {
		if path == "" {
			continue
		}
		absolute, err := filepath.Abs(path)
		if err != nil {
			return "", err
		}
		if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
			absolute = resolved
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		excludedRoots = append(excludedRoots, filepath.Clean(absolute))
	}
	hash := sha256.New()
	buffer := make([]byte, 32*1024)
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path != root {
			relative, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			if pathIsWithinAny(path, excludedRoots) {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.IsDir() {
				writeFingerprintPart(hash, filepath.ToSlash(relative))
				writeFingerprintPart(hash, fmt.Sprintf("directory:%o", info.Mode().Perm()))
				return nil
			}
			if info.Mode()&fs.ModeType == fs.ModeSymlink {
				target, err := os.Readlink(path)
				if err != nil {
					return err
				}
				writeFingerprintPart(hash, filepath.ToSlash(relative))
				writeFingerprintPart(hash, "symlink:"+target)
				return nil
			}
			if !info.Mode().IsRegular() {
				return nil
			}
			contentDigest, err := fingerprintFile(ctx, path, info, buffer)
			if err != nil {
				return err
			}
			writeFingerprintPart(hash, filepath.ToSlash(relative))
			writeFingerprintPart(hash, fmt.Sprintf("file:%o", info.Mode().Perm()))
			writeFingerprintPart(hash, contentDigest)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func fingerprintFile(ctx context.Context, path string, expected fs.FileInfo, buffer []byte) (digest string, err error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	before, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !before.Mode().IsRegular() || fileChanged(expected, before) {
		return "", fmt.Errorf("workspace file changed while fingerprinting: %s", path)
	}
	hash := sha256.New()
	if _, err := io.CopyBuffer(hash, contextReader{ctx: ctx, reader: file}, buffer); err != nil {
		return "", err
	}
	after, err := file.Stat()
	if err != nil {
		return "", err
	}
	current, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if fileChanged(before, after) || fileChanged(after, current) {
		return "", fmt.Errorf("workspace file changed while fingerprinting: %s", path)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func fileChanged(before, after fs.FileInfo) bool {
	return !os.SameFile(before, after) || before.Size() != after.Size() ||
		!before.ModTime().Equal(after.ModTime()) || before.Mode() != after.Mode()
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (reader contextReader) Read(p []byte) (int, error) {
	if err := reader.ctx.Err(); err != nil {
		return 0, err
	}
	return reader.reader.Read(p)
}

func pathIsWithinAny(path string, roots []string) bool {
	for _, root := range roots {
		if path == root || strings.HasPrefix(path, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func writeFingerprintPart(hash io.Writer, value string) {
	_, _ = fmt.Fprintf(hash, "%d:", len(value))
	_, _ = io.WriteString(hash, value)
}

func sourceFileDigest(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	content, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:]), nil
}

func sortedGrants(grants []engine.SecretGrant) []engine.SecretGrant {
	result := append([]engine.SecretGrant(nil), grants...)
	sort.Slice(result, func(i, j int) bool {
		left, right := result[i], result[j]
		if left.JobID != right.JobID {
			return left.JobID < right.JobID
		}
		if left.Binding != right.Binding {
			return left.Binding < right.Binding
		}
		if left.Ref.Scope != right.Ref.Scope {
			return left.Ref.Scope < right.Ref.Scope
		}
		return left.Ref.Name < right.Ref.Name
	})
	return result
}

func cloneSortedGrants(grants map[string][]engine.SecretGrant) map[string][]engine.SecretGrant {
	if grants == nil {
		return nil
	}
	result := make(map[string][]engine.SecretGrant, len(grants))
	for trigger, items := range grants {
		result[trigger] = sortedGrants(items)
	}
	return result
}

type fingerprintPlan struct {
	Name      string
	Variables []workflow.VariableDefinition
	Policies  workflow.Policies
	Jobs      []fingerprintJob
}

type fingerprintJob struct {
	Job      workflow.Job
	Backend  string
	Runner   string
	Fallback bool `json:",omitempty"`
	Child    *fingerprintPlan
}

func planForFingerprint(plan *engine.Plan) fingerprintPlan {
	if plan == nil {
		return fingerprintPlan{}
	}
	plannedJobs := plan.Jobs()
	result := fingerprintPlan{
		Name: plan.Name(), Variables: plan.Variables(), Policies: plan.Policies(),
		Jobs: make([]fingerprintJob, 0, len(plannedJobs)),
	}
	for _, planned := range plannedJobs {
		job := planned.Job()
		if job.Trigger != nil {
			trigger := *job.Trigger
			trigger.RunID, trigger.Workflow = "", nil
			job.Trigger = &trigger
		}
		if job.Artifacts != nil {
			for i := range job.Artifacts.Upstream {
				job.Artifacts.Upstream[i].RunID = ""
			}
		}
		item := fingerprintJob{Job: job, Backend: planned.Backend(), Runner: planned.Runner(), Fallback: planned.Fallback()}
		if child := planned.Child(); child != nil {
			childPlan := planForFingerprint(child)
			item.Child = &childPlan
		}
		result.Jobs = append(result.Jobs, item)
	}
	return result
}

func nestedRunIDs(plan *engine.Plan) []string {
	if plan == nil {
		return nil
	}
	var result []string
	for _, planned := range plan.Jobs() {
		if trigger := planned.Job().Trigger; trigger != nil {
			result = append(result, trigger.RunID)
		}
		result = append(result, nestedRunIDs(planned.Child())...)
	}
	return result
}

func mayUseProjectArtifacts(plan engine.PlanSnapshot) bool {
	for _, job := range plan.Jobs {
		if len(job.ProjectArtifacts) != 0 || job.Deferred || job.Child != nil && mayUseProjectArtifacts(*job.Child) {
			return true
		}
	}
	return false
}

func normalizeRunIDs(plan *engine.PlanSnapshot) {
	for i := range plan.Jobs {
		// This live-control field does not change how a foreground retry runs.
		plan.Jobs[i].LinkedEnvironmentStop = false
		// Fallback placement is already captured by the executable plan.
		plan.Jobs[i].RunnerFallback = false
		for j := range plan.Jobs[i].Upstream {
			plan.Jobs[i].Upstream[j].RunID = ""
		}
		if plan.Jobs[i].Child != nil {
			normalizeRunIDs(plan.Jobs[i].Child)
		}
	}
}

func retryFingerprintKey(store storage.Store, scope string) ([]byte, error) {
	scopeDigest := sha256.Sum256([]byte(scope))
	id := hex.EncodeToString(scopeDigest[:])
	readKey := func(record storage.Record) ([]byte, error) {
		var data bytes.Buffer
		if err := store.Read(record, &data); err != nil {
			return nil, fmt.Errorf("read retry fingerprint key: %w", err)
		}
		if data.Len() != sha256.Size {
			return nil, errors.New("stored retry fingerprint key has an invalid size")
		}
		return data.Bytes(), nil
	}
	record, err := store.Lookup("retrykeys", id, time.Time{})
	if err == nil {
		return readKey(record)
	}
	if !errors.Is(err, storage.ErrNotFound) {
		return nil, fmt.Errorf("find retry fingerprint key: %w", err)
	}
	key := make([]byte, sha256.Size)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generate retry fingerprint key: %w", err)
	}
	_, err = storage.Publish(store, storage.Record{
		Version: 1, Kind: "retrykeys", ID: id, Created: time.Now().UTC(),
	}, bytes.NewReader(key))
	if err == nil {
		return key, nil
	}
	// A concurrent invocation may have won the create-only publication.
	record, lookupErr := store.Lookup("retrykeys", id, time.Time{})
	if lookupErr == nil {
		return readKey(record)
	}
	return nil, errors.Join(fmt.Errorf("persist retry fingerprint key: %w", err), lookupErr)
}

func selectRetrySource(
	store storage.Store,
	requested, scope, project, frontend, workflowIdentity, fingerprint string,
	allowSuccessful ...bool,
) (engine.RunSnapshot, error) {
	var record storage.Record
	if requested != "" {
		found, err := store.Lookup("runs", requested, time.Now())
		if err != nil {
			return engine.RunSnapshot{}, fmt.Errorf("find retry source run: %w", err)
		}
		record = found
	} else {
		lister, ok := store.(interface {
			List(string, time.Time) ([]storage.Record, error)
		})
		if !ok {
			return engine.RunSnapshot{}, errors.New("storage does not support listing retry source runs")
		}
		records, err := lister.List("runs", time.Now())
		if err != nil {
			return engine.RunSnapshot{}, fmt.Errorf("list retry source runs: %w", err)
		}
		sort.Slice(records, func(i, j int) bool { return records[i].Created.After(records[j].Created) })
		for _, candidate := range records {
			var metadata logs.RunRecordMetadata
			if err := json.Unmarshal(candidate.Metadata, &metadata); err != nil {
				return engine.RunSnapshot{}, fmt.Errorf("decode retry source metadata %s: %w", candidate.ID, err)
			}
			if metadata.Scope == scope && metadata.Project == project &&
				metadata.Frontend == frontend && metadata.WorkflowIdentity == workflowIdentity {
				record = candidate
				break
			}
		}
		if record.ID == "" {
			return engine.RunSnapshot{}, errors.New("no previous run exists for this workflow; run it once before retrying")
		}
	}
	snapshot, err := readRunSnapshotRecord(store, record)
	if err != nil {
		return engine.RunSnapshot{}, fmt.Errorf("read retry source run %s: %w", record.ID, err)
	}
	if err := validateRetrySource(snapshot, scope, project, frontend, workflowIdentity, fingerprint); err != nil {
		return engine.RunSnapshot{}, err
	}
	if len(allowSuccessful) > 0 && allowSuccessful[0] {
		return snapshot, nil
	}
	for _, job := range snapshot.Result.Jobs {
		if job.Status == engine.StatusFailed || job.Status == engine.StatusManual {
			return snapshot, nil
		}
	}
	return engine.RunSnapshot{}, errors.New("retry source has no failed or manual jobs")
}

func validateRetrySource(snapshot engine.RunSnapshot, scope, project, frontend, workflowIdentity, fingerprint string) error {
	if snapshot.Scope != scope || snapshot.Project != project || snapshot.Frontend != frontend ||
		snapshot.WorkflowIdentity != workflowIdentity {
		return errors.New("retry source belongs to a different workspace or workflow")
	}
	if snapshot.ExecutionFingerprint == "" || snapshot.ExecutionFingerprint != fingerprint {
		return errors.New("retry source workflow or execution context changed; start a fresh run")
	}
	if snapshot.Result == nil {
		return errors.New("latest matching run has not completed; wait or use --retry-from RUN-ID to select a completed run")
	}
	return nil
}

// selectRetrySourceWithApprovals additionally permits an explicitly approved
// manual descendant of a successful trigger. A successful source without such
// a pending approval remains ineligible for ordinary --retry.
func selectRetrySourceWithApprovals(store storage.Store, requested, scope, project, frontend, workflowIdentity, fingerprint string, allowSuccessful bool, approvals []string) (engine.RunSnapshot, error) {
	source, err := selectRetrySource(store, requested, scope, project, frontend, workflowIdentity, fingerprint, true)
	if err != nil {
		return engine.RunSnapshot{}, err
	}
	if allowSuccessful {
		return source, nil
	}
	for _, job := range source.Result.Jobs {
		if job.Status == engine.StatusFailed || job.Status == engine.StatusManual {
			return source, nil
		}
	}
	if len(approvals) == 0 {
		return engine.RunSnapshot{}, errors.New("retry source has no failed or manual jobs")
	}
	state, err := retryState(source, approvals)
	if err != nil {
		return engine.RunSnapshot{}, err
	}
	for _, job := range state.Jobs {
		if job.Status == engine.StatusFailed || job.Status == engine.StatusManual {
			return source, nil
		}
	}
	return engine.RunSnapshot{}, errors.New("retry source has no failed or manual jobs or approved pending child jobs")
}

func retryState(snapshot engine.RunSnapshot, approvals ...[]string) (*engine.RetryState, error) {
	if snapshot.Result == nil || !workflow.ValidRunID(snapshot.ID) {
		return nil, errors.New("retry source has no valid completed result")
	}
	state, err := retryResultState(*snapshot.Result, false)
	if err != nil {
		return nil, err
	}
	if len(approvals) > 0 {
		activateApprovedChildren(state, &snapshot.Plan, approvals[0])
	}
	return state, nil
}

// activateApprovedChildren follows the same exact-name/longest-trigger-prefix
// rule as engine approvals. Only an explicitly approved pending manual job
// activates its enclosing triggers; other successful branches remain reused.
func activateApprovedChildren(state *engine.RetryState, plan *engine.PlanSnapshot, approvals []string) bool {
	byID := make(map[string]int, len(state.Jobs))
	for index, job := range state.Jobs {
		byID[job.JobID] = index
	}
	activated := false
	for _, approval := range approvals {
		if index, exact := byID[approval]; exact {
			activated = activated || state.Jobs[index].Status == engine.StatusManual
			continue
		}
		trigger := ""
		var childPlan *engine.PlanSnapshot
		if plan != nil {
			for _, job := range plan.Jobs {
				if (job.Child != nil || job.Deferred) && strings.HasPrefix(approval, job.ID+"/") && len(job.ID) > len(trigger) {
					trigger, childPlan = job.ID, job.Child
				}
			}
		}
		childState := state.Children[trigger]
		if trigger == "" || childState == nil {
			continue
		}
		childApproval := strings.TrimPrefix(approval, trigger+"/")
		if !activateApprovedChildren(childState, childPlan, []string{childApproval}) {
			continue
		}
		index, exists := byID[trigger]
		if !exists {
			continue
		}
		job := &state.Jobs[index]
		if job.Status == engine.StatusSuccess || job.Status == engine.StatusReused {
			job.Status = engine.StatusFailed // schedule the trigger with its retained child state
			job.Tests = nil
			job.ArtifactsPublished, job.ArtifactRunID, job.Attempt = false, "", 0
		}
		activated = true
	}
	return activated
}

func retryResultState(result engine.RunResult, child bool) (*engine.RetryState, error) {
	if !workflow.ValidRunID(result.ID) {
		return nil, errors.New("retry source has an invalid run identity")
	}
	seen := make(map[string]bool, len(result.Jobs))
	state := &engine.RetryState{SourceRunID: result.ID, Jobs: make([]engine.RetryJob, 0, len(result.Jobs)), Children: make(map[string]*engine.RetryState)}
	if child {
		if result.ExecutionDigest == "" {
			return nil, errors.New("child retry source predates execution validation; start a fresh run")
		}
		state.ExecutionDigest = result.ExecutionDigest
	}
	for _, job := range result.Jobs {
		if seen[job.JobID] {
			return nil, fmt.Errorf("retry source contains duplicate job %q", job.JobID)
		}
		seen[job.JobID] = true
		retryJob := engine.RetryJob{
			JobID: job.JobID, Status: job.Status, AllowedFailure: job.AllowedFailure,
			BlockedReason: job.BlockedReason,
			Attempt:       job.ArtifactAttempt, ArtifactRunID: job.ArtifactRunID,
		}
		if job.Status == engine.StatusSuccess || job.Status == engine.StatusReused {
			retryJob.ArtifactsPublished = job.ArtifactsPublished
		}
		if retryJob.ArtifactsPublished && retryJob.ArtifactRunID == "" {
			return nil, fmt.Errorf("retry source has no artifact provenance for job %q", job.JobID)
		}
		if job.Tests != nil {
			copy := *job.Tests
			copy.Failures = append([]engine.TestFailure(nil), job.Tests.Failures...)
			retryJob.Tests = &copy
		}
		state.Jobs = append(state.Jobs, retryJob)
	}
	// Children are appended when an invocation completes. Attempts of one
	// trigger are serial, so reverse traversal selects its last attempt while
	// preserving independent histories for other triggers.
	for index := len(result.Children) - 1; index >= 0; index-- {
		child := result.Children[index]
		if child.ParentRunID != result.ID || !seen[child.ParentJobID] {
			return nil, errors.New("retry source child has invalid parent provenance")
		}
		if _, selected := state.Children[child.ParentJobID]; selected {
			continue
		}
		childState, err := retryResultState(child, true)
		if err != nil {
			return nil, err
		}
		state.Children[child.ParentJobID] = childState
	}
	return state, nil
}
