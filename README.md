# Nodra

Nodra validates, plans, and runs local workflows from JSON or supported
GitLab CI YAML. Its CLI is `nod`.

## Install

Nodra requires Go 1.26 or newer. Install the latest version with:

```sh
go install github.com/azinke/nodra/cmd/nod@latest
```

Make sure Go's binary directory (`$(go env GOPATH)/bin`) is on your `PATH`,
then check the installation:

```sh
nod version
```

To build from a checkout instead:

```sh
git clone https://github.com/azinke/nodra.git
cd nodra
make build
./nod version
```

## First run

Nodra can discover and run a `.gitlab-ci.yml` locally. For example:

```yaml
# .gitlab-ci.yml
check-go:
  script:
    - go version
```

Validate and run it with the default settings:

```sh
nod validate
nod run
```

Workflow discovery is enough for conventional filenames. Run `nod init` to
save the current workflow in project settings. If your project uses a custom
filename, run `nod init --frontend gitlab --file ci/local.yml`.

Use `nod config set concurrency 4` to set a personal default across projects.
Project settings, environment variables, and command-line options take
precedence. Use `nod config list --show-origin` to see where settings came from.
Default project, user, and runner configuration files also accept `.yml`.
`.yaml` takes precedence when both exist. Explicit paths are used exactly.

This example runs `go version` on the host using Bash, so both Bash and Go must
be installed. For GitLab jobs on OCI runners, Nodra uses the container's
`SHELL` if set, otherwise Bash if available, then `sh`. Use `--shell` to override
either default.

You can still select jobs by name (including their dependencies) or adjust
parallelism:

```sh
nod run check-go --concurrency 2
```

Workflows run local commands with your user permissions. Run only workflows
you trust.

Inspect GitLab rules with `nod plan --explain JOB`, run a single stage with
`nod run --stage test`, or leave `nod run --watch JOB` running while editing.
Use `nod pull` to warm OCI images, `nod run --shell-on-failure` to inspect a
failing attempt, and `nod runs diff FROM TO` to compare retained runs.

## GitLab setup

Nodra defaults to `https://gitlab.com`. For a self-managed instance and private
project or component includes, configure its URL and an API-read token:

```sh
nod config set gitlab.url https://gitlab.example.com
nod secret set gitlab-api
nod config credential set gitlab.example.com --ref default/gitlab-api
```

`nod secret set` prompts for the token and stores it in the OS keyring. The
credential host must match exactly, including any port; other credential
mappings are preserved. Alternatively, use `--env GITLAB_TOKEN` instead
of `--ref` to read a token from your environment. This command currently
sets a GitLab API binding; it does not set credentials for other services.

See [remote source resolution](docs/reference/nodra-engine.7.adoc#remote-source-resolution)
for template and source trust details.

## Next steps

- [CLI overview and command reference](docs/reference/nodra-cli.1.adoc)
- [Serve a local OCI registry](docs/reference/nodra-registry.1.adoc)
- [Current scope and roadmap](docs/reference/nodra-overview.7.adoc)
- [Workflow formats and GitLab CI support](docs/reference/nodra-frontends.7.adoc)
- [Configuration options](docs/reference/nodra-config.5.adoc)
- [Execution model and security notes](docs/reference/nodra-engine.7.adoc)
- [Build the documentation locally](docs/README.adoc)
