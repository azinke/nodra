# Nodra architecture proposal

## Context and goals

Nodra is a Go workflow execution library with a `nod` CLI. Its first CI frontend translates
GitLab configuration, including supported includes, components, merges, inheritance, and
references. Go applications can also construct and execute workflows without YAML, GitLab,
the CLI, or a terminal.

The first implementation slice is the public Go library in `pkg/workflow` and `pkg/engine`.
Phase 2 adds the local backend, a strict neutral JSON frontend, and the shared `nod`
CLI/settings/reporter. See [CLI documentation](cli.md) for implemented commands and
contracts. The bounded GitLab frontend and private content-addressed log storage
are implemented, as are isolated job workspaces with artifact and cache transfer. This
document also describes future architecture, including broader GitLab compatibility.

Target users are developers running CI locally and Go projects embedding workflow execution.
Their main needs are understandable compatibility, reusable workflows, predictable output,
and headless execution without reliance on an OS keyring.

Goals:

- Offer `nod validate`, `nod plan`, and `nod run`, OS-keyring and explicit CI environment secrets.
- Provide configurable, private local storage for cached data, logs, and artifacts.
- Expose a public Go API used by the CLI itself, not an inaccessible `internal` application API.
- Separate CI configuration frontends from execution backends, allowing either to be replaced.
- Support reusable, programmatic Go workflows through the same planner and runner.
- Keep terminal input, rendering, progress, and process exit handling in one CLI frontend.
- Organize code into cohesive package families rather than many packages at repository root.

Non-goals for the initial release:

- Full GitLab compatibility or a hosted CI control plane.
- Dagger engine/API parity, content-addressed execution, or transparent distributed caching.
- Dynamic Go plugins, a DI container, or an arbitrary expression-language framework.
- Sandboxing untrusted code with the local process backend.

## Architecture and terminology

Use a ports-and-adapters architecture with three explicit boundaries:

1. **CI frontend:** translate provider-specific input and invocation context into a workflow.
2. **Library engine:** validate, select, plan, and schedule provider-neutral workflows.
3. **Execution backend:** execute prepared jobs locally, in containers, or through an adapter.

"CI frontend" means a configuration dialect, such as GitLab or a future provider.
"Execution backend" means where/how jobs run, not the CI YAML dialect. A remote CI service
adapter may implement an execution backend only for capabilities it can faithfully support;
submitting an entire provider pipeline is a separate future contract, not a forced fit here.
The "CLI frontend" is the user interface and is independent of both extension axes.

```mermaid
flowchart TD
    CLI[nod: commands, config, UI] --> API[Public engine API]
    CLI --> GL[GitLab CI frontend]
    Other[Other CI frontend] --> WF[Provider-neutral workflow]
    GL --> WF
    Go[Go workflow composition] --> WF
    WF --> API
    API --> Plan[Validation and planning]
    Plan --> Run[Scheduling and lifecycle]
    Run --> Port[Execution backend port]
    Port --> Local[Local process backend]
    Port -. future .-> Container[Container or remote backend]
    CLI --> Keyring[OS-keyring adapter]
    CLI --> Env[Explicit environment secret adapter]
    Keyring --> Secrets[Secret resolver port]
    Env --> Secrets
    Run --> Secrets
    Run --> Store[Injected blob storage port]
    Run --> Events[Structured events and job streams]
    Events --> UI[CLI renderer or caller-owned consumer]
```

Core packages must not import CLI code, a CI provider, keyring implementations, YAML types,
or concrete execution backends. Adapters depend inward. All dependency wiring is explicit,
per engine instance; no global registries or `init()` registration.

## Package and module organization

Start with one Go module and a few cohesive public package families under `pkg/`.
Do not put the library under `internal/`, which would prevent external Go consumers.
The current module path is `github.com/azinke/nodra`; the product remains Nodra and the
future binary is `nod`. Paths below are relative to that module. The module currently
declares Go 1.24 as its minimum supported version.

```text
cmd/nod/main.go                 process entry point; delegates to CLI
internal/cli/                  command parsing, config merge, dependency wiring
internal/cli/ui/               terminal detection, prompts, renderers, progress
pkg/workflow/                  public graph, policies, diagnostics, composition
pkg/engine/                    public Plan/Run API, ports, events, results
pkg/frontend/gitlab/           public GitLab loader and compatibility contract
pkg/frontend/json/             strict phase-2 neutral workflow loader
pkg/frontend/gitlab/internal/  source trees, parsing, semantic passes, resolution
pkg/backend/local/             public local-process execution backend
pkg/secret/                    public reference/value/provider contracts
pkg/secret/keyring/            OS-keyring adapter; CLI wires it explicitly
pkg/secret/env/                explicitly mapped environment secret adapter
pkg/storage/                   blob and record contracts
pkg/storage/local/             private local content-addressed storage adapter
pkg/artifact/                  artifact contracts, collection, manifests over pkg/storage
pkg/cache/                     job cache archives (save/restore) over storage.Cache
pkg/workspace/                 per-attempt isolated workspaces, seeds, lease-based pruning
pkg/transfer/                  engine FileStore adapter: artifacts and caches in a store scope
pkg/pathglob/                  bounded GitLab-style glob matching and file selection
pkg/fsroot/                    os.Root-relative file writes shared by artifacts and caches
```

Add a sibling CI frontend or execution backend only when implementing it. Keep planner,
scheduler, and lifecycle files together in `pkg/engine` until a real cohesion issue warrants
a nested internal package. Put interfaces beside their consumers; avoid generic `utils`,
`common`, and one-package-per-type layouts.

