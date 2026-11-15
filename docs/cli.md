# Local execution and the `nod` CLI

Build with `go build ./cmd/nod`, or use `go run ./cmd/nod`. Go 1.24 or later is
required. Phase 2 supports provider-neutral JSON workflows and local processes;
it does **not** implement GitLab YAML, secrets, containers, artifact/cache
transfer, or persistent logs. Unsupported settings and source fields fail closed.

```sh
nod validate --file examples/workflow.json
nod plan report --file examples/workflow.json --format json
nod run report --file examples/workflow.json --concurrency 2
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

```json
{
  "version": 1,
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
      "retries": 1
    },
    {
      "id": "review",
      "command": {"path": "/bin/true"},
      "dependencies": [{"job": "build", "condition": "success"}],
      "manual": true,
      "allow_failure": false
    }
  ]
}
```

Dependencies use `job`, `condition` (`success`, `failure`, or `always`; default
`success`), and `optional`. Jobs default to automatic, no retries, and disallowed
failure. Retries count **additional** attempts, only on nonzero process exits.
Selecting jobs includes their dependencies, not unrelated jobs.
`nod run review --approve review` explicitly authorizes a manual job; there are
no implicit approvals or ordinary-command prompts. Unapproved gates make the
run incomplete. Concurrency zero uses `GOMAXPROCS`; negative values are invalid.
Timeouts use Go duration syntax; zero disables the timeout.

## Execution and cancellation

Local execution is **not a sandbox**. It has the caller's filesystem and OS
permissions, runs in a caller-owned workspace, and never deletes that workspace.
Only the backend's explicit base environment and each command's declared `env`
are passed to children, not the CLI process's environment. The CLI explicitly
copies only `PATH` into the base environment so installed tools can be located;
declare required tool-specific variables in the workflow. Do not put secret
values in workflows or non-secret settings. See the local backend package
documentation for its default executable search path. Local process execution
supports Linux, macOS, and Windows 10/Server 2016 or later. Windows resolves native
`.exe` commands through the explicit PATH; batch files are not executed implicitly.

`--workspace` defaults to the invocation directory. Relative command directories
resolve against that workspace; relative workflow file paths follow their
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
stdout/stderr go to stderr. Text terminals use a bounded fixed-height output
window with the spinner `⠋ ⠙ ⠹ ⠸ ⠼ ⠴ ⠦ ⠧ ⠇ ⠏`. The window is cleared at
completion, is clamped to terminal dimensions, and falls back to streaming on a
single-row terminal; failed jobs retain a bounded tail. Full logs are **not**
persisted in phase 2. Redirecting either output stream disables animation and ANSI output;
nonterminal job output streams directly with backpressure rather than growing
an in-memory log. Use `2>tools.log` to capture full tool output in a caller-owned
file. `--quiet` disables progress but retains errors and job output.
Windows console cursor rendering enables virtual-terminal processing and restores
the original mode; unsupported consoles fall back to plaintext streaming.
`--no-color` disables colors; ordinary commands never prompt, independently of
`--non-interactive`. Raw nonterminal tool streams may themselves contain ANSI.

`--format json` reserves stdout for exactly **one** schema-versioned result,
including argument, validation, execution, and infrastructure failures. Help
and version are also structured. No progress animation or tool byte stream is
written to JSON stdout. Job output still goes to stderr. The envelope contains:

```json
{"version":1,"command":"nod run","exit_code":0,"data":{"id":"...","outcome":"success","jobs":[]}}
```

Optional `diagnostics` and `error` fields describe failures. Diagnostic severities
are numeric (`1` warning, `2` error). Run data includes each job's status, allowed
failure flag, and attempt numbers/exit codes. Plan data contains selected jobs
and backend names; `timeout_ns` is the normalized duration in nanoseconds.
Source manifests record absolute identities and SHA-256 digests, not live handles.
A broken result/output writer causes exit 3; a failed writer cannot reliably
receive its own error document.

Exit codes:

| Code | Meaning |
| --- | --- |
| 0 | Successful operation |
| 1 | Failed or incomplete workflow |
| 2 | Invalid arguments, settings, workflow, or unavailable executable |
| 3 | Infrastructure, source IO, output, or cleanup failure |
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
```

User-only settings may additionally include `storage: {root: /private/nod}`.
Project configuration cannot select storage roots or grant credentials/trust.
The root setting is preparatory: it creates no managed storage and enables no
persistence, transfer, or retention. Changing it never migrates or deletes data.
Linux defaults to `$XDG_STATE_HOME/nod` or `~/.local/state/nod`; see settings
package documentation for other platform defaults.

Environment variables are `NOD_WORKSPACE`, `NOD_FRONTEND`, `NOD_FILE`,
`NOD_BACKEND`, `NOD_CONCURRENCY`, `NOD_OFFLINE`, `NOD_FORMAT`, `NOD_QUIET`,
`NOD_NO_COLOR`, `NOD_NON_INTERACTIVE`, `NOD_STORAGE_ROOT`, and `NOD_GRACE_PERIOD`.

`config show` reports effective values plus field origins, without running a
backend or accessing credentials. `config set KEY VALUE` atomically updates
only the user configuration, with a cross-process lock protecting concurrent
read-modify-write updates. Supported keys correspond to YAML fields, plus
`storage.root`; paths supplied to `set` become absolute. It validates before
publishing and uses restrictive permissions.

Global flags are settings/output selection (`--config`, `--workspace`,
`--format`, `--quiet`, `--no-color`, `--non-interactive`, `--storage-root`).
Workflow commands alone accept `--file`, `--frontend`, `--backend`, `--offline`.
`run` alone accepts `--concurrency`, `--approve`, and `--grace-period`. All
settings are shown by `config show`; settings unrelated to a command's operation
have no execution effect (for example, concurrency never makes `plan` execute).

## Validation

Run `go test -race ./...`, `go vet ./...`, and
`(cd examples/external && go test -race ./...)`. The
[CI matrix](../.github/workflows/ci.yml) runs native tests on Linux, macOS, and
Windows using Go 1.26 and the current stable release. Cross-compilation checks
platform API/build compatibility, not native process or console behavior.
