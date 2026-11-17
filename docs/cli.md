# Local and OCI execution with the `nod` CLI

Build with `go build ./cmd/nod`, or use `go run ./cmd/nod`. Go 1.24 or later is
required. The CLI supports provider-neutral JSON workflows and an intentionally
bounded GitLab CI frontend. GitLab syntax is lowered to the shared workflow
model; image jobs run through Podman or Docker, while jobs without an image use
local processes. This is not GitLab Runner parity: unavailable execution
capabilities fail closed. Harmless omissions are reported as warnings rather
than being silently ignored.

```sh
nod validate --file examples/workflow.json
nod validate --frontend gitlab --file .gitlab-ci.yml
nod plan report --file examples/workflow.json --format json
nod run report --file examples/workflow.json --concurrency 2
nod run --frontend gitlab --file .gitlab-ci.yml --verbose
nod graph
nod graph 8cff
nod runs
nod log show 1a2b3c4d
nod log show 1a --interactive
nod log prune
nod workspace prune
nod run --file examples/workflow.json --quiet --format json >result.json
nod config show --format json
nod config set concurrency 4
nod config set storage.root /private/nod
nod run --help
```

## Workflow input

The default source is `nod.workflow.json`. The `json` frontend implements the
public `engine.Frontend` port; the CLI wires frontend bindings explicitly per
invocation, not through global registration. JSON reads only the declared local
file; `--offline` guarantees no fetching and is inherently satisfied by this
frontend. Inputs must be regular local files and are limited to 8 MiB and 16
nesting levels. Unknown
fields (including incorrect case), null values, duplicate object members,
multiple documents, invalid versions, invalid graphs, and unsupported execution
fields are rejected. `validate` and `plan` check local executables/directories
without executing commands or resolving secrets.
Neutral JSON workflows may also specify a top-level `name`, per-job
`description`, and a `variables` map containing display metadata
(`description`, `options`, and `expand`); this map does not set environment
values.

