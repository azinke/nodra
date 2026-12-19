// Package workspace gives every CI job attempt a private, disposable copy of
// the project tree so concurrent jobs never observe each other's writes.
//
// Layout under the scratch root:
//
//	<root>/.nod-workspaces            marks the root as owned by this package
//	<root>/<runID>/lease              locked while the run is active in a process
//	<root>/<runID>/seed/              run snapshot, materialized once per run
//	<root>/<runID>/<job>-a<n>-<rand>/ attempt workspace copied from the seed
//	<root>/<runID>/<attempt>.kept     marker for a workspace kept after failure
package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/azinke/nodra/internal/filelock"
	"github.com/azinke/nodra/internal/privatefs"
	"github.com/azinke/nodra/pkg/engine"
)

// Seed selects how the run snapshot is materialized from the source tree.
type Seed string

const (
	// SeedCopy copies the whole source tree, including .git.
	SeedCopy Seed = "copy"
	// SeedGit copies tracked and untracked, non-ignored files reported by git.
	SeedGit Seed = "git"
	// SeedEmpty starts every attempt from an empty directory.
	SeedEmpty Seed = "empty"
)

const (
	rootMarker = ".nod-workspaces"
	leaseName  = "lease"
	// containersMark is the lease content of runs that may use containers.
	containersMark = "containers\n"
	seedName       = "seed"
	keptSuffix     = ".kept"
	maxJobName     = 40
	maxRunID       = 128
	maxLeaseBytes  = 64 << 10
	leaseTimeout   = 2 * time.Second
	leaseRetry     = 10 * time.Millisecond
)

var _ engine.WorkspaceProvider = (*Manager)(nil)

// ParseSeed parses a seed mode name. An empty name selects SeedCopy.
func ParseSeed(value string) (Seed, error) {
	switch seed := Seed(value); seed {
	case "":
		return SeedCopy, nil
	case SeedCopy, SeedGit, SeedEmpty:
		return seed, nil
	}
	return "", fmt.Errorf("unknown workspace seed %q (want %s, %s or %s)", value, SeedCopy, SeedGit, SeedEmpty)
}

// Options configures a Manager.
type Options struct {
	// Root is the private scratch root, created with mode 0700 if missing.
	Root string
	// Source is the absolute path of the project tree to seed from.
	Source string
	// Seed selects the seed mode; the zero value means SeedCopy.
	Seed Seed
	// KeepOnFailure keeps workspaces of failed attempts for inspection.
	KeepOnFailure bool
	// Exclude lists absolute host paths that are never copied into seeds.
	Exclude []string
	// Containers records that attempts may run in containers, so pruning
	// first removes them (see PruneOptions.BeforeRemove).
	Containers bool
	// DeferredSources allocates empty attempts and materializes their source
	// snapshot only when PrepareSources is called, after pre-source hooks.
	DeferredSources bool
	// ContainerGitSeed filters deferred container attempts using the run's Git
	// selection while preserving the full snapshot for non-container attempts.
	// It requires SeedCopy and DeferredSources.
	ContainerGitSeed bool
}

// Manager provides isolated attempt workspaces. It is safe for concurrent use.
type Manager struct {
	options Options

	setup    sync.Once
	setupErr error
	source   string
	exclude  map[string]struct{}

	mu   sync.Mutex
	runs map[string]*run
}

type run struct {
	dir string
	// ctx scopes seeding to the run rather than to the triggering attempt;
	// Finish cancels it.
	ctx    context.Context
	cancel context.CancelFunc
	// done is closed once start has set err and lease.
	done             chan struct{}
	err              error
	lease            *os.File
	containerInclude func(string, bool) bool
	containerGitErr  error
	containerNonGit  bool

	mu         sync.Mutex
	started    bool
	finished   bool
	sources    map[string]*sourceMaterialization
	containers bool
	runtimes   map[string]bool
}

type sourceMaterialization struct {
	path string
	once sync.Once
	err  error
}