Use a single `go.mod` initially, not a module per package. This keeps coordinated releases
and local development simple. Introduce nested modules only for independently released
adapters or materially conflicting dependency/toolchain requirements, with their own tests
and versions. Public packages define the supported API; private helpers stay internal.
Before v1, document breaking changes; at v1, apply semantic versioning to exported contracts.

## Models, ownership, and semantic lowering

Keep the following representations distinct:

- **Provider source:** YAML nodes, tags, anchors, source locations, and provider expressions.
  Owned by the frontend and never exposed through the common workflow API.
- **Load context:** provider source/ref metadata, changed paths, and permitted compile-time
  variables. Required where provider rules affect which sources are loaded.
- **Workflow:** provider-neutral jobs, typed actions, dependencies, completion policies,
  environment bindings, secret references, capability requirements, and provenance.
- **Plan request:** explicit job selection, dependency closure, concurrency, manual-job
  approvals, and backend bindings. Missing required inputs are diagnostics, not guesses.
- **Execution plan:** validated selected graph and policies, with no processes, open files,
  provider YAML, or resolved secret bytes.
- **Run results/events:** state transitions, attempts, output references, exit statuses,
  cancellation, and infrastructure failures. These are not compilation diagnostics.

The GitLab frontend owns all GitLab expression evaluation and variable expansion phases.
It lowers stage barriers, `needs`, `workflow:rules`, job rules, `when`, and `allow_failure`
into common dependencies and policies. The scheduler must not interpret GitLab keywords.
An ordering dependency is distinct from an artifact-transfer dependency.

Do not reduce every dependency to "all parents must succeed". The common model separates
waiting for predecessors to finish from the outcome predicate: success, failure, or always.
Explicit policies cover allowed failures, manual gates, retries, and canceled predecessors.
The frontend must demonstrate these mappings with fixtures; reject unsupported semantics
rather than approximating them. No provider-specific expression evaluator runs in the engine.

Treat workflows and plans as immutable snapshots: constructors validate and defensively copy
caller-owned slices/maps. Concurrent runs must not mutate shared graphs. Retain source
provenance and transformation origin so diagnostics can identify definitions and uses.
The initial engine is in-memory and single-process; durable resume is not implied.

### Artifact transfer foundation

`pkg/artifact` owns provider-neutral output/input contracts, secure workspace collection,
dotenv parsing, and immutable scoped run/job/attempt manifests. It does not own a storage
directory, temporary-file store, or blob implementation. `PublishWorkspace` streams files
directly through the injected `storage.Store`, then publishes the manifest through the same
store; `Publish` accepts an immutable snapshot source. `Load` returns an indexed manifest
whose concurrent `Copy` operations use the store's verified replay and leases. Manifest
handles need no close; the caller owns the injected store's lifetime.

Linux workspace collection pins one directory and uses `openat2` with
`RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS|RESOLVE_NO_XDEV`, rejecting symlinks, mounts,
multiply-linked files, and non-regular files. Collection supports Linux and fixed local
Windows NTFS volumes; macOS fails closed. The Windows
path is covered by platform tests but has not been validated natively in this environment.
Capture rejects symlinked workspace ancestors; on Windows, writers must also close their
file handles before capture. Producers must stop writing before collection: observed changes
are rejected, but this is not a filesystem point-in-time snapshot against malicious same-UID
writers. File bytes and the owner-executable bit are retained; other modes are not. Collection checks cancellation
between bounded copy operations; a blocked OS filesystem call cannot be interrupted.
Limits are 256 files, 16 MiB per file, and 64 MiB total, not a store-wide disk quota.
Failed publications may leave records that expire after 24 hours and are reclaimed by storage
pruning. The storage root must be trusted and private; scopes partition records but are not
authorization boundaries. Identical artifacts share blobs across scopes, so anyone with direct
blob-store access can test for known contents. A close error after publication may accompany
a committed result. Callers must discard partial output on read errors. The neutral
workflow artifact selection contract requires an ordering dependency (optional or any-of
included, since every planned dependency finishes first) for each selected producer. The bounded
`artifact.ParseDotenv` parser rejects duplicate names and control characters rather than using
GitLab's last duplicate value.

Transfer is engine-integrated through the workspace port (see Execution). A consumer's
`ArtifactSpec.Producers` lists the dependencies whose latest published attempt is
extracted, in declared order, into the consumer's attempt workspace with
`artifact.Materialize`; later producers overwrite earlier files. Producer upload selection uses
the producer's own attempt outcome, not downstream `allow_failure` classification:
`on_success` after a clean exit, `on_failure` after a script failure, `always` for both, and
nothing after a timeout, cancellation, or infrastructure error (as GitLab, `when: always` does
not upload after a timeout). A producer that is skipped, manual, failed without a matching
`when`, or selected no files publishes nothing and does not fail its consumers; a recorded
artifact that cannot be loaded or extracted fails the consumer attempt as a
`runner_system_failure`.

The GitLab loader lowers `artifacts:paths/exclude/when`, `dependencies`, `needs:artifacts`, and
job, `default:`, and legacy top-level `cache`. Same-stage downloads require `needs`; a
`dependencies` entry must be an earlier-stage job or listed in `needs`. Reports, dotenv
propagation, `untracked`, services, archives, and configured artifact expiry remain unsupported.

## GitLab frontend and source resolution

Implement loading as ordered, independently testable passes:

1. Resolve the root source through an injected source resolver.
2. Parse each document, retaining tags, anchors, merge keys, and source marks.
3. Resolve includes/components and inputs using only variables available in that phase.
   Evaluate supported include rules here, detect cycles, and record resolved identities.
4. Apply YAML constructs separately from GitLab merging, inheritance, and `!reference`.
   Capture the exact precedence and expansion order in compatibility fixtures.