Select `--frontend gitlab --file .gitlab-ci.yml` (or set `frontend: gitlab` in
settings) to load GitLab CI YAML. Keyword scope is compared with GitLab's editor
schema pinned at revision
[`a737ed955802829ec0b6717dc528e928a627f46a`](https://gitlab.com/gitlab-org/gitlab/-/blob/a737ed955802829ec0b6717dc528e928a627f46a/app/assets/javascripts/editor/schema/ci.json).
That moving editor schema is a compatibility baseline, not a complete normative
runtime specification. Only the forms below are implemented:

| Area | Supported behavior |
| --- | --- |
| Loading and merge | Local includes and opt-in remote sources; see source resolution below. |
| Inputs | A separated `spec:inputs` header supports `string`, `number`, `boolean`, and `array` types, required/default values, options, regex, and descriptions (up to 20 inputs per file). `include:inputs` is scoped to that include occurrence. `$[[ inputs.name ]]` preserves a whole value's type and splices array inputs in lists; embedded interpolation produces strings. The supported functions are `expand_vars` and `truncate(offset, length)`. Input rules and component contexts remain unsupported. Job-level `inputs` is rejected: although the pinned editor schema has a job-keyword shape for it, the supported runtime input scopes here are only `spec:inputs` and `include:inputs`. This does not imply support for `trigger:inputs` or `run`-step inputs. |
| Defaults and variables | `default` keys `image`, `before_script`, `after_script`, `retry`, `timeout`, `interruptible`, `cache`, and `artifacts` (root `cache` is accepted as the legacy global default); `inherit:default` and `inherit:variables` independently accept booleans or lists to select inherited defaults and top-level variables. Explicit job keywords and supplied pipeline variables are preserved. Root variables support `value`, `description`, `options`, and `expand`; job variables support `value` and `expand`. Scalar YAML values are converted to strings. `--env NAME=VALUE` supplies higher-precedence pipeline variables. `default:variables`, scalar `inherit` selectors, and rule variable `{value: ...}` mappings are Nodra extensions. |
| Pipeline and jobs | `stages`, `workflow:name`, `workflow:rules`, `workflow:auto_cancel`, job `description`, `stage`, `script`, `before_script`, `after_script`, `image`/`image:name`, `extends`, `variables`, `parallel`/`parallel:matrix`, `resource_group`, and `interruptible`. Script and stage arrays can be nested up to 10 levels (including the outer array), with at most 100,000 values. The default stages are `.pre`, `build`, `test`, `deploy`, `.post`. Matrix expansion produces deterministic job IDs with `[axis-value_...]` suffixes and generates `CI_NODE_INDEX`, `CI_NODE_TOTAL`, `CI_MATRIX_*`, and `matrix.*` environment variables. Up to 128 matrix entries per job. `needs` can select specific matrix combinations using selector syntax (e.g., `job[ruby-2.7]`), while plain `needs: job` matches all expanded instances. Matrix expressions (e.g., `$[[ matrix.ruby ]]`) in `needs` are not implemented; GitLab evaluates them at compile time, and Nodra currently supports its documented selector syntax and plain job-name fanout instead. |
| Eligibility and graph | Ordered first-match job `rules` with `if`, `exists`, `changes`, `needs`, `when`, boolean `allow_failure`, `variables`, `start_in`, and `interruptible`; `rules:needs` replaces job-level needs (including with `[]`). Workflow rules also support targeted `auto_cancel` overrides. `needs` lists, `optional`, `needs: []`, and `needs:artifacts` remain supported, along with implicit prior-stage barriers. `rules:if` supports variables, parentheses, `!`, `&&`, `||`, `==`, `!=`, `=~`, and `!~`. |
| Artifacts and caches | `artifacts:paths`, `exclude`, and `when` (variables expanded; a leading `$CI_PROJECT_DIR/` or `./` is dropped); `name`, `expire_in`, `expose_as`, `public`, and `access` are accepted and ignored, `reports` is ignored with a warning, and `untracked: true` is rejected. Jobs download artifacts from all earlier-stage jobs, or from `needs` entries unless `artifacts: false`, narrowed by `dependencies` (`[]` downloads none). Every such dependency that declares artifact paths is a producer, including optional `needs` and the earlier stages of `when: on_failure` jobs; producers that are absent, skipped, or did not publish are omitted. Later stages overwrite earlier files. `cache` accepts a mapping or up to 4 mappings with `key` (default `default`), `key:files` (up to 2 files) with optional `key:prefix`, `paths`, `policy`, `when`, and `fallback_keys`; `unprotect` is ignored and `untracked: true` is rejected. `key:files` hashes file contents (GitLab uses the files' latest commit), and falls back to `default` when no file exists. |
| Runtime policies | `when: on_success`, `on_failure`, `always`, `manual`, and paired `delayed`/`start_in`; boolean or `allow_failure:exit_codes`; retries from 0 to 2 with `script_failure`, `job_execution_timeout`, `always`, and/or `exit_codes`; positive Go-duration or GitLab-style human-readable `timeout` values. `manual_confirmation` text is retained and displayed beside manual jobs; approval remains explicit through `--approve`. |
| Local coordination | `resource_group` uses FIFO keyed locks within a caller-owned engine `Coordinator` and `CoordinationScope`. One CLI run has its own coordinator and cannot exclude jobs in another CLI process. Newer-run cancellation requires an embedder to reuse a coordinator/scope and explicitly supply ref/commit supersession context. No Git polling, daemon, hosted pipeline coordinator, or cross-process lock is provided. |
| Image execution | `image` names run as OCI containers using the first available `podman` or `docker` on the explicitly configured `PATH`. Each container is named, labeled `nod.run=<run ID>`, and force-removed after the attempt. The job's workspace (the attempt copy when isolated) is mounted read-write at `/workspace`; `--offline` disables image pulls. |

GitLab scripts default to `sh`. Use `--shell bash` (or an executable path) with
`validate`, `plan`, or `run` to select another POSIX-style shell; the executable
must be available locally or in the job image. The Go frontend API also accepts
`gitlab.Frontend{Shell: "bash"}`.

The pinned keyword manifest is
[`ci-schema-keywords.json`](../pkg/frontend/gitlab/testdata/ci-schema-keywords.json).
It distinguishes root keywords from job keywords: `services` is a
reserved global keyword and unsupported, root `cache` is the legacy global cache default, while `environment` and `description`
remain available for ordinary jobs. `$schema` is accepted as a string metadata
field and has no execution effect. The legacy job named `pages` is recognized,
but actual Pages publication remains capability-gated. YAML
`!reference` is supported as a source-composition tag, not as a general YAML
custom-tag mechanism.

| Compatibility status | Forms |
| --- | --- |
| Supported | `$schema` string metadata (ignored during execution). |
| Partial | The forms in the feature table above; the frontend deliberately supports only a strict subset of each schema keyword's GitLab behavior. |
| Local capabilities | Routing, selection, inline steps, child runs, hooks, secrets and coverage below. |
| Service-gated | Release/Pages publication, identity issuance/federation, DAST and external secrets. |
| Unsupported | Service containers, job `inputs`, other custom YAML tags and hosted retry categories. |

The root `retry` and `timeout` keywords, `default:variables`, and rule
variable `{value: ...}` mappings are existing Nodra extensions outside this
pinned schema baseline; their supported forms remain restricted as described
above. A mapping-valued `timeout`, or a
`retry` mapping containing job fields, is classified as a job with that name;
the root extension forms remain available.

The `spec` header is accepted only as a separated first YAML document containing
`spec:inputs`; other header keys (including `spec:component`, `spec:include`,
and conditional input rules) are rejected. Inputs are evaluated in the file
that defines them. Values supplied with `--input NAME=YAML_VALUE` apply only
to the root file; each `include:inputs` mapping applies only to that particular
include occurrence. `--input` values are parsed as YAML, so quote string values
(for example, `--input 'release="2024"'`); an unquoted `2024` is a number.
Input values are interpolated before include path/rule
evaluation, then included sources are merged, `!reference` tags are resolved,
and `extends`/defaults are applied. An input may be interpolated as an entire
YAML value (preserving its type) or embedded in a string. Input expressions are
limited to 1023 bytes and interpolated input values to less than 1 MB.

Workflow names are expanded using pipeline and matched workflow-rule variables,
trimmed, and truncated to 255 characters after expansion. Job descriptions are
literal strings of at most 128 characters. Global variable descriptions,
options, and explicit expansion flags are retained as workflow metadata; supplied
variable values are not copied into that metadata. `expand: false` preserves a
variable's literal value, including when referenced by another variable.
Rules compare unexpanded variable values. Unknown references in job variables
remain literal; in workflow names they expand to empty. Cycles, excessive
expansion depth, and expanded values exceeding the frontend's size bound are
errors.
Direct undefined references in image names expand to empty; an image name that
then becomes empty is rejected. Unlike GitLab Runner, Nodra preserves unknown
references embedded in job-variable values, including values used in images;
supply all variables needed for image selection explicitly.

GitLab-style timeouts include forms such as `1 hour 30 minutes`, `2h20min`,
`one hour`, and `1:20`; they must be shorter than 30 days. Existing positive Go
durations remain accepted, including those of 30 days or longer. Human-readable
parsing is bounded to 256 bytes and 32 components. Some ChronicDuration fraction and
ordinal expressions are not supported and are rejected rather than guessed.

```yaml
stages: [build, test]
default:
  image: golang:1.26
variables:
  GOFLAGS: -mod=readonly
build:
  stage: build
  script:
    - go build ./...
test:
  stage: test
  needs: [build]
  script:
    - go test ./...
```

`rules:exists` checks workspace-relative file and directory paths and supports
`*`, `?`, character classes, `**` path segments, and comma-separated brace
alternatives. `rules:exists:{project,ref}` and extglob patterns are rejected.
`rules:changes` accepts path lists or `{paths, compare_to}` objects; it matches
the explicit changed-path set against those glob patterns. Pass `--changed-path
PATH` for each changed path, or repeat `--compare-to-changes REF=PATH` for each
path associated with a `compare_to` ref. Include and rule glob comparisons use
a per-load budget of at least one million, scaled to 100 comparisons per
repository-index or explicit diff path, and capped at 10 million. A supplied
empty set is distinct from missing context (`--changed-path=` or
`--compare-to-changes REF=` supplies an empty set). Nodra does not invoke Git
or guess a diff. The API uses
`engine.InvocationContext`; a nil `ChangedPaths` slice means unavailable, while
an empty non-nil slice means no changes. `--ref` and `--event` populate
`CI_COMMIT_REF_NAME` and `CI_PIPELINE_SOURCE` unless overridden by `--env`.
References to other `CI_COMMIT_*`, `CI_PIPELINE_*`, `CI_MERGE_REQUEST_*`, or
`CI_PROJECT_*` variables in `rules:if` require explicit values via `--env`;
missing contextual variables produce an error rather than being treated as an
empty value. `CI_PROJECT_DIR` resolves to each job attempt's isolated workspace
(`/workspace` for image jobs) unless supplied with `--env`; load-time features such
as `rules:exists` and `include:local` read the real project directory. `CI_JOB_NAME` and `CI_JOB_STAGE` are provided for lowered
jobs. `before_script` and `script` share a shell;
`after_script` runs in a fresh shell and does not change the job exit status.

The frontend rejects unsupported include rule keys and input forms.
Service containers, hosted interactive manual gates, and GitLab-hosted
execution services are not implemented. Local
delayed jobs wait without holding an execution slot and become eligible after
their dependencies/stage are ready; their `start_in` timer is cancellable with
the run. Delays must be from 1 second to 1 week and must be paired with
`when: delayed` in the same job or matching rule.

`allow_failure:exit_codes` classifies only a completed script failure whose
actual exit code matches; timeouts, cancellations, backend/infrastructure
errors, and output errors cannot be made successful by a synthetic exit code.
The final attempt determines job and dependency outcomes. Retry selectors are
ORed: `exit_codes` can be combined with `when`; local `always` covers script
failures and action timeouts. Retries are additional attempts, stop at the
configured maximum, and do not retry output/preflight failures or cancellation.
GitLab failure reasons requiring hosted runner state are diagnosed as
unsupported.

Manual jobs are not auto-approved and commands do not prompt. The
`manual_confirmation` message is display metadata shown in text plan/status
output and JSON results; `nod run JOB --approve JOB` remains the explicit
approval mechanism. `resource_group` keys are expanded for scheduling but are
omitted from stored plan snapshots because they can contain supplied variable
values. Resource locks are fair for queued jobs in the same coordinator scope,
but do not coordinate across processes.

`workflow:auto_cancel` is opt-in; when present, omitted `on_new_commit` and
`on_job_failure` values default to `conservative` and `none`, respectively.
The engine does not infer a newer commit from parallel invocations. An embedder
must pass `RunOptions.Coordinator`,
`CoordinationScope`, and explicit `SupersessionContext{Ref, Commit, NewCommit}`
to activate new-commit behavior. `conservative` protects a run after any
non-interruptible job starts; `interruptible` cancels interruptible running and
pending jobs only. `on_job_failure: all` cancels remaining work after a final,
non-allowed failure, not after a retryable or allowed failure. CLI invocations
remain isolated, and there is no hosted pipeline coordinator or network
service.

OCI containers are **not a security sandbox**. They receive the job's
workspace read-write (the caller's workspace itself in `shared` isolation mode) and run with the container runtime's configured privileges
and network access. Images may be pulled unless `--offline` is set. A canceled
container job stops the runtime client; container cleanup behavior ultimately
depends on the installed OCI runtime.

```json
{
  "version": 1,
  "policies": {
    "auto_cancel": {
      "on_new_commit": "interruptible",
      "on_job_failure": "all"
    }
  },
  "jobs": [
    {
      "id": "build",
      "command": {
        "path": "/bin/sh",
        "args": ["-c", "printf 'building\\n'"],
        "dir": ".",
        "env": {"MODE": "test"},
        "timeout": "30s"
      },
      "retries": 1,
      "retry_policy": {
        "when": ["script_failure"],
        "exit_codes": [17]
      },
      "allow_failure_exit_codes": [17]
    },
    {
      "id": "review",
      "command": {"path": "/bin/true"},
      "dependencies": [{"job": "build", "condition": "success"}],
      "manual": true,
      "manual_confirmation": "Confirm the deployment",
      "allow_failure": false
    },
    {
      "id": "deploy",
      "command": {"path": "/bin/true"},
      "dependencies": [{"job": "review", "condition": "success"}],
      "delay": "5s",
      "resource_group": "production",
      "interruptible": true
    }
  ]
}
```

Dependencies use `job`, `condition` (`success`, `failure`, or `always`; default
`success`), and `optional`. Jobs default to automatic, no retries, and disallowed
failure. `allow_failure_exit_codes`, `retry_policy`, `delay`,
`manual_confirmation`, `resource_group`, and `interruptible` are provider-neutral
job fields; workflow policies use `policies.auto_cancel`. `artifacts` uses
`paths`, `exclude` (matches files only, not directories), `when` (`on_success`,
`on_failure`, or `always`), and `producers` (jobs it depends on; producers that
did not publish are omitted at run time); `caches` lists `key`,
`fallback_keys`, `paths`, `policy` (`pull`, `push`, or `pull-push`), and `when`. `retry_policy` selects
failure kinds and/or exit codes. Retries count **additional** attempts.
Selecting jobs includes their dependencies, not unrelated jobs.
`nod run review --approve review` explicitly authorizes a manual job; there are
no implicit approvals or ordinary-command prompts. Unapproved blocking manual
jobs make the result incomplete; optional manual jobs remain allowed failures.
Concurrency zero uses `GOMAXPROCS`; negative values are invalid.
Timeouts use Go duration syntax; zero disables the timeout.

In the engine API, pass a shared `Coordinator` and stable
`CoordinationScope` to coordinate resource groups across overlapping runs.
Without them, resource locks are run-local. New-commit cancellation additionally
requires explicit `SupersessionContext`; it is not enabled by merely running
two workflows with the same ref.

## Local capability slices

These features use local execution, not GitLab's hosted runner service. Each
slice is checked independently. Known service-only keywords produce warnings
and retain execution requirements that prevent the affected job from running.
Warnings do not turn an unperformed operation into a successful job.

### Runner profiles and legacy selection

Use `--runners FILE` to explicitly load trusted runner configuration:

```yaml
runners:
  build:
    backend: local
    tags: [linux, build]
    run_untagged: true
    concurrency: 2
    queue_limit: 16
    queue_timeout: 30s
```

Every job tag must match. `tags: []` clears inherited tags; untagged jobs require
`run_untagged` when profiles are configured. Profiles enforce bounded capacity
and queue waits across runs on the same engine, not across CLI processes.
An unmatched job fails planning. Busy runners wait only within configured limits.
Runner profiles are controller-owned local slots, not worker daemons or security
sandboxes. A workflow cannot authorize itself by choosing tags.
The optional `workflows` allowlist uses the CLI-selected canonical workflow path,
not the YAML display name. Embedders supply a trusted `PlanRequest.WorkflowIdentity`.
An omitted allowlist is unrestricted and is suitable only for trusted local jobs.

Legacy `only` and `except` support a bounded set of ref, event, variable and
changed-path selectors. They cannot be combined with job `rules`. Supply the
necessary context using `--ref`, `--event`, `--env` and `--changed-path`;
missing context is an error, not an assumed match or non-match. Unsupported
selectors remain explicit errors.

### Steps, coverage, secrets and source hooks

Inline `run` steps execute in order with separate shells and per-step `env`:

```yaml
test:
  run:
    - name: build
      script: go build ./...
    - name: test
      script: go test ./...
      env:
        MODE: test
  coverage: '/coverage: [0-9.]+%/'
```

Steps share the attempt workspace and job deadline. A failed step stops the
attempt; retries restart the job, not just the failed step. Do not mix `run`
with `script`, `before_script`, `after_script` or `trigger`. Referenced
predefined/remote steps are capability-gated, not silently replaced by scripts.
Shell exports do not automatically become later steps' environment variables.

`coverage` accepts a slash-delimited RE2 expression, not arbitrary PCRE syntax.
Extraction is streaming and bounded, operates on redacted output, and is
reported in job results. It does not implement coverage-report artifacts.

The local `secrets:nodra` extension binds a destination to an existing logical
secret grant:

```yaml
test:
  script: test -n "$API_TOKEN"
  secrets:
    API_TOKEN:
      nodra: token
      file: false
```

Authorize it with `--secret-grant test/token=SCOPE/NAME` and configure the
existing environment or keyring provider. YAML never grants secret access.
File-backed and external-provider secrets require additional capabilities.
Logs are redacted; arbitrary artifacts and files are not automatically scrubbed.

`hooks:pre_get_sources_script` runs in an empty isolated attempt before source
materialization, then cache/artifact restoration and job execution. The local
source is a per-run snapshot, not a remote checkout. Hook-created paths must not
conflict with source paths. Shared or empty-seed workspaces cannot provide this
source lifecycle. Embedders supply `engine.SourcePreparer` explicitly.

### Local child pipelines

```yaml
child:
  trigger:
    include:
      - local: child.yml
        inputs:
          target: test
    strategy: mirror
    forward:
      yaml_variables: true
      pipeline_variables: false
```

The frontend compiles the child configuration through the same bounded loader;
the engine starts a typed child run, not another `nod` process. Children retain
their own job identities and results, with shared root execution limits.
Secret grants and manual approvals are not inherited. Forwarded variables do
not automatically propagate through subsequent triggers.
GitLab pipeline variables are bound per job, not installed as backend-wide
defaults; disabling forwarding therefore also removes them from child processes.
Consequently, `--env PATH=...` changes job paths, not host OCI runtime discovery.
Set the CLI process's `PATH` to locate a non-default Podman or Docker executable.
Authorize a direct child's binding explicitly with
`--child-secret-grant TRIGGER/JOB/BINDING=SCOPE/NAME`. This authorizes only the
named trigger's direct child; grandchildren do not inherit those grants.
Nested grandchild secret authorization is not currently exposed.

`mirror` and `depend` wait for the child's outcome. An omitted strategy also
waits and propagates the child outcome locally, with an explicit compatibility
warning: GitLab's asynchronous trigger-creation semantics are not emulated.
The engine owns child runs, and cancellation cleans up descendants.
Recursion is bounded to 8 levels and 128 compiled child pipelines, also subject
to the shared source-file and byte budgets. Remote project pipeline execution
and dynamic artifact-generated child configurations are not implemented.
Parent/child artifact forwarding is not implemented; ordinary child-internal
artifact and cache transfer continues to use the existing engine contracts.
Trigger jobs retain dependency ordering but do not download implicit artifacts.
Explicit artifact transfer or other unsupported execution fields on a trigger
are rejected, rather than accepted and ignored.

### Remote source resolution

Local paths/globs, conditional `include:rules`, and per-occurrence
`include:inputs` are supported. Includes merge in order and the root wins.
Anchors, aliases, map merge keys, hidden templates and `extends` deep merges
remain supported; arrays are replaced. Alias expansion is bounded to 100,000
decoded nodes and 8 MiB of repeated scalar/key data. `!reference` runs before
inheritance/defaults across the merged source graph, with limits of 100,000
references and 8 MiB.

Remote fetching is opt-in through explicit trusted hosts:

```sh
nod validate --frontend gitlab --file .gitlab-ci.yml \
  --source-host gitlab.com --gitlab-url https://gitlab.com
```

Supported remote source kinds are `include:remote`, `project`, `template` and
`component`. Components support `templates/NAME.yml` and
`templates/NAME/template.yml`, with existing typed inputs. Project/component
refs resolve to immutable commits; templates use a pinned GitLab revision.
For templates, supply `--gitlab-template-ref` with a 40-character commit SHA.
Each online load refreshes mutable refs; files and children within that load
share the resolved revision, even when the frontend is reused.
Nested local includes retain the remote repository/revision context. A generic
remote URL has no repository context, so nested local includes are rejected.

Use `--gitlab-token-env NAME` for credentials, never a token literal in YAML.
Tokens are scoped to their exact trusted host, omitted from cache/diagnostics,
and are not forwarded through redirects. Sources share the 32-file/8-MiB
configuration budget and are recorded by canonical identity and SHA-256 digest.
The private source cache lives beneath the storage root. `--offline` permits
cache-only resolution and fails explicitly on a miss. Remote configuration is
executable input: trust its content, not merely its host.
Source-cache eviction is not automatic; account for it when sizing local storage.

### Environments and unavailable services

Local environment operations use `engine.DeploymentProvider`; they are not
GitLab deployment records. Environment names, URLs and supported actions are
retained in local run results. Automatic stop timers and `on_stop` job scheduling
remain unavailable and prevent execution when requested.
Scripts receive `CI_ENVIRONMENT_NAME`, `CI_ENVIRONMENT_URL`, and
`CI_ENVIRONMENT_ACTION`. No GitLab slug is fabricated; metadata that references
`CI_ENVIRONMENT_SLUG` requires an explicitly supplied value.

`release`, `pages`/legacy `publish`, `id_tokens`, `identity`,
`dast_configuration`, and external secret providers are recognized but require
real service adapters. The special legacy `pages` job is treated as a publication
request unless explicitly disabled with `pages: false`. Local artifact
collection is not publication; locally generated tokens are not GitLab identity.
Malformed syntax still fails validation. Unsupported operational keywords are
never ignored to let an otherwise restricted job execute.

Neutral JSON workflows expose corresponding `tags`, `steps`, `coverage`,
`hooks`, `environment`, `requirements`, and embedded `trigger` fields.
Each step has `name` and `command`; hooks use `pre_get_sources` commands.
An embedded trigger has `strategy` and `workflow` containing a version-1 JSON
workflow. JSON command timeouts and environment `auto_stop_in` use Go durations.

## Execution and cancellation

Local execution is **not a sandbox**. It has the caller's filesystem and OS
permissions. By default each job attempt runs in its own disposable copy of the
workspace (see [Job workspaces](#job-workspaces)); the caller's workspace itself is
never modified or deleted, except in `shared` isolation mode.
Only the backend's explicit base environment and each command's declared `env`
are passed to children, not the CLI process's environment. The CLI explicitly
copies only `PATH` into the base environment so installed tools can be located;
declare required tool-specific variables in the workflow or the non-secret
`environment` settings map (or repeatable `--env NAME=VALUE` flags). Workflow
command values override this base environment; flags override settings of the
same name. Empty non-secret values are allowed. Names must be portable environment
identifiers, with no case-only duplicates, and values cannot contain NUL. Do not put secret
values in workflows or non-secret settings. See the local backend package
documentation for its default executable search path. Local process execution
supports Linux, macOS, and Windows 10/Server 2016 or later. Windows resolves native
`.exe` commands through the explicit PATH; batch files are not executed implicitly.

`--workspace` defaults to the invocation directory. Relative command directories
resolve against the job's workspace; in isolated mode, command directories must stay
inside it; relative workflow file paths follow their
setting's declaring origin. `Ctrl-C` (and SIGTERM on Unix) cancel the context,
terminate active process trees, and wait for cleanup. `--grace-period 2s` configures the
termination grace before forced kill. A command timeout produces exit 124, a
normal job failure eligible for workflow retry. Launch, writer, and cleanup
failures are infrastructure errors, not normal command exits.

Timeouts constrain foreground execution; cleanup has its own bounded grace.
Remaining descendants are stopped after normal foreground exits too: background
services do not outlive an attempt. Unix uses process groups with the leader kept
unreaped until cleanup; Windows assigns a Job Object at creation. Windows requests
`CTRL_BREAK` when a shared console is available and force-terminates the job after
the grace period otherwise. Unix processes that deliberately leave their group
are not covered; lingering inherited output pipes are bounded and reported.

## Job workspaces

With `isolation: isolated` (the default), every job **attempt** runs in a fresh
private directory, so concurrent jobs and retries never observe each other's
writes. Files move between jobs only through declared artifacts and caches:

```text
<scratch_root>/<run ID>/
  lease                     locked while the run is active in a process
  seed/                     run snapshot, materialized once per run
  <job>-a<N>-<random>/      attempt workspace copied from the seed
```

`scratch_root` defaults to `<storage.root>/workspaces` and may only be set in user
configuration. `workspace_seed` (`--workspace-seed`) selects the snapshot:

| Seed | Content |
| --- | --- |
| `copy` (default) | The whole workspace, including `.git`; the storage and scratch roots are excluded. |
| `git` | Tracked and untracked, non-ignored files reported by `git`. |
| `empty` | Nothing; jobs start from artifacts and caches only. |

Each attempt goes through the same stages: restore caches (key, then
`fallback_keys`), extract producer artifacts in declared order, execute, publish
artifacts and save caches whose `when` matches the attempt, then release the
workspace. Artifact selection never follows symbolic links and is limited to
regular files. An artifact transfer failure fails the attempt as a
`runner_system_failure` (retryable when the retry policy lists it); cache and
cleanup problems are reported as warning diagnostics (code `run.warning`, also in
JSON output) and never fail a job. Timed-out,
canceled, and errored attempts publish nothing.

Artifacts and caches are stored in the private content store, scoped per
workspace path. Artifacts are retained for 24 hours; caches for 7 days after
the first save of their key (later saves keep that expiry). One job's artifacts are limited to 256 files, 16 MiB per file and
64 MiB in total; one cache archive to 64 MiB. Only file contents and the
executable bit are preserved.

`--keep-failed-workspaces` (`keep_failed_workspaces`) keeps the directory of a
failed attempt and reports its path as a warning. Run directories are removed when
the run finishes; leftovers from interrupted runs and kept workspaces older than
7 days are removed by `nod workspace prune`. Before deleting a run that used
containers, prune force-removes containers labeled with its run ID, and keeps the
run when that fails or no container runtime is available. If a job's container
cannot be confirmed removed, its workspace is left in place with a warning for a
later prune. Files a rootful container left in an interrupted run may need to be
removed by hand (for example with `sudo`) if prune cannot delete them.
Prune only operates on a scratch root created by `nod` (marked with
`.nod-workspaces`) and only on run directories holding a lease file; directories
of runs active in any process are never pruned. The scratch root must be empty or
already marked when first used, and must not contain the workspace.

Workflows refer to the job's workspace with the `{{nod.workspace}}` placeholder in
command paths, directories, arguments, and environment values. Backends replace it
with the host path, or `/workspace` inside containers; the GitLab frontend sets
`CI_PROJECT_DIR` to it.

`isolation: shared` (`--isolation shared`) runs every job directly in the
workspace, as earlier versions did. Artifacts and caches are then not transferred
(jobs see each other's files) and a warning is reported; with concurrency other
than 1, concurrent jobs may interfere. Rootful container runtimes can leave
root-owned files in a shared workspace; in isolated mode, after the container is
removed, they are given back to the owner of the workspace mount with `chown` in
the job image before cleanup.

Go callers can construct jobs with `workflow.New`, inject `local.New(local.Options)`
into `engine.New`, and call `Plan`/`Run` without this CLI or any source file.
The [external consumer tests](../examples/external/plan_run_test.go) demonstrate
actual local execution with caller-routed output and explicit environment bindings.

## One shared reporter

All commands use the same `internal/cli/ui.Reporter`, also serving the engine's
event and output ports. Command handlers return outcomes, never independently
print progress, diagnostics, or loaders. The engine and backends know nothing
about terminal rendering or process-global streams.

`--format text` sends final results to stdout; diagnostics, progress, and job
stdout/stderr go to stderr. Normal runs show job names and aligned status text,
separately from the dependency diagram. On supported terminals, circles are
green for success, red for failure, and amber (ANSI palette 214) for jobs
that fail but are configured to allow failure (also labeled explicitly). These are ordinary
text glyphs, not emoji: `○` waiting, `⠋` running, and `●` finished.
Pending, manual, skipped, and canceled jobs
have distinct status labels; dependency conditions other than success are
annotated on the graph.
GitLab runs group jobs vertically by their declared stages, using the exact stage
names and stage order from the CI YAML (or GitLab's default stages when omitted).
Group summaries count all members, including jobs outside the visible window.
On interactive terminals, arrow keys, Page Up/Down, and Home/End navigate the
bounded job list; Enter collapses or expands the selected job's stage. Hidden
children are not rendered. Navigation keeps the selected viewport stable as job
statuses change instead of continuing to follow running jobs automatically.
Stage groups show membership, not execution barriers:
explicit `needs` still controls eligibility independently of stage grouping.
Grouped live views show status rows rather than inline log tails; use F2 for
full output. Final summaries retain failed-job output and log commands.
Text terminals use a bounded live job/output window with the spinner
`⠋ ⠙ ⠹ ⠸ ⠼ ⠴ ⠦ ⠧ ⠇ ⠏`. Ungrouped running jobs show up to five recent log
lines. Each successful job's output window clears automatically, leaving its
name and final status visible, including in the final run summary. Failures retain
the last five output lines and log commands; skipped/blocked, manual, and canceled
jobs also remain visible. Successful jobs retain their status row without output
or log commands. Elapsed time sums execution time
across retries, excluding queue time; retry counts appear only after a retry.
Each attempt has a distinct ID; retries do not reuse IDs. Job status rows include
the latest attempt's eight-character ID, including on success. Use it with
`nod log show ID` to retrieve that attempt's output.

```text
Run 8cffec788e: failed
  ●  test     Failed · exit 1 · 2.8s · id 1a2b3c4d
     auth.test.ts:42 - expected 200, received 401
     log: nod log show 1a2b3c4d
  ○  publish  Blocked by test
```

While a run is active, `F2` opens full output in a separate scrollable terminal
screen. Arrow keys, Page Up/Down, Home/End navigate; `F2`, `q`, or Esc returns to
the run. Output is spooled to a private temporary file, not retained unboundedly
in memory; the spool is removed and terminal input restored on completion.
This viewer requires supported terminal input/output and is disabled by
`--non-interactive`, `--quiet`, `--verbose`, and JSON output. Runs still exit
normally on failure; use `nod log show ID` to browse afterward.

`nod run --verbose` (`-v`) disables animation and streams **all** sanitized job output live,
with job/attempt labels, without clearing or truncating it. Retries retain their
own output. Interleaved partial lines are separated and relabeled so concurrent
jobs remain identifiable. Default tails indicate truncated lines as well as
omitted lines. The live window is clamped to terminal dimensions and falls back to
streaming on a single-row terminal. Complete, secret-redacted and terminal-sanitized
logs are persisted
for every attempt, including empty logs, failures, retries, and cancellation.
Redirecting either output stream disables animation and ANSI output;
nonterminal job output streams directly with backpressure rather than growing
an in-memory log. Use `2>tools.log` to capture full tool output in a caller-owned
file. `--quiet` disables progress but retains errors and job output.
Windows console cursor rendering enables virtual-terminal processing and restores
the original mode; unsupported consoles fall back to plaintext streaming.
`--no-color` disables colors while preserving Unicode connectors and status text;
redirected output never includes reporter-generated ANSI. Ordinary commands never
prompt; `--non-interactive` also disables viewer key handling. Job terminal escapes and control
characters are sanitized in every output mode.

`--format json` reserves stdout for exactly **one** schema-versioned result,
including argument, validation, execution, and infrastructure failures. Help
and version are also structured. No progress animation or tool byte stream is
written to JSON stdout. Job output still goes to stderr. The envelope contains:

```json
{"version":1,"command":"nod run","exit_code":0,"data":{"id":"...","outcome":"success","jobs":[]}}
```

Optional `diagnostics` and `error` fields describe failures. Diagnostic severities
are numeric (`1` warning, `2` error). Run data includes each job's status, allowed
failure flag, and attempt IDs/numbers/exit codes and `duration_ns` execution timing. Plan data contains selected jobs
and backend names; `timeout_ns` is the normalized duration in nanoseconds.
Source manifests record absolute identities and SHA-256 digests, not live handles.
A broken result/output writer causes exit 3; a failed writer cannot reliably
receive its own error document.

## Dependency graphs

`nod graph` resolves the current workflow without executing it or resolving runtime
secrets. It supports the workflow input flags, including `--file`, `--frontend`,
`--env`, and `--backend`, and displays what would run with waiting states.
`nod graph RUN-ID` instead loads the stored resolved graph with completed execution
statuses, timings, and the latest attempt's eight-character job ID, without
needing the original workflow file or executables. Jobs that have not been
attempted have no execution ID.
Both support `--format json`; graph JSON contains a versioned display plan and,
for an executed run, its result.

GitLab graphs show an expanded, vertical list grouped by stage. Stage names and
job names are preserved without title-casing. Each job lists its actual `needs`;
tree branches indicate group membership, not additional dependencies.
Plain graph output and final run summaries include all jobs, without interactive
controls or hidden-row placeholders. Stage metadata is retained in new stored
runs; older snapshots without it continue to use dependency rails.

```text
○ build  0/2 passed · 2 waiting
  ╭─ ○ build:linux    Waiting
  ╰─ ○ build:windows  Waiting
○ test  0/1 passed · 1 waiting
  ╰─ ○ test           Waiting · needs build:linux
```

Workflows without stage metadata retain the dependency diagram:

```text
●  build  Done · 1.4s · id 5e6f7a8b
│
●  test   Done · 2.8s · id 1a2b3c4d
```

Rails are dim; rounded connectors mark forks and joins. Straight pipelines have
no arrows, boxes, or graph header. The dotted crossing `┊` passes through an
unrelated dependency lane without joining it. Graphs wider than twelve concurrent
lanes collapse to explicit `needs` lists. Text status labels preserve meaning
without color. `--no-color` preserves the Unicode graph, rather than switching to
ASCII or terminal graphics.

## Persisted logs and content storage

`nod runs` lists retained run IDs, start times and outcomes, newest first.
An `incomplete` outcome means the run completed with a blocking manual job
unapproved. It is a final result, not an active run. Use an ID with
`nod graph RUN-ID` to inspect its stored graph. JSON output contains an array of
objects with `id`, `created`, and `status` fields.

`nod log show JOB-ID` displays a complete attempt log without headers,
truncation, or job prefixes. Text output from `nod runs` and `nod log show`
automatically uses `less -FX` when both stdin and stdout are terminals. This
requires `less` on PATH; use `--non-interactive` to bypass the pager. Redirected
output and JSON are never paged. Before paging, sanitized output is spooled to a
private temporary file which is removed afterward. `nod log show ID --interactive`
continues to offer the built-in scrolling viewer. A crash or forced termination
can leave a plaintext spool behind in the system temporary directory (or, for
the built-in viewer, the user cache directory).

The ID can be full or an unambiguous lowercase
hexadecimal prefix of at least two characters. `nod graph RUN-ID` uses the same
prefix rule in the run namespace. Short prefixes are accepted only when unique;
add characters when ambiguous. Unknown, expired, malformed, or
ambiguous IDs fail explicitly; ambiguity reports matching full IDs. `--format json`
streams one result containing `data.record` and sanitized `data.content`, without
buffering the complete log in memory. Stored terminal escapes are removed on replay.

The CLI records output only after the engine's secret-redaction stage. Stdout and
stderr are sanitized independently before merging, so fragmented escape sequences
cannot hide the other stream. CRLF is normalized to one newline. Redaction
is best effort: logs can still contain sensitive information not registered as a
secret. Storage is private but **not encrypted**; use a trusted disk and encryption
at rest where needed. A storage failure is an infrastructure error (exit 3), not a
successful run with silently missing logs. `validate` and `plan` do not create logs.

Resolved run display plans and final results are stored in the same content-addressed
store, indexed by run ID. Display plans retain only job IDs, dependency policies,
backend names, and manual/allowed-failure flags, not commands, environment values,
or secret bindings. An initial plan is published before execution and updated with
the result afterward, including failed and canceled runs. This is a display
snapshot, not an executable plan or a mechanism to resume execution.

Logs expire **30 days after the attempt finishes**; run snapshots are retained
for 30 days after run start. Expired records cannot be read;
cleanup runs automatically before `run`, `runs`, `log show`, and stored `graph` queries. `nod log prune` also
performs cleanup explicitly. This is lazy expiration, not a background daemon:
physical deletion occurs on the next cleanup. Shared blobs remain while any
non-expired record references them.

The reusable `pkg/storage` contract and `pkg/storage/local` adapter separate
immutable content from retaining records:

```text
<storage.root>/store/
  blobs/<sha256>             immutable content, deduplicated across records
  records/logs/<id>.json     versioned attempt metadata, digest, and expiry
  records/runs/<id>.json     resolved display plan and execution result reference
  records/artifactfiles/     artifact file records (library API)
  records/artifacts/         immutable attempt manifests (library API)
  records/cache/             scoped byte-stream caches (library API)
  tmp/<random>              leased streaming writes, never exposed as finished logs
```

SHA-256 identifies the **content**, not the attempt. Equal logs, artifact files, or
cache payloads share the same blob while retaining distinct records and expiry.
Artifact collection and manifests belong to `pkg/artifact`, not a second store;
dotenv parsing does not persist data by itself. Artifact and cache transfer between
jobs uses these records (see [Job workspaces](#job-workspaces)); GitLab artifact
reports and dotenv propagation are not supported.
Writes stream to disk, sync, and publish
atomically under a cross-process lock. Reads verify the digest before replay;
pruning uses the same lock. New records include an opaque revision token independent of
the blob digest, so stale updates cannot replace a recreated record with equal contents.
Older records without a revision remain readable. Expired publications are rejected.
Abandoned temporary files are reclaimed after 30 days;
active leases protect long-running attempts. Owner-only permissions are enforced
on Unix, and owner-restricted ACLs on Windows. Unsafe storage paths are rejected.
No automatic size quota is imposed within the retention window; ensure sufficient
disk space. Artifact records have a 24-hour retention; job caches expire 7 days
after the first save of their key. Neither adds a background cleanup service.

Exit codes:

| Code | Meaning |
| --- | --- |
| 0 | Successful operation |
| 1 | Failed or incomplete workflow |
| 2 | Invalid arguments, settings, workflow, or unavailable executable |
| 3 | Infrastructure, keyring access/unavailability, source IO, output, or cleanup failure |
| 130 | Interruption |

## Settings

Schema-versioned YAML settings are merged per field, highest priority first:

1. Explicit command flags (including explicit `false`/`0`).
2. Documented `NOD_*` environment variables.
3. Workspace `.nod.yaml`, or replacement `--config PATH`.
4. User config at the platform config directory's `nod/config.yaml`.
5. Built-in defaults.

Optional missing files are ignored, but an explicitly requested file must exist.
Malformed files, unknown fields, invalid values, and empty environment settings
are errors. Relative file/workspace/storage paths in config files resolve from
that config file's directory; flag/environment paths resolve from the invocation
directory. Workspace selection determines the default project settings location.

```yaml
version: 1
frontend: json
file: nod.workflow.json
backend: local
concurrency: 0
offline: false
format: text
quiet: false
no_color: false
non_interactive: true
grace_period: 2s
isolation: isolated
workspace_seed: copy
keep_failed_workspaces: false
environment:
  MODE: development
  TOOL_HOME: /opt/tools
```

User-only settings may additionally include `storage: {root: /private/nod}`,
`scratch_root`, `secret_provider`, `secret_env`, and `secret_grants` (see below).
Project configuration cannot select storage roots or grant credentials/trust.
The root is used for persisted logs and shared content storage. Changing it never
migrates or deletes old data; old roots require an explicit cleanup invocation
using `--storage-root OLD-PATH`.
Linux defaults to `$XDG_STATE_HOME/nod` or `~/.local/state/nod`; see settings
package documentation for other platform defaults.

Environment variables are `NOD_WORKSPACE`, `NOD_FRONTEND`, `NOD_FILE`,
`NOD_BACKEND`, `NOD_CONCURRENCY`, `NOD_OFFLINE`, `NOD_FORMAT`, `NOD_QUIET`,
`NOD_NO_COLOR`, `NOD_NON_INTERACTIVE`, `NOD_STORAGE_ROOT`, `NOD_GRACE_PERIOD`,
`NOD_ISOLATION`, `NOD_WORKSPACE_SEED`, `NOD_KEEP_FAILED_WORKSPACES`,
`NOD_SCRATCH_ROOT`, and `NOD_SECRET_PROVIDER`.

`config show` reports effective values plus field origins, without running a
backend or accessing credentials. `config set KEY VALUE` atomically updates
only the user configuration, with a cross-process lock protecting concurrent
read-modify-write updates. Supported keys correspond to YAML fields, plus
`storage.root`; paths supplied to `set` become absolute. It validates before
publishing and uses restrictive permissions.
Map settings replace the previous map as a field; `config set environment.NAME VALUE`
updates one entry in the user map. The same entry-update syntax supports
`secret_env.SCOPE/NAME` and `secret_grants.JOB/BINDING`.
To replace a whole map, pass a JSON object, for example
`nod config set environment '{"MODE":"development"}'`; `{}` clears the user map.

Global flags are settings/output selection (`--config`, `--workspace`,
`--format`, `--quiet`, `--no-color`, `--non-interactive`, `--storage-root`).
Workflow operations (`validate`, `plan`, `run`, and `graph` without a `RUN-ID`)
also accept `--file`, `--frontend`, `--shell`, `--backend`, `--runners`,
`--offline`, `--gitlab-url`, `--source-host`, `--gitlab-token-env`,
`--gitlab-template-ref`, `--secret-provider`, `--ref`, and `--event`. These
workflow flags are repeatable: `--source-host`, `--env`, `--secret-env`,
`--secret-grant`, `--child-secret-grant`, `--input`, `--changed-path`, and
`--compare-to-changes`. Flag overrides take precedence over matching user
settings; duplicate binding entries are errors. `graph RUN-ID` reads a stored
run and does not resolve a workflow.

`run` alone accepts `--verbose` (`-v`), `--concurrency`, repeatable `--approve`,
`--grace-period`, `--isolation`, `--workspace-seed`, and
`--keep-failed-workspaces`. Settings (not every CLI-only flag) are shown by
`config show`; settings unrelated to a command's operation have no execution
effect (for example, concurrency never makes `plan` execute).

## Secrets

Credentials use macOS Keychain, Windows Credential Manager, or Linux Secret Service
through the OS keyring. Linux needs a running session D-Bus and an unlocked
Secret Service implementation (for example GNOME Keyring or KWallet). Locked,
denied, or unavailable services fail explicitly: there is no plaintext or implicit
environment fallback. Native credential services may request OS authorization.
The adapter uses the MIT-licensed `github.com/zalando/go-keyring` library;
macOS credential writes use `security -i` input, not password command-line arguments.

```sh
nod secret set token
nod secret list
nod secret remove token --yes
# Short alias, with the same scope and confirmation options:
nod secret rm token --yes
# For a trusted headless input stream, never put the value in an argument:
credential-producer | nod secret set token --stdin --yes --non-interactive
```

`--scope` selects a namespace (default `default`). Interactive secret entry is
concealed. Overwrite/removal require confirmation or `--yes`; non-interactive
set requires explicit `--stdin`. There is no command to print credentials.
Listing reads an identifier-only inventory beside the user configuration, not
the keyring, and does not guarantee entries still exist. Inventory updates are
locked and atomic; if credential storage succeeds but inventory publication
fails, the command reports the partial failure. Repeat set/remove to repair it.
Changing `storage.root` does not relocate credentials or inventory.

A workflow declares logical bindings and destination environment names, not
credential references or values:

```json
{
  "version": 1,
  "jobs": [{
    "id": "build",
    "command": {"path": "/usr/bin/my-build-tool"},
    "secrets": {"token": "API_TOKEN"}
  }]
}
```

Explicitly authorize each job binding:

```sh
nod run --secret-grant build/token=default/token
# Explicit alternative for CI: read only this mapped variable, never probe keyring:
nod run --secret-provider env --secret-env default/token=CI_JOB_TOKEN \
  --secret-grant build/token=default/token
```

Equivalent persistent bindings belong **only** in trusted user settings:

```yaml
version: 1
secret_provider: keyring
secret_grants:
  build/token: default/token
# With secret_provider: env, also supply:
secret_env:
  default/token: CI_JOB_TOKEN
```

Project settings cannot grant secrets, map secret variables, or choose providers.
Treat user grants as authority to run that job with the credential: they are not
bound to a particular repository. Use invocation flags when grants should not
persist across projects. Scopes, names, and bindings must be nonempty and cannot
contain control characters, `/`, or `=`. Secret destinations cannot conflict
with a command's ordinary environment bindings. `validate` and `plan` check
grants without reading credentials. Only selected, runnable jobs resolve their
approved values, immediately before each attempt. Missing/invalid secrets exit 2;
keyring access/unavailability failures exit 3.

The engine injects credentials separately from workflow/plan data and redacts
registered literal values from stdout/stderr, including split writes and final
tails, before forwarding to any caller's output writer. Redaction is best effort:
encoded/transformed values and malicious scripts can still leak. Do not run
untrusted workflows with valuable credentials; local execution is not isolated.
Go cannot guarantee secure memory erasure.

Library consumers inject `engine.Options.Secrets`, pass `engine.SecretGrant`
entries in `PlanRequest.SecretGrants`, and declare `workflow.Job.Secrets`.
Public contracts are in `pkg/secret`, with explicit `keyring` and `env` adapters.

## Validation

Run `go test -race ./...`, `go vet ./...`, and
`(cd examples/external && go test -race ./...)`. The
[CI matrix](../.github/workflows/ci.yml) runs native tests on Linux, macOS, and
Windows using Go 1.26 and the current stable release. Cross-compilation checks
platform API/build compatibility, not native process or console behavior.