// New validates options without touching the filesystem. The scratch root is
// created and verified by the first Prepare.
func New(options Options) (*Manager, error) {
	seed, err := ParseSeed(string(options.Seed))
	if err != nil {
		return nil, err
	}
	options.Seed = seed
	if options.DeferredSources && seed == SeedEmpty {
		return nil, errors.New("deferred source materialization requires a copy or git seed")
	}
	if options.ContainerGitSeed && (seed != SeedCopy || !options.DeferredSources) {
		return nil, errors.New("container git seed requires a copy seed and deferred sources")
	}
	if !filepath.IsAbs(options.Root) {
		return nil, fmt.Errorf("workspace root %q must be absolute", options.Root)
	}
	options.Root = filepath.Clean(options.Root)
	if seed != SeedEmpty && !filepath.IsAbs(options.Source) {
		return nil, fmt.Errorf("workspace source %q must be absolute", options.Source)
	}
	options.Exclude = append([]string{options.Root}, options.Exclude...)
	for i, path := range options.Exclude {
		if !filepath.IsAbs(path) {
			return nil, fmt.Errorf("workspace exclude %q must be absolute", path)
		}
		options.Exclude[i] = filepath.Clean(path)
	}
	return &Manager{options: options, runs: map[string]*run{}}, nil
}

// initialize prepares the scratch root and resolves the source and exclusions.
func (m *Manager) initialize() error {
	if err := privateRoot(m.options.Root); err != nil {
		return err
	}
	if m.options.Seed != SeedEmpty {
		source, err := filepath.EvalSymlinks(m.options.Source)
		if err != nil {
			return fmt.Errorf("resolve workspace source: %w", err)
		}
		info, err := os.Stat(source)
		if err != nil {
			return fmt.Errorf("inspect workspace source: %w", err)
		}
		if !info.IsDir() {
			return fmt.Errorf("workspace source %s is not a directory", source)
		}
		root, err := filepath.EvalSymlinks(m.options.Root)
		if err != nil {
			return fmt.Errorf("resolve workspace root: %w", err)
		}
		if within(root, source) {
			return fmt.Errorf("workspace source %s must not be inside the workspace root %s", source, root)
		}
		m.source = source
	}
	m.exclude = map[string]struct{}{}
	for _, path := range m.options.Exclude {
		m.exclude[path] = struct{}{}
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			m.exclude[resolved] = struct{}{}
		}
	}
	return nil
}

// within reports whether path is dir or lies beneath it.
func within(dir, path string) bool {
	relative, err := filepath.Rel(dir, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// privateRoot creates the scratch root, or adopts an existing one only when it
// is empty or already marked, so pruning never touches unrelated directories.
func privateRoot(root string) error {
	if err := os.MkdirAll(root, 0700); err != nil {
		return fmt.Errorf("create workspace root: %w", err)
	}
	if err := markRoot(root); err != nil {
		return err
	}
	info, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("inspect workspace root: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("workspace root %s must be a directory, not a symlink or file", root)
	}
	file, err := os.Open(root)
	if err != nil {
		return fmt.Errorf("open workspace root: %w", err)
	}
	err = privatefs.Check(file, true)
	if errors.Is(err, errors.ErrUnsupported) {
		err = nil // best-effort where privacy cannot be verified
	}
	return errors.Join(err, file.Close())
}

func markRoot(root string) error {
	marker := filepath.Join(root, rootMarker)
	if info, err := os.Lstat(marker); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("workspace root marker %s must be a regular file", marker)
		}
		return nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("inspect workspace root: %w", err)
	}
	if len(entries) != 0 {
		return fmt.Errorf("workspace root %s is not empty and was not created by nod; choose another scratch root", root)
	}
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		return fmt.Errorf("mark workspace root: %w", err)
	}
	return nil
}