5. Evaluate pipeline/job eligibility using explicit invocation context, and lower supported
   dependencies, policies, and runtime bindings into the neutral workflow.
6. Return the workflow, structured diagnostics, and a resolved-source manifest.

Loading is not universally context-independent: GitLab include rules can change the source
graph. A changed load context requires reloading unless a cache key covers all relevant inputs.
Expressions that require job-runtime values remain typed bindings with an explicit resolver,
not raw GitLab expressions leaked into the engine. Defer unsupported runtime forms with an
error diagnostic until a faithful binding contract exists.

Publish a target GitLab version and a supported/partial/unsupported feature matrix.
Unknown execution-affecting syntax is an error by default. Warnings must not authorize
execution with silently changed semantics.

The resolver owns controlled filesystem/network access. Record immutable revisions or content
digests for remote sources; cache by resolved identity and enforce include depth/size limits.
Offline mode permits only local/cached inputs and reports missing dependencies explicitly.
Parsing itself performs no hidden network access. `validate` and `plan` never execute jobs;
they may fetch declared sources unless `--offline` is set.

## Public Go API and custom workflows

The CLI is a consumer of public packages, not the privileged owner of orchestration.
Embedding applications construct options and inject effects directly. The library does not
discover config files, inspect `NOD_*`, open the OS keyring, prompt, or register signal handlers.

Illustrative contracts below belong in `pkg/engine`; referenced types are public contracts
in the indicated package. Exact constructors are finalized during the first implementation.

```go
type Frontend interface {
    Load(ctx context.Context, req LoadRequest) (LoadResult, error)
}

type Options struct {
    Backends    map[string]Backend
    Runners     map[string]RunnerProfile
    Secrets     secret.Provider
    Events      EventSink
    Output      func(context.Context, JobIdentity) (JobOutput, error)
    Workspaces  WorkspaceProvider
    Files       FileStore
    Sources     SourcePreparer
    Deployments DeploymentProvider
}

type EventSink interface {
    Emit(ctx context.Context, event Event) error
}

type Backend interface {
    Check(ctx context.Context, job workflow.Job) ([]workflow.Diagnostic, error)
    Execute(ctx context.Context, job JobInvocation, output JobOutput) (JobResult, error)
}

type Engine interface {
    Plan(ctx context.Context, req PlanRequest) (PlanResult, error)
    Run(ctx context.Context, plan *Plan, opts RunOptions) (RunResult, error)
}
```

`LoadResult` contains a workflow, diagnostics, and resolved-source manifest. Diagnostics
may include source identity and line/column marks when a frontend can preserve them.
`LoadRequest` also carries explicit, provider-neutral invocation context and typed
inputs; repository-dependent source frontends must distinguish unavailable context
from an explicitly empty result. `PlanRequest`
accepts that workflow or one built in Go; it does not require a frontend. `PlanResult`
contains a plan and diagnostics. Error-severity diagnostics mean no executable workflow/plan
is returned. Fatal source, transport, or infrastructure failures use `error`; command failure
is represented by `JobResult` with exit status. A failed run still returns partial results.

The engine constructor takes explicit backend bindings, a secret resolver, optional workspace
and transfer providers, and output/event consumers. No concrete GitLab, keyring, environment,
or storage adapter is necessary for programmatic execution. Missing providers required by
selected jobs fail explicitly rather than silently discarding data.
`engine.New(Options)` validates and copies these bindings. `PlanRequest` names a default
backend and optional per-job overrides; the CLI's `--backend local` sets that default.
Each planned job records its chosen backend name and requirements, not credentials or live
handles. Missing names are diagnostics. `Plan` calls the selected backend's `Check` for each
job; `Run` resolves names against the same engine and rechecks constraints before execution.
`LoadRequest` and `LoadResult` live in `pkg/engine` with the frontend port; a frontend can
depend on these contracts, but the engine never imports a frontend implementation.

`PlanRequest.SecretGrants` explicitly maps each job's logical secret binding to an authorized
`secret.Ref`. References requested by workflows cannot authorize themselves: ungranted
bindings are plan errors. Only trusted flags/user settings or embedding code create grants.
The plan records these references, never their values. The configured secret provider resolves
approved references at execution. Child pipelines do not inherit their parent's grants.

The composition API supports named jobs, dependency references, typed shell actions,
environment/secret bindings, and namespaced sub-workflows. Reject duplicate IDs, dangling
references, and cycles when constructing/planning a workflow. Sub-workflow inclusion rewrites
internal references deterministically while keeping external inputs/outputs explicit.

A Go application can build a reusable build/test sub-workflow, include it under a namespace,
call `Plan`, inspect diagnostics, and call `Run` with a local backend. It need not create
GitLab YAML, a CLI process, or provider metadata. This is the initial Dagger-like composition
goal, not a promise of Dagger's engine or caching semantics.

Initially portable actions are commands executed by a backend. Arbitrary in-process Go
callbacks are deferred: they cannot transparently move to a container or remote worker.
Additional action kinds require typed contracts and explicit backend capability checks.

### Local provider compatibility

Provider compatibility is split into independently checked capabilities rather than treating
accepted YAML as executable support. Informational omissions produce source-marked warnings.
Unavailable execution requirements remain on the neutral job and prevent planning; dropping
an identity, routing, selection, deployment, or publication requirement is not a fallback.

The local extensions retain the existing command action and add ordered named command steps
and typed child workflows. Frontends own provider syntax and child-source resolution. The
engine owns step ordering, job-level retries, cancellation, child ownership, and shared
execution limits. A trigger is not implemented by recursively spawning the CLI. Child jobs
do not inherit secret grants or manual approvals.

