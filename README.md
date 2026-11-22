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

If you already use GitLab CI, Nodra can run a `.gitlab-ci.yml` locally. Create
these two files in your project. The project config selects GitLab CI and its
usual pipeline filename, so you don't have to repeat those options:

```yaml
# .gitlab-ci.yml
check-go:
  script:
    - go version
```

```yaml
# .nod.yaml
version: 1
frontend: gitlab
file: .gitlab-ci.yml
```

If the workflow file already exists, `nod init` writes these project settings. Now validate and run the pipeline with no frontend or file flags:

```sh
nod validate
nod run
```

For personal defaults across projects, omit `.nod.yaml` and set these in your
user config instead:

```sh
nod config set frontend gitlab
nod config set file .gitlab-ci.yml
```

These are user-wide defaults; project settings, environment variables, and
command-line options take precedence.
Default project, user, and runner configuration files also accept `.yml`;
`.yaml` takes precedence when both exist. Explicit paths are used exactly.

This example runs `go version` as a local process, so Go must be installed.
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

## Next steps

- [CLI overview and command reference](docs/reference/nodra-cli.1.adoc)
- [Current scope and roadmap](docs/reference/nodra-overview.7.adoc)
- [Workflow formats and GitLab CI support](docs/reference/nodra-frontends.7.adoc)
- [Configuration options](docs/reference/nodra-config.5.adoc)
- [Execution model and security notes](docs/reference/nodra-engine.7.adoc)
- [Build the documentation locally](docs/README.adoc)