// Prepare creates a fresh workspace owned exclusively by the attempt.
func (m *Manager) Prepare(ctx context.Context, identity engine.JobIdentity) (engine.Workspace, error) {
	if !validRunID(identity.RunID) {
		return nil, fmt.Errorf("invalid run ID %q", identity.RunID)
	}
	m.setup.Do(func() { m.setupErr = m.initialize() })
	if m.setupErr != nil {
		return nil, m.setupErr
	}
	m.mu.Lock()
	r := m.runs[identity.RunID]
	if r == nil {
		r = &run{dir: filepath.Join(m.options.Root, identity.RunID), done: make(chan struct{}), sources: make(map[string]*sourceMaterialization)}
		r.ctx, r.cancel = context.WithCancel(context.WithoutCancel(ctx))
		m.runs[identity.RunID] = r
	}
	m.mu.Unlock()

	r.mu.Lock()
	if r.finished {
		r.mu.Unlock()
		return nil, fmt.Errorf("run %s is already finished", identity.RunID)
	}
	if !r.started {
		r.started = true
		go func() {
			defer close(r.done)
			r.err = m.start(r.ctx, r)
		}()
	}
	r.mu.Unlock()
	// A canceled attempt stops waiting; Finish then cancels the shared seeding.
	select {
	case <-r.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if r.err != nil {
		return nil, r.err
	}

	prefix := fmt.Sprintf("%s-a%d-", sanitize(identity.JobID), identity.Attempt)
	path, err := os.MkdirTemp(r.dir, prefix)
	if err != nil {
		return nil, fmt.Errorf("create workspace: %w", err)
	}
	if m.options.Seed != SeedEmpty && !m.options.DeferredSources {
		if err := copyTree(ctx, filepath.Join(r.dir, seedName), path, nil, nil); err != nil {
			return nil, errors.Join(fmt.Errorf("populate workspace: %w", err), removeAll(path))
		}
	}
	if m.options.DeferredSources {
		r.mu.Lock()
		if _, exists := r.sources[identity.AttemptID()]; exists {
			r.mu.Unlock()
			return nil, errors.Join(errors.New("attempt workspace already exists"), removeAll(path))
		}
		r.sources[identity.AttemptID()] = &sourceMaterialization{path: path}
		r.mu.Unlock()
	}
	return &workspace{path: path, keep: m.options.KeepOnFailure, run: r}, nil
}

// PrepareSources materializes the run's source snapshot into its allocated
// attempt. Existing hook-created paths are never followed or overwritten.
func (m *Manager) PrepareSources(ctx context.Context, invocation engine.JobInvocation, output engine.JobOutput) error {
	if !m.options.DeferredSources {
		return errors.New("workspace manager does not defer source materialization")
	}
	m.mu.Lock()
	r := m.runs[invocation.Identity.RunID]
	m.mu.Unlock()
	if r == nil {
		return errors.New("source materialization requires an allocated attempt workspace")
	}
	r.mu.Lock()
	pending := r.sources[invocation.Identity.AttemptID()]
	finished := r.finished
	r.mu.Unlock()
	if finished || pending == nil || pending.path != invocation.Workspace {
		return errors.New("source materialization does not match an active attempt workspace")
	}
	pending.once.Do(func() {
		var include func(string, bool) bool
		if m.options.ContainerGitSeed && invocation.ContainerWorkspace {
			if r.containerGitErr != nil {
				pending.err = fmt.Errorf("select container workspace sources: %w", r.containerGitErr)
				return
			}
			if r.containerNonGit {
				if output.Diagnostics != nil {
					const warning = "warning: source is not a Git repository; copying the full workspace\n"
					n, err := io.WriteString(output.Diagnostics, warning)
					if err == nil && n != len(warning) {
						err = io.ErrShortWrite
					}
					if err != nil {
						pending.err = fmt.Errorf("write workspace warning: %w", err)
						return
					}
				}
			} else {
				include = r.containerInclude
			}
		}
		info, err := os.Lstat(pending.path)
		if err != nil {
			pending.err = fmt.Errorf("inspect source workspace: %w", err)
			return
		}
		if !info.IsDir() {
			pending.err = errors.New("source workspace must be a directory, not a symlink")
			return
		}
		if err := copyTree(ctx, filepath.Join(r.dir, seedName), pending.path, nil, include); err != nil {
			pending.err = fmt.Errorf("materialize attempt sources (hook-created paths must not conflict): %w", err)
		}
	})
	return pending.err
}

// start leases the run directory and materializes its seed.
func (m *Manager) start(ctx context.Context, r *run) error {
	lease, err := acquireLease(ctx, r.dir)
	if err != nil {
		return err
	}
	r.lease = lease
	if lease != nil && m.options.Containers {
		if _, err := lease.WriteAt([]byte(containersMark), 0); err != nil {
			return fmt.Errorf("record run containers: %w", err)
		}
		r.containers = true
	}
	if m.options.Seed == SeedEmpty {
		return nil
	}
	seed := filepath.Join(r.dir, seedName)
	if err := removeAll(seed); err != nil {
		return fmt.Errorf("reset workspace seed: %w", err)
	}
	if err := os.Mkdir(seed, 0700); err != nil {
		return fmt.Errorf("create workspace seed: %w", err)
	}
	var include func(string, bool) bool
	if m.options.Seed == SeedGit {
		if include, err = gitFiles(ctx, m.source); err != nil {
			return err
		}
	}
	if m.options.ContainerGitSeed {
		r.containerNonGit, r.containerGitErr = gitNonRepository(ctx, m.source)
		if r.containerGitErr == nil && !r.containerNonGit {
			r.containerInclude, r.containerGitErr = gitFilesWithMetadata(ctx, m.source)
		}
	}
	if err := copyTree(ctx, m.source, seed, m.exclude, include); err != nil {
		return fmt.Errorf("seed workspace from %s: %w", m.source, err)
	}
	return nil
}

// Finish removes run-scoped resources. Kept attempt workspaces survive until
// pruned. Finishing an unknown run is a no-op.
func (m *Manager) Finish(_ context.Context, runID string) error {
	m.mu.Lock()
	r := m.runs[runID]
	delete(m.runs, runID)
	m.mu.Unlock()
	if r == nil {
		return nil
	}
	r.mu.Lock()
	r.finished = true
	started := r.started
	r.mu.Unlock()
	r.cancel()
	if !started {
		return nil
	}
	<-r.done
	// Only clean up a directory this process owns.
	if r.lease == nil && r.err != nil {
		return nil
	}
	err := removeAll(filepath.Join(r.dir, seedName))
	return errors.Join(err, removeIfIdle(r.dir, r.lease))
}

// removeIfIdle removes a run directory that holds nothing but its lease, and
// closes lease. On Unix the lease is unlinked while still locked so no other
// process can lock it in between; Windows cannot delete an open file, and
// another holder keeps it from being deleted there.
func removeIfIdle(dir string, lease *os.File) (err error) {
	release := func() error {
		if lease == nil {
			return nil
		}
		file := lease
		lease = nil
		return file.Close()
	}
	defer func() { err = errors.Join(err, release()) }()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != leaseName {
			return nil
		}
	}
	if runtime.GOOS == "windows" {
		if err := release(); err != nil {
			return err
		}
	}
	if err := os.Remove(filepath.Join(dir, leaseName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Remove(dir)
}

type workspace struct {
	path string
	keep bool
	run  *run

	mu       sync.Mutex
	released bool
	kept     bool
}

func (w *workspace) Path() string { return w.path }

func (w *workspace) RecordContainerRuntime(runtime engine.ContainerRuntime) error {
	if !filepath.IsAbs(runtime.Path) || strings.ContainsAny(runtime.Path, "\x00\r\n") {
		return errors.New("container runtime path must be absolute and contain no controls")
	}
	record, err := json.Marshal(runtime)
	if err != nil {
		return fmt.Errorf("encode container runtime: %w", err)
	}
	key := string(record)
	r := w.run
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finished || r.lease == nil {
		return errors.New("cannot record a container runtime without an active run lease")
	}
	if r.runtimes[key] {
		return nil
	}
	info, err := r.lease.Stat()
	if err != nil {
		return fmt.Errorf("inspect workspace lease: %w", err)
	}
	marker := ""
	if !r.containers {
		if info.Size() != 0 {
			return errors.New("unexpected workspace lease contents")
		}
		marker = containersMark
	}
	data := []byte(marker + key + "\n")
	if info.Size()+int64(len(data)) > maxLeaseBytes {
		return errors.New("container runtime records exceed workspace lease size limit")
	}
	if _, err := r.lease.WriteAt(data, info.Size()); err != nil {
		return fmt.Errorf("record container runtime: %w", err)
	}
	if err := r.lease.Sync(); err != nil {
		return fmt.Errorf("sync container runtime record: %w", err)
	}
	r.containers = true
	if r.runtimes == nil {
		r.runtimes = make(map[string]bool)
	}
	r.runtimes[key] = true
	return nil
}

// Release removes the workspace, or keeps it when the attempt failed and the
// manager keeps failures. Repeated calls return the first result.
func (w *workspace) Release(_ context.Context, failed bool) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.released {
		return w.kept, nil
	}
	if failed && w.keep {
		marker := w.path + keptSuffix
		if err := os.WriteFile(marker, nil, 0600); err != nil {
			return false, fmt.Errorf("mark kept workspace: %w", err)
		}
		now := time.Now()
		if err := os.Chtimes(marker, now, now); err != nil {
			return false, fmt.Errorf("mark kept workspace: %w", err)
		}
		w.released, w.kept = true, true
		return true, nil
	}
	if err := removeAll(w.path); err != nil {
		return false, fmt.Errorf("remove workspace: %w", err)
	}
	w.released = true
	return false, nil
}

// acquireLease creates the run directory and exclusively locks its lease file.
// Platforms without file locking get a nil lease; locking is best-effort there.
func acquireLease(ctx context.Context, dir string) (*os.File, error) {
	deadline := time.Now().Add(leaseTimeout)
	for {
		if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("create run directory: %w", err)
		}
		if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
			return nil, fmt.Errorf("run directory %s must be a directory", dir)
		}
		lease, held, err := lockLease(dir, true)
		if err != nil || held {
			return lease, err
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("run directory %s is in use by another process", dir)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(leaseRetry):
		}
	}
}