Runner profiles bind tags to configured backends, capacity, bounded queue waits, and
controller-supplied workflow restrictions. Matching requires every requested tag; an untagged
job requires an explicit untagged policy when profiles are configured. Profiles are local
execution slots, not a distributed worker protocol or an isolation boundary. Tags are routing
labels, not authorization. Runner limits apply across overlapping runs on the same engine;
separate CLI processes do not share those limits.

Source preparation is separate from workspace allocation. Deferred workspaces start empty;
pre-source hooks run before a `SourcePreparer` materializes the run's source snapshot, followed
by cache/artifact restoration and job execution. The local adapter materializes a local
snapshot; it does not pretend to fetch or check out a remote Git revision. Hook-created paths
must not conflict with source paths. Shared workspaces cannot supply this lifecycle.

Remote GitLab configuration uses an explicitly injected source resolver, independently of
local job execution. Project and component sources retain repository/revision context for
nested includes. Fetching is opt-in, host-scoped, bounded, and digest-recorded; credentials
are neither source identities nor cache content. Offline requests must use cached sources or
fail explicitly. Remote configuration is executable input and must be trusted accordingly.

Environment operations use a deployment-provider port. Local environment state is not a
GitLab deployment record. Release publication, Pages hosting, external identities, and DAST
configuration require real service adapters; producing local files does not satisfy those
capabilities. See the [CLI compatibility contract](cli.md) for precise supported forms.

## Execution and lifecycle

The engine owns dependency readiness, concurrency limits, attempts, retry/allowed-failure
policy, manual approval decisions, cancellation, and aggregate outcome. Define legal state
transitions centrally: created, pending, running, success, failed, skipped, canceled, manual.
Manual jobs without explicit approval stay gated; non-interactive runs never prompt to
change the plan. Required unresolved gates produce an incomplete outcome, not success.
Job state, per-attempt state, and aggregate run outcome are separate enums. Run job states are
pending, running, success, failed, skipped, canceled, and manual. Retrying creates a new
attempt and returns the job to pending; an incomplete run is not a job state.
Define dependency outcome predicates and legal policy transitions before phase 1 exits.