// lockLease tries to lock dir's lease file without waiting. held reports
// whether the caller owns the run; lease is nil when locking is unsupported.
// Without create, a missing lease means dir is not a run and is not held.
func lockLease(dir string, create bool) (lease *os.File, held bool, err error) {
	path := filepath.Join(dir, leaseName)
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("lease %s must be a regular file", path)
	}
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE
	}
	file, err := os.OpenFile(path, flags, 0600)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil // not a run, or pruned concurrently
	}
	if err != nil {
		return nil, false, fmt.Errorf("open lease: %w", err)
	}
	locked, err := filelock.Try(file)
	if err != nil {
		return nil, true, file.Close()
	}
	if !locked {
		return nil, false, file.Close()
	}
	// A concurrent prune may have unlinked the file we locked.
	current, statErr := os.Lstat(path)
	opened, openErr := file.Stat()
	if statErr != nil || openErr != nil || !os.SameFile(current, opened) {
		return nil, false, file.Close()
	}
	return file, true, nil
}

func validRunID(id string) bool {
	if id == "" || len(id) > maxRunID {
		return false
	}
	for _, char := range id {
		if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '-') {
			return false
		}
	}
	return true
}

func sanitize(jobID string) string {
	name := []rune(jobID)
	if len(name) > maxJobName {
		name = name[:maxJobName]
	}
	for i, char := range name {
		if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '.' || char == '_' || char == '-') {
			name[i] = '_'
		}
	}
	if len(name) == 0 {
		return "job"
	}
	return string(name)
}