The backend receives a prepared `JobInvocation`: job/attempt identity, action, attempt
workspace path (empty in shared mode, meaning the backend's configured workspace), resolved environment, authorized secret bindings, and timeout. `JobOutput` provides
caller-routed stdout/stderr writers. It must not choose job dependencies, evaluate provider
rules, prompt, or render progress.

`Check` reports unsupported action kinds, images, services, workspace requirements, or other
capabilities before any job starts. `Execute` honors cancellation, terminates its process
tree, waits for cleanup, and reports exit status separately from launch/transport failure.
Retries never happen silently inside an adapter; they are engine policy.
Cancellation is context-driven, not a separate global cancel API. The local backend exposes
a configured termination grace period; after it expires, it forcibly terminates the job.

The initial public library uses this dependency-policy truth table. Each dependency waits
until its predecessor reaches a terminal state; a condition mismatch skips the dependent job.
An absent optional dependency adds no wait or predicate.

| Condition | Predecessor state | Allowed failure | Matches |
| --- | --- | --- | --- |
| `success` | success | either | yes |
| `success` | failed | yes | yes |
| `success` | failed, skipped, canceled, manual | no, or any other state | no |
| `failure` | failed | no | yes |
| `failure` | failed | yes | no |
| `failure` | success, skipped, canceled, manual | either | no |
| `always` | any terminal state, including allowed failure | either | yes |
| any condition | pending or running | either | not ready |

`allowFailure` preserves the job's `failed` state while treating that failure as acceptable
for aggregate run outcome and `success` dependencies. Retries are additional attempts after a
nonzero command exit; backend/infrastructure errors are returned and are not retried. A
manual job runs only when explicitly approved for that run; otherwise it ends in `manual`,
and the aggregate outcome is `incomplete` unless a non-allowed failure takes precedence.
`always` dependencies may proceed after a manual gate; `success` and `failure` do not match it.
Zero concurrency selects `runtime.GOMAXPROCS(0)`; negative concurrency is invalid.

The engine emits lifecycle events synchronously from its scheduler, assigning increasing
per-run sequence numbers. This provides bounded backpressure without an unbounded event queue;
event-sink and output-writer failures cancel active work and are returned. Backends must honor
context cancellation and return after cleanup.

Start with the local backend, which runs with the caller's permissions and is not isolated
from the host. Workspace ownership is explicit: an optional `engine.WorkspaceProvider` port
(`Prepare(identity) Workspace`, `Finish(runID)`) gives every attempt a private directory, and
`Workspace.Release(failed)` removes it or keeps it for inspection. `pkg/workspace` implements
the port: a run snapshot (`copy`, `git`, or `empty` seed) is materialized once under
`<scratch>/<run ID>/`, each attempt receives its own copy, and a lease file locked for the
run's lifetime lets `workspace.Prune` remove only leftovers of runs no longer active in any
process. The user's working tree is only ever a read-only seed source and is never cleaned.

The engine's file-transfer stage wraps each attempt: prepare, restore caches, extract
producer artifacts, execute, publish artifacts and save caches matching the attempt
condition, release. Workspace preparation failures are infrastructure errors; artifact
transfer failures fail only the attempt; cache and cleanup problems become `warning` events
and `run.warning` diagnostics, emitted serially by the scheduler and redacted like output.
The engine decides ordering, conditions, and failure classification but moves files only
through the `engine.FileStore` port (restore/publish artifacts, restore/save a cache key);
`pkg/transfer` implements it with `pkg/artifact`, `pkg/cache`, and `pkg/pathglob` over an
`ExpiringStore` scope, so the engine imports no storage package. Workflows refer to the attempt
directory through the `{{nod.workspace}}` placeholder, which backends bind (`/workspace` in
containers). In isolated mode, command directories must stay inside the workspace. The OCI
backend names and labels containers with their run ID, force-removes them after each attempt,
and only then gives foreign-owned files back to the owner of the mount, which also holds for
rootless runtimes. When removal cannot be confirmed it wraps `engine.ErrWorkspaceBusy`, and the
engine leaves that workspace unreleased. Runs that may use containers record so in their lease
file; `nod workspace prune` removes their containers before their directory and keeps the run
when that cannot be confirmed. Without a provider (shared mode), jobs run in
the configured workspace, nothing is transferred, and planning warns when a job declares
artifacts or caches. With a provider, running jobs that transfer files requires an injected
`FileStore`; a missing one is reported before any job starts.
New backends run the same contract suite, not a forked scheduler.

## CLI frontend and configuration

The binary is `nod`; `cmd/nod/main.go` only establishes process context, invokes the CLI,
and maps its result to an exit code. The CLI layer owns all argument/config parsing,
dependency wiring, confirmations, secret entry, terminal detection, and signal handling.

Proposed command surface:

```text
nod validate [--file PATH] [--frontend gitlab] [--offline]
nod plan [JOB...] [--file PATH] [--backend local] [--format text|json]
nod run [JOB...] [--file PATH] [--backend local] [--concurrency N]
nod config show [--format text|json]
nod config set KEY VALUE
nod secret set NAME [--scope SCOPE]
nod secret list [--scope SCOPE]
nod secret remove NAME [--scope SCOPE]
```

Shared options include `--config PATH`, `--offline`, `--format text|json`, `--quiet`,
`--no-color`, and `--non-interactive`. `--file` chooses CI input, not Nodra settings.
Job selection includes dependency closure; excluding a required dependency is a diagnostic.
Document per-command option applicability instead of accepting and ignoring options.

Load typed, schema-versioned settings with precedence, highest first:

1. Explicit CLI flags, including explicitly supplied zero/false values.
2. Documented `NOD_*` environment variables for non-secret settings.
3. Project `.nod.yaml` in the explicitly selected workspace root (default: current directory).
4. User config under the platform config directory, such as `$XDG_CONFIG_HOME/nod/config.yaml`.
5. Built-in defaults.

`--config PATH` replaces the project settings source; a missing explicit file is an error.
Missing optional default files are fine, but malformed/unknown settings are diagnostics.
Resolve relative paths against their declaring file; flag and environment paths use the
invocation directory. Define overrides per field; lists replace rather than concatenate.
`config show` reports
effective non-secret values and their source, without fetching secrets.

Settings include frontend/file, backend, concurrency, offline mode, output preferences,
storage root, and named secret references, never literal secret values. Project files cannot
grant trust, select a secret provider, override keyring scope, map secret variables, or set
the storage root. Credential access requires caller-approved bindings from flags or user
settings; merely inspecting a repository is safe.

`nod config set storage.root PATH` validates and atomically updates the user configuration;
it never writes project configuration. Its path is stored absolute, resolved from the
invocation directory. `NOD_STORAGE_ROOT` overrides that value for CI and `--storage-root`
overrides both. An empty environment variable is an error, not a request for the default.
The default is a `nod` directory under the platform user-state directory, such as
`$XDG_STATE_HOME/nod`; its resolution and path validation are documented per platform.
Changing the root affects subsequent invocations, does not migrate or delete existing data,
and does not relocate the user configuration or keyring inventory.

### Input, output, and progress contract

Only `internal/cli/ui` manages interactive prompts, password input, color, spinners,
terminal sizing, and human-readable diagnostics. Command handlers return structured outcomes;
they do not each implement a loader or print their own status messages.

- Library modules return diagnostics/results and emit typed events. They never use
  `fmt.Print*`, `os.Stdout`, `os.Stderr`, `os.Exit`, terminal APIs, or prompts.
- Job byte streams are explicit exceptions to "no IO": backends use supplied writers,
  not process-global streams. Source resolvers likewise perform only their declared effects.
- Events carry run/job/attempt IDs, per-run sequence, type, and structured payload.
  Engine-owned dispatch serializes lifecycle events; concurrent byte streams preserve
  per-stream ordering but have no promised cross-stream total order.
- Bounded output delivery uses backpressure, not unlimited buffers or silent drops.
  Consumers must honor cancellation; sink/writer failures cancel the run and surface an error.
  A sink returning the caller's context error during caller cancellation does not replace the
  run's canceled outcome with an infrastructure failure. Injected backends and consumers must
  be safe for concurrent calls from overlapping runs.
- Text mode sends the command result to stdout and logs/progress/diagnostics to stderr.
  Non-TTY and quiet modes disable progress animation. Quiet still reports failures.
- `--format json` reserves stdout for one versioned result document, including structured
  failures; job output/progress never corrupt it. Logs go to stderr through the UI layer.
- Redirected stdin or `--non-interactive` forbids prompts and fails actionably if input is
  required. Secret bytes are never command-line arguments.

CLI exit codes: 0 successful operation, 1 failed/incomplete workflow, 2 invalid input,
unsupported configuration, or missing secret, 3 infrastructure, source transport, or keyring
access/unavailability failure, and 130 user interruption.
Library results remain typed and independent of these process-level conventions.

## Secrets and trust

OS keyring storage is part of the CLI baseline, not a speculative future capability.
Use platform credential services through an adapter: macOS Keychain, Windows Credential
Manager, and Linux Secret Service. Evaluate maintained existing Go keyring libraries for
platform support, error reporting, headless behavior, and licensing before selecting one;
do not implement platform keyring protocols unnecessarily.
No plaintext file fallback, implicit environment fallback, or keyring-unlock prompt in core.
A locked/unavailable keyring returns an actionable error, especially on headless Linux.

The public secret provider resolves an explicit `(scope, name)` reference with context and
returns a non-printing secret value or a typed not-found/access/unavailable error.
Its read-only contract belongs in `pkg/secret`:

```go
type Ref struct {
    Scope string
    Name  string
}

type Provider interface {
    Resolve(ctx context.Context, ref Ref) (Value, error)
}
```

`Value` keeps bytes private, redacts standard formatting/serialization, and exposes them only
through an explicit reveal method for engine registration and backend injection. This is an
accidental-disclosure guard, not a security boundary against malicious Go code.
The library accepts caller-supplied providers for headless use, including the environment
adapter or an external-vault adapter. Provider selection is deliberate, not a silent fallback
chain. The CLI defaults to keyring; `--secret-provider env` or `NOD_SECRET_PROVIDER=env`
explicitly selects the environment adapter without opening or probing the keyring.
Store/update/delete are keyring-adapter operations used by secret commands, not runner powers.

For the environment provider, each allowed `(scope, name)` is explicitly mapped to an
environment variable name by a trusted user setting or repeatable CLI flag
`--secret-env SCOPE/NAME=ENV_VAR`. Identifiers containing the mapping delimiters are rejected.
The provider reads only mapped variables when resolving an approved reference; it does not
enumerate or automatically expose the process environment. An unset mapped variable is a
typed missing-secret error; a present but empty value is rejected as invalid. Duplicate or
conflicting mappings are errors. Variable names and references are not secret values.
Mappings do not themselves grant a job access: the existing per-job secret-grant contract
still applies. A repeatable `--secret-grant JOB/BINDING=SCOPE/NAME` flag supplies a grant
for planning and execution; reject ambiguous delimiters and conflicting grants. Neither
`validate` nor `plan` reads secret values.

For example, a CI runner can set `CI_JOB_TOKEN` in its environment and invoke:

```text
nod run --secret-provider env --secret-env default/token=CI_JOB_TOKEN \
  --secret-grant build/token=default/token build
```

The variable value is supplied by CI, not as an argument or in `.nod.yaml`. Environment
variables can be visible to the process and its host or inherited by child processes;
operators must use their CI's secret controls and avoid running untrusted jobs with secrets.
The backend must construct child environments from declared bindings, not inherit the entire
CLI process environment, so selecting this provider does not expose unrelated CI variables.
Secret-management commands remain keyring operations and do not write environment variables.

Use service `nod` and a collision-safe encoding of `(scope, name)` for keyring entries.
Default scope is `default`; alternate scopes are explicitly chosen by the user. Names are
non-secret identifiers. Reject empty, control-character, or ambiguous identifiers.
Because keyring APIs do not portably enumerate entries, keep only an identifier inventory
in a separate user-state file for `secret list`, not in settings. Update it atomically during
set/remove; report partial failures. Listing is read-only and describes inventoried names,
not guaranteed current keyring contents. Repeating set/remove repairs partial updates without
displaying values; removing an already absent keyring entry may clear its stale inventory.

`secret set` uses concealed terminal input; non-interactive callers must explicitly opt into
stdin input. Overwrite/removal require confirmation or an explicit confirmation flag.
There is no default command to print stored values. Secret values never appear in flags,
settings, inventory, workflow dumps, plans, diagnostic payloads, or structured events.

Resolve only approved secrets needed by selected jobs, immediately before an attempt.
Pass them only to the backend executing that job, with least-privilege environment/file
injection. Secret files have restrictive permissions and explicit cleanup ownership.
Do not put secrets in command arguments. Go cannot guarantee memory zeroization; minimize
copies and retention without claiming secure erasure.

All job output passes through a shared engine-owned redaction stage before reaching a sink,
writer, or persisted log, including in library use. The engine resolves secrets, registers
their revealed bytes, then wraps caller-provided writers to construct the `JobOutput` passed
to `Execute`. Backends cannot select an unwrapped output route through this contract and must
not include secret bytes in errors or event payloads. Register values before starting the job;
stream matching must handle values split across writes and safely flush buffered tails at
stream close. The engine owns stream finalization, including on failure. Redaction is best effort:
encoded/transformed secrets or malicious scripts can still leak credentials. Treat pipeline
execution as granting code access to the authorized secrets, not as a security sandbox.
Do not execute untrusted repository code with valuable credentials; execution is explicit,
and validation/planning never resolves runtime secrets.

## Local storage, lifecycle, and isolation

The implemented storage slice provides `pkg/storage` blob/record contracts and
`pkg/storage/local`, wired to a CLI log recorder after engine redaction. Attempt
IDs are distinct from content digests; each retry has its own record. Log records
expire 30 days after completion, with lazy cleanup on run/replay and explicit
`nod log prune`. The terminal clears successful job windows and retains failed
job tails, with full output in the F2 viewer or `nod log show ID`. Redacted display
plans and run results share the content-addressed store; `nod graph` resolves
the current plan, and `nod graph RUN-ID` renders a stored execution separately
from normal run output. Jobs run in isolated attempt workspaces by default, with artifact
and cache transfer through the same store (`nod workspace prune` removes leftovers).
See [CLI storage contracts](cli.md#persisted-logs-and-content-storage) for the
implemented layout, permissions, replay, and expiration behavior.

There is one persistence mechanism: logs, run snapshots, artifact files/manifests, and
byte-stream caches all use `storage.Store`. The generic package owns blob and record
operations; `storage/local` is its filesystem implementation. Artifact-specific identities,
path selection, and manifests stay in `artifact`; display-only run snapshot types stay in
`engine`. Neither the storage contract nor its local implementation imports workflow, engine,
or artifact types. Dotenv is an artifact report parser, not a separate persistence mechanism.
Configuration, keyring inventory, and transient terminal-viewer files have separate purposes
and are not content-store records.

Use an injected storage port for source caches, persisted redacted logs, and artifacts.
The CLI wires a local adapter rooted at `storage.root`; embedding applications inject their
own store and the library never discovers a root or environment variable. The local adapter
uses Git-inspired content-addressed immutable blobs, not a Git repository or a dependency on
the Git executable. It stores versioned metadata records separately, scoped by data kind,
workspace identity, and, for logs/artifacts, run and job identity. A digest identifies bytes,
not authorization: record lookup and access checks must not accept a guessed digest alone.

Blob writes stream to a private temporary file, compute SHA-256, and atomically publish a
complete verified blob on the same filesystem; existing blobs are verified before reuse.
Record updates are atomic, and readers see either the old or the complete new record.
Concurrent writers, readers, and garbage collection coordinate with a root-scoped
cross-process lock or equivalent leases so live reads and unpublished writes remain safe;
interrupted writes leave only reclaimable temporary files, never published partial records.
Read failures, corruption, permission errors, and full disks surface explicitly. Cached
source identity includes all relevant inputs and immutable revisions or content digests;
the content digest alone is not a cache key for context-dependent source resolution.
An error syncing a directory after atomic publication may be returned after the record
is already visible; callers must inspect that record before retrying. Verified replay
hashes the complete retained blob before emitting bytes. Consumer copy limits and context
checks do not bound or interrupt that initial verification pass; the private store remains
a trusted boundary, not a defense against arbitrary same-user modifications.

`pkg/storage.Cache` provides bounded byte-stream cache records in a separate namespace.
Callers supply a nonempty stable project/tenant scope, key, and expiry; only a
length-encoded hash of scope and key is stored as the record ID. The hash is not an
authorization mechanism or a way to conceal guessable secrets. Publication and replay
are limited to 64 MiB per payload. Cache blobs contain exactly the source bytes and
deduplicate with logs and artifacts. A generic per-publication record revision, separate
from the content digest, prevents stale updates/replays after same-content replacement.
Existing records without revisions remain readable; their next update assigns a revision.
Updates retain the original expiry and reject changes to it; an expired key can be
conditionally replaced without pruning other records. Concurrent writers can conflict
and need a fresh source to retry. Cache requires the generic `storage.ExpiringStore`
capability for conditional expired-record replacement and a consistent clock. The local
store provides it without cache-specific methods or policies, and checks expiry for every
record kind immediately before publication.
Replay returns a miss separately from storage and corruption errors;
callers must discard partial output on error. Failed publications may leave unreferenced
blobs until storage pruning. `pkg/cache` layers bounded tar archives of workspace files on
top of it: restore validates the whole archive before writing through `os.Root`, and save
retries conflicting concurrent publications.

Create a dedicated managed subdirectory under the configured root with owner-only directory
and file permissions where supported; validate ownership and reject unsafe existing
permissions rather than silently weakening them. On platforms without equivalent POSIX
permissions, enforce an owner-restricted ACL or fail with actionable guidance. Never put
secret values in metadata, filenames, or cache keys. Persist logs only after the shared
redaction stage; redaction is best effort, and logs and artifacts may still contain sensitive
data. The store is not encrypted by default: its root must be on trusted private storage,
and operators are responsible for encryption at rest and CI retention controls. Record
scoping prevents accidental cross-run lookup, not access by untrusted processes running as
the same OS user; the local backend is not a security sandbox.

Storage operations use validated opaque identifiers, never user-supplied paths as internal
paths. Reject traversal, absolute paths, and symlink escapes during artifact import/export;
perform filesystem operations relative to verified directory handles where supported.
Do not follow untrusted links into or out of the managed directory. Export only to an
explicit caller-selected destination with a documented overwrite policy: artifacts and caches
are only written into the attempt's disposable workspace and overwrite existing files there.

Persisted logs and artifact retention are explicit policies; caches are disposable and may
be evicted. Document defaults, size limits, retention, and cleanup commands before enabling
persistence. Garbage collection removes only unreferenced blobs and expired managed records,
under the same lock, and never deletes the configured root or user workspaces. Runs using
ephemeral CI roots can remove those roots through the CI platform after `nod` exits. The CLI
wires persisted logs, run snapshots, artifacts (24-hour retention), and job caches (7 days
after the first save of a key), scoped per workspace path.

## Validation and acceptance criteria

Tests should verify the architecture, not just individual functions:

- GitLab golden fixtures cover phase-specific variable availability, include/component
  resolution, merge precedence, inheritance, references, and diagnostic provenance.
- Semantic lowering fixtures cover stage barriers, `needs`, optional dependencies, rules,
  manual gates, retries, allowed failures, and failure/always paths.
- A separate external Go test module imports public packages, composes a workflow, plans,
  and runs it without CLI, GitLab, terminal, config discovery, or keyring dependencies.
- A minimal test frontend and fake backend use only public contracts, proving extension
  does not require engine edits or provider/backend conditionals.
- Graph/engine tests cover cycles, duplicate IDs, dependency closure, immutable reuse,
  cancellation, event ordering, bounded delivery, and writer/sink errors.
- The public consumer contract is exercised with `go test ./...` and
  `(cd examples/external && go test ./...)`; the latter imports only public packages.
- Backend contract tests cover unsupported capabilities, environment/workspace handling,
  timeout, process-tree cleanup, exit status, and infrastructure failure.
- CLI tests cover config precedence including false/zero, path origins, non-TTY operation,
  JSON stdout purity, exit codes, and absence of prompts during ordinary plan/run.
- Fake-keyring tests cover scoping, overwrite/removal, partial inventory failures, locked
  services, and no plaintext fallback. Optional OS integration tests use disposable entries.
- Headless CLI tests select the environment provider with no keyring access, cover missing,
  empty, duplicate, and ungranted mappings, and verify values never appear in output or plans.
- Storage tests cover root precedence, permissions, concurrent and interrupted writes,
  corruption, traversal/symlink rejection, scoped records, and safe retention/garbage collection.
- Secret tests assert no values in plans/results/errors and redaction across chunk boundaries;
  concurrent-job logs cannot bypass the shared redaction stage.
- Import-boundary checks prevent core-to-CLI/provider/backend dependencies; static checks
  reject process-global output/exit and terminal calls outside their designated layers.

Release acceptance requires all applicable tests above passing, no silent execution of
unsupported syntax/capabilities, and offline fixtures requiring no live CI service.
Use deterministic injected adapters; do not depend on a developer's real credentials.
Measure cancellation against configured grace periods in backend integration tests.

## Implementation sequence and decision gates

Estimates are rough engineering slices for one Go maintainer, not release commitments.
All runtime features must ship with contract tests and directly related documentation.

1. **Public library (1-2 weeks; no prerequisite).** The initial slice is implemented:
   module path, workflow models, policy truth tables, planning, execution lifecycle, and a
   fake-backend external consumer test. Exit: external Go plan/run passes.
2. **Local execution and CLI (1-2 weeks; after 1).** Implemented: cancellation, output routing,
   backend checks, neutral JSON loading through the public frontend port, `nod` commands,
   shared UI/reporting, and settings. Exit: custom workflows run; JSON stays clean.
   Platform limitations and currently available surfaces are documented in [CLI usage](cli.md).
3. **Secrets (implemented; after 2).** Keyring and explicit environment providers, keyring
   commands, engine-owned redaction, and per-job trust bindings are available, alongside
   non-secret runtime environment settings. See [CLI documentation](cli.md) for usage.
4. **GitLab frontend (2-4 weeks; after 1).** Add the subset manifest, resolver, semantic passes,
   and lowering fixtures. Exit: supported YAML plans through the public API.
5. **Integrated release (1-2 weeks; after 2-4).** Wire GitLab into the CLI; add offline fixtures
   and compatibility docs. Exit: GitLab workflows run with correctly routed secrets.
6. **Further adapters (demand-led; after 5).** Implement a real second frontend/backend.
   Exit: contract tests pass without an engine fork.
7. **Managed storage (estimate after design; after 2).** Implement the local blob adapter,
   source cache integration, retention, and typed log/artifact transfer contracts in slices.
   Exit: applicable storage safety and concurrency tests pass; unsupported features fail closed.

Phase 1 proves standalone library value before GitLab breadth. Phases 3 and 4 can proceed
independently after their prerequisites. Never advertise unimplemented compatibility.

### Key decisions and alternatives

- **Neutral workflow plus semantic lowering**, rather than a GitLab-shaped scheduler:
  enables custom workflows and other providers; costs explicit, fixture-backed translation.
- **Public package families in one module**, rather than all-internal code or many modules:
  supports embedding with modest release overhead; split only when independence is real.
- **Separate frontend/backend ports**, rather than a universal CI plugin:
  avoids conflating parsing with execution; whole-pipeline remote delegation remains separate.
- **Typed events and injected streams**, rather than printing within modules:
  supports CLI and embedding; requires clear backpressure/error behavior.
- **Keyring by default with explicit alternative providers**, rather than plaintext fallback:
  keeps local secrets protected but requires deliberate headless setup.
- **Private local content-addressed blobs**, rather than an actual Git repository:
  shares immutable data without Git history or tooling; retention and access control remain
  explicit responsibilities. An external store can implement the same port later.
- **Portable command actions first**, rather than arbitrary Go callbacks:
  keeps execution transferable; callback support would need a declared local-only capability.

### Risks and ownership

| Risk | Mitigation | Owner |
| --- | --- | --- |
| Lost provider semantics | Lowering fixtures; reject unsupported syntax | Frontend role |
| Premature public API | Consumer tests, small API, pre-v1 change notes | Library role |
| Headless keyring absent | Explicit environment provider; no implicit fallback | CLI role |
| Credential leakage | Redaction, least privilege, explicit trust limit | Runtime role |
| Stored data leakage or loss | Private root, explicit retention, atomic writes | Storage role |
| Workspace damage | Explicit ownership; no implicit cleanup | Backend role |
| Slow output consumers | Bounded delivery, cancellation, failure tests | Runtime role |

The initial maintainer owns these roles until contributors are assigned.

### Open questions

| Decision | Owner | Deadline |
| --- | --- | --- |
| Published module path and Go support floor | Maintainer | Resolved in phase 1 (`go.mod`) |
| GitLab version, subset, lowering truth tables | Frontend maintainer | Before phase 4 |
| Keyring library and Linux session requirements | CLI maintainer | Before phase 3 |
| Storage retention defaults, quotas, and cleanup UX | Storage maintainer | Before phase 7 |
| Workspace defaults and cancellation grace period | Backend maintainer | Before phase 2 |
| First additional CI frontend or execution backend | Maintainer/users | Before phase 6 |

Record compatibility-changing decisions alongside their fixtures. Expand abstraction only
when a concrete provider, backend, or embedding use case demonstrates the requirement.
