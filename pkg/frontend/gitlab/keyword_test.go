package gitlab

import (
	"context"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/pathglob"
	"github.com/azinke/nodra/pkg/workflow"
	"gopkg.in/yaml.v3"
)

func lowerKeywordFixture(t *testing.T, text string, supplied map[string]string, invocation engine.InvocationContext) ([]workflow.Job, *lowerMetadata, []workflow.Diagnostic) {
	return lowerKeywordFixtureWithShell(t, text, supplied, invocation, "/bin/sh")
}

func lowerKeywordFixtureWithShell(t *testing.T, text string, supplied map[string]string, invocation engine.InvocationContext, shell string) ([]workflow.Job, *lowerMetadata, []workflow.Diagnostic) {
	t.Helper()
	var config map[string]any
	if err := yaml.Unmarshal([]byte(text), &config); err != nil {
		t.Fatal(err)
	}
	metadata := &lowerMetadata{}
	jobs, diagnostics := lower(config, ".", fstest.MapFS{}, supplied, invocation, nil, &pathglob.Budget{}, shell, metadata)
	return jobs, metadata, diagnostics
}

func findKeywordTestShell() (string, bool) {
	names := []string{"sh"}
	if runtime.GOOS != "windows" {
		names = append(names, "bash")
	}
	for _, name := range names {
		if shell, err := exec.LookPath(name); err == nil {
			return shell, true
		}
	}
	return "/bin/sh", false
}

func TestKeywordTagsDefaultsAndInheritance(t *testing.T) {
	jobs, _, diagnostics := lowerKeywordFixture(t, `
default:
  tags: [linux, "$POOL"]
.base:
  script: echo ok
all:
  extends: .base
none:
  extends: .base
  inherit: {default: false}
selected:
  extends: .base
  inherit: {default: [tags]}
override:
  extends: .base
  tags: [special]
untagged:
  extends: .base
  tags: []
`, map[string]string{"POOL": "local"}, engine.InvocationContext{})
	if len(diagnostics) != 0 {
		t.Fatal(diagnostics)
	}
	want := map[string][]string{
		"all": {"linux", "local"}, "none": nil, "selected": {"linux", "local"}, "override": {"special"}, "untagged": {},
	}
	for _, job := range jobs {
		if !reflect.DeepEqual(job.Tags, want[job.ID]) {
			t.Errorf("%s tags = %v, want %v", job.ID, job.Tags, want[job.ID])
		}
	}
	for _, value := range []any{nil, "linux", []any{""}, []any{"$MISSING"}, []any{"same", "same"}, []any{42}} {
		if _, err := runnerTags(value, nil); err == nil {
			t.Errorf("accepted invalid tags %#v", value)
		}
	}
	tooMany := make([]any, 50)
	for i := range tooMany {
		tooMany[i] = "tag"
	}
	if _, err := runnerTags(tooMany, nil); err == nil {
		t.Fatal("accepted too many tags")
	}
}

func TestKeywordRunStepsShellAndEnvironment(t *testing.T) {
	shell, shellAvailable := findKeywordTestShell()
	jobs, _, diagnostics := lowerKeywordFixtureWithShell(t, `
job:
  image: alpine:$VERSION
  timeout: 1 minute
  variables: {BASE: job, VERSION: "3.20"}
  run:
    - name: first
      env: {BASE: "step-$BASE"}
      script:
        - test "$BASE" = step-job
        - echo first
    - name: second
      script: test "$BASE" = job
`, nil, engine.InvocationContext{}, shell)
	if len(diagnostics) != 0 || len(jobs) != 1 {
		t.Fatalf("jobs=%v diagnostics=%v", jobs, diagnostics)
	}
	job := jobs[0]
	if job.Action.Path != "" || job.Action.Timeout != time.Minute || job.Action.Image != "alpine:3.20" || len(job.Steps) != 2 {
		t.Fatalf("step job = %#v", job)
	}
	if job.Steps[0].Command.Env["BASE"] != "step-job" || job.Steps[1].Command.Env["BASE"] != "job" || job.Action.Env["BASE"] != "job" {
		t.Fatalf("step environments leaked: %#v", job.Steps)
	}
	if job.Steps[0].Command.Image != "alpine:3.20" {
		t.Fatal("step did not inherit image")
	}
	if !shellAvailable {
		t.Skip("no POSIX shell found on PATH")
	}
	for _, step := range job.Steps {
		command := exec.CommandContext(context.Background(), step.Command.Path, step.Command.Args...)
		for key, value := range step.Command.Env {
			command.Env = append(command.Env, key+"="+value)
		}
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("step %s failed: %v: %s", step.Name, err, output)
		}
	}
	steps, _, err := runSteps([]any{map[string]any{"name": "fails", "script": []any{"false", "echo must-not-run"}}}, nil, nil, shell)
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(context.Background(), steps[0].Command.Path, steps[0].Command.Args...)
	if output, err := command.CombinedOutput(); err == nil || strings.Contains(string(output), "must-not-run") {
		t.Fatalf("step did not preserve shell errexit: %v %s", err, output)
	}
}

func TestKeywordRunRejectsMixedAndInvalidSteps(t *testing.T) {
	for _, text := range []string{
		"job: {script: echo bad, run: [{name: one, script: echo ok}]}",
		"default: {before_script: [echo default]}\njob: {run: [{name: one, script: echo ok}]}",
		"job: {run: [{name: one, script: echo ok}, {name: one, script: echo duplicate}]}",
		"job: {run: [{name: 1one, script: echo ok}]}",
		"job: {run: [{name: one, script: echo ok, step: external}]}",
		"job: {run: [{name: one, script: echo ok, func: external}]}",
		"job: {run: [{name: one, script: echo ok, env: {BAD: 123}}]}",
		"job: {run: [{name: one, script: echo ok, inputs: {x: 1}}]}",
	} {
		if _, _, diagnostics := lowerKeywordFixture(t, text, nil, engine.InvocationContext{}); len(diagnostics) == 0 {
			t.Errorf("accepted invalid run fixture %s", text)
		}
	}
}

func TestKeywordUnavailableCapabilitiesAreNotExecutable(t *testing.T) {
	jobs, metadata, diagnostics := lowerKeywordFixture(t, `
job:
  script: echo must-not-publish
  release:
    tag_name: v1
    assets:
      links: [{name: binary, url: "https://example.test/binary"}]
  identity: google_cloud
  id_tokens: {AUTH: {aud: ["https://example.test", local]}}
  dast_configuration: {site_profile: staging}
  secrets: {TOKEN: {vault: path/field, file: false}}
remote:
  run: [{name: external, step: "https://example.test/step@main", inputs: {name: test}}]
`, nil, engine.InvocationContext{})
	if len(diagnostics) != 0 || len(jobs) != 2 {
		t.Fatalf("jobs=%v diagnostics=%v", jobs, diagnostics)
	}
	if len(jobs[0].Requirements) != 3 || len(jobs[1].Requirements) != 1 || len(metadata.warnings) != 6 {
		t.Fatalf("requirements/warnings lost: %#v %#v", jobs, metadata.warnings)
	}
	for _, warning := range metadata.warnings {
		if warning.Code == "gitlab.keyword.unavailable" && (!strings.Contains(warning.Message, "job ") || !strings.Contains(warning.Message, "keyword ") || !strings.Contains(warning.Message, "cannot run")) {
			t.Errorf("warning lacks keyword/consequence: %#v", warning)
		}
	}
}

func TestKeywordKubernetesOptionsAreIgnored(t *testing.T) {
	jobs, metadata, diagnostics := lowerKeywordFixture(t, `
job:
  script: echo deploy
  environment:
    name: production
    kubernetes:
      agent: group/project:agent
      managed_resources: {enabled: false}
      dashboard: {namespace: app, flux_resource_path: helm.toolkit.fluxcd.io/v2/namespaces/app/helmreleases/app}
  image: {name: alpine, kubernetes: {user: 1000}}
  services: [{name: redis, kubernetes: {user: "1000:1001"}}, postgres]
`, nil, engine.InvocationContext{})
	if len(diagnostics) != 0 || len(jobs) != 1 {
		t.Fatalf("jobs=%v diagnostics=%v", jobs, diagnostics)
	}
	if job := jobs[0]; job.Environment.Name != "production" || job.Action.Image != "alpine" || len(job.Services) != 2 || len(job.Requirements) != 0 {
		t.Fatalf("job = %#v", job)
	}
	var codes []string
	for _, warning := range metadata.warnings {
		codes = append(codes, warning.Code)
		if warning.Severity != workflow.SeverityWarning || !strings.Contains(warning.Message, ":kubernetes is ignored locally") {
			t.Errorf("warning = %#v", warning)
		}
	}
	if want := []string{"gitlab.environment.ignored", "gitlab.image.ignored", "gitlab.services.ignored"}; !reflect.DeepEqual(codes, want) {
		t.Fatalf("warnings = %v, want %v", codes, want)
	}

	for _, text := range []string{
		"environment: {name: app, kubernetes: agent}",
		"environment: {name: app, kubernetes: {agent: 42}}",
		"environment: {name: app, kubernetes: {cluster: main}}",
		"environment: {name: app, kubernetes: {managed_resources: true}}",
		"environment: {name: app, kubernetes: {managed_resources: {enabled: \"yes\"}}}",
		"environment: {name: app, kubernetes: {dashboard: {agent: main}}}",
		"image: {name: alpine, kubernetes: root}",
		"image: {name: alpine, kubernetes: {user: \"\"}}",
		"image: {name: alpine, kubernetes: {namespace: test}}",
		"services: [{name: redis, kubernetes: {user: [root]}}]",
	} {
		if _, _, diagnostics := lowerKeywordFixture(t, "job:\n  script: echo deploy\n  "+text+"\n", nil, engine.InvocationContext{}); len(diagnostics) == 0 {
			t.Errorf("accepted invalid options %s", text)
		}
	}
}

func TestExternalSecretsUseLocalBindingsAndIgnoreIDTokens(t *testing.T) {
	jobs, metadata, diagnostics := lowerKeywordFixture(t, `
default:
  id_tokens: {AUTH: {aud: "https://vault.example"}}
job:
  script: echo ok
  secrets:
    ENV_SECRET: {vault: path/field, token: "$AUTH", file: false}
    FILE_SECRET: {gcp_secret_manager: {name: secret, version: 1}}
    LOCAL_SECRET: {nodra: local-binding, file: false}
`, nil, engine.InvocationContext{})
	if len(diagnostics) != 0 || len(jobs) != 1 {
		t.Fatalf("jobs=%v diagnostics=%v", jobs, diagnostics)
	}
	job := jobs[0]
	want := map[string]string{"ENV_SECRET": "ENV_SECRET", "FILE_SECRET": "FILE_SECRET", "local-binding": "LOCAL_SECRET"}
	if !reflect.DeepEqual(job.Secrets, want) || !reflect.DeepEqual(job.SecretFiles, []string{"FILE_SECRET"}) || len(job.Requirements) != 0 {
		t.Fatalf("local secret bindings: %#v", job)
	}
	if len(metadata.warnings) != 3 {
		t.Fatalf("expected ignored identity and local provider warnings: %#v", metadata.warnings)
	}
	for _, diagnostic := range metadata.warnings {
		if diagnostic.Code != "gitlab.id_tokens.ignored" && diagnostic.Code != "gitlab.secrets.local" {
			t.Errorf("unexpected warning: %#v", diagnostic)
		}
	}
}

func TestExternalSecretBindingCannotCollideWithNodraBinding(t *testing.T) {
	value := map[string]any{
		"TOKEN": map[string]any{"vault": "path/field"},
		"OTHER": map[string]any{"nodra": "TOKEN"},
	}
	if _, _, _, err := secretsValue(value); err == nil {
		t.Fatal("accepted ambiguous external and nodra secret bindings")
	}
}

func TestExternalSecretProvidersUseDestinationBindings(t *testing.T) {
	for provider, value := range map[string]any{
		"vault":              "path/field",
		"gcp_secret_manager": map[string]any{"name": "secret"},
		"azure_key_vault":    map[string]any{"name": "secret"},
		"aws_secrets_manager": map[string]any{
			"secret_id": "secret",
		},
	} {
		t.Run(provider, func(t *testing.T) {
			bindings, files, providers, err := secretsValue(map[string]any{
				"TOKEN": map[string]any{provider: value},
			})
			if err != nil || !reflect.DeepEqual(bindings, map[string]string{"TOKEN": "TOKEN"}) ||
				!reflect.DeepEqual(files, []string{"TOKEN"}) || !reflect.DeepEqual(providers, []string{provider}) {
				t.Fatalf("bindings=%v files=%v providers=%v err=%v", bindings, files, providers, err)
			}
		})
	}
}

func TestKeywordPagesPublication(t *testing.T) {
	jobs, metadata, diagnostics := lowerKeywordFixture(t, `
variables: {OUT: dist, BRANCH: Feature/Login_UI}
pages:
  script: echo legacy
explicit:
  script: echo build
  publish: ignored
  pages:
    publish: $CI_PROJECT_DIR/$OUT/
    path_prefix: "-$BRANCH."
  artifacts: {paths: [report.txt], exclude: [dist/*.map]}
deprecated:
  script: echo build
  publish: ./site
  pages: true
  artifacts: {paths: [site/]}
forever:
  script: echo build
  pages: {path_prefix: review, expire_in: never}
long:
  script: echo build
  pages: {path_prefix: long, expire_in: 6 mos}
ordinary:
  script: echo build
  publish: public
`, nil, engine.InvocationContext{})
	if len(diagnostics) != 0 || len(jobs) != 6 {
		t.Fatalf("jobs=%v diagnostics=%v", jobs, diagnostics)
	}
	want := map[string]struct {
		pages     *workflow.Pages
		artifacts []string
	}{
		"pages":      {&workflow.Pages{Publish: "public"}, []string{"public"}},
		"explicit":   {&workflow.Pages{Publish: "dist", PathPrefix: "feature-login-ui", ExpireIn: 24 * time.Hour}, []string{"report.txt", "dist"}},
		"deprecated": {&workflow.Pages{Publish: "site"}, []string{"site/"}},
		"forever":    {&workflow.Pages{Publish: "public", PathPrefix: "review"}, []string{"public"}},
		"ordinary":   {nil, nil},
	}
	for _, job := range jobs {
		if job.ID == "long" {
			if job.Pages == nil || job.Pages.ExpireIn <= 30*24*time.Hour {
				t.Errorf("long expiry = %#v", job.Pages)
			}
			continue
		}
		expected := want[job.ID]
		var paths []string
		if job.Artifacts != nil {
			paths = job.Artifacts.Paths
		}
		if len(job.Requirements) != 0 || !reflect.DeepEqual(job.Pages, expected.pages) || !reflect.DeepEqual(paths, expected.artifacts) {
			t.Errorf("%s: pages=%#v artifacts=%v requirements=%v", job.ID, job.Pages, paths, job.Requirements)
		}
	}
	if len(metadata.warnings) != 1 || metadata.warnings[0].Code != "gitlab.pages.ignored" || metadata.warnings[0].JobID != "ordinary" {
		t.Fatalf("warnings=%#v", metadata.warnings)
	}
	parallel, _, diagnostics := lowerKeywordFixture(t, "pages: {script: echo x, parallel: 2}", nil, engine.InvocationContext{})
	if len(diagnostics) != 0 || len(parallel) != 2 || parallel[0].Pages == nil || parallel[1].Pages == nil {
		t.Fatalf("parallel legacy pages job: %#v %v", parallel, diagnostics)
	}
	for _, text := range []string{
		"pages: {script: echo x, pages: {publish: ../out}}",
		"pages: {script: echo x, pages: {publish: 'dist/*'}}",
		"pages: {script: echo x, pages: {expire_in: soon}}",
		"pages: {script: echo x, artifacts: {paths: [public], when: on_failure}}",
	} {
		if _, _, diagnostics := lowerKeywordFixture(t, text, nil, engine.InvocationContext{}); len(diagnostics) == 0 {
			t.Errorf("accepted invalid pages fixture %s", text)
		}
	}
}

func TestKeywordWarningsSurviveLaterKeywordErrors(t *testing.T) {
	_, metadata, diagnostics := lowerKeywordFixture(t, `
job:
  release: {tag_name: v1}
  run: [{name: invalid, script: echo ok, step: external}]
`, nil, engine.InvocationContext{})
	if len(diagnostics) != 1 || len(metadata.warnings) != 1 || !strings.Contains(metadata.warnings[0].Message, `"release"`) {
		t.Fatalf("diagnostics=%v warnings=%v", diagnostics, metadata.warnings)
	}
}

func TestKeywordUnavailableCapabilitiesValidateShapes(t *testing.T) {
	for _, test := range []struct {
		keyword string
		value   any
	}{
		{"release", map[string]any{"name": "missing tag"}},
		{"release", map[string]any{"tag_name": "v1", "unknown": "ignored"}},
		{"release", map[string]any{"tag_name": "v1", "assets": map[string]any{"links": []any{map[string]any{"name": "missing url"}}}}},
		{"pages", map[string]any{"unknown": "ignored"}},
		{"publish", 42},
		{"id_tokens", map[string]any{"TOKEN": map[string]any{"aud": []any{42}}}},
		{"identity", "unknown"},
		{"dast_configuration", map[string]any{"unknown": "ignored"}},
	} {
		if err := validateUnavailableKeyword(test.keyword, test.value); err == nil {
			t.Errorf("accepted invalid %s: %#v", test.keyword, test.value)
		}
	}
}

func TestKeywordSecretsExplicitLocalBinding(t *testing.T) {
	jobs, _, diagnostics := lowerKeywordFixture(t, `
job:
  script: echo redacted
  secrets:
    AUTH_TOKEN: {nodra: build-token, file: false}
`, nil, engine.InvocationContext{})
	if len(diagnostics) != 0 || !reflect.DeepEqual(jobs[0].Secrets, map[string]string{"build-token": "AUTH_TOKEN"}) {
		t.Fatalf("local secrets mapping = %v diagnostics=%v", jobs, diagnostics)
	}
	jobs, _, diagnostics = lowerKeywordFixture(t, `
job:
  script: test -r "$AUTH_TOKEN"
  secrets:
    AUTH_TOKEN: {nodra: build-token, file: true}
`, nil, engine.InvocationContext{})
	if len(diagnostics) != 0 || !reflect.DeepEqual(jobs[0].Secrets, map[string]string{"build-token": "AUTH_TOKEN"}) ||
		!reflect.DeepEqual(jobs[0].SecretFiles, []string{"AUTH_TOKEN"}) {
		t.Fatalf("file secret mapping = %v diagnostics=%v", jobs, diagnostics)
	}
	jobs, _, diagnostics = lowerKeywordFixture(t, `
job:
  script: test -r "$AUTH_TOKEN"
  secrets:
    AUTH_TOKEN: {nodra: build-token}
`, nil, engine.InvocationContext{})
	if len(diagnostics) != 0 || !reflect.DeepEqual(jobs[0].SecretFiles, []string{"AUTH_TOKEN"}) {
		t.Fatalf("default file secret mapping = %v diagnostics=%v", jobs, diagnostics)
	}
	for _, value := range []any{
		map[string]any{"TOKEN": "binding"},
		map[string]any{"TOKEN": map[string]any{"nodra": "binding", "file": false, "token": "other"}},
		map[string]any{"TOKEN": map[string]any{"nodra": "binding", "file": "true"}},
		map[string]any{"TOKEN": map[string]any{"vault": map[string]any{"unknown": "path"}}},
		map[string]any{"TOKEN": map[string]any{"vault": "path", "gcp_secret_manager": map[string]any{"name": "x"}}},
	} {
		if _, _, _, err := secretsValue(value); err == nil {
			t.Errorf("accepted invalid secrets %#v", value)
		}
	}
}

func TestKeywordEnvironmentCoverageAndHooks(t *testing.T) {
	shell, shellAvailable := findKeywordTestShell()
	jobs, _, diagnostics := lowerKeywordFixtureWithShell(t, `
default:
  hooks:
    pre_get_sources_script: ["export PREPARED=yes", 'test "$PREPARED" = yes']
    post_get_sources_script: "echo sources"
    pre_build_script: "echo build"
    post_build_script: "echo post"
job:
  script: echo ok
  variables: {TARGET: staging, STOP_JOB: cleanup}
  coverage: '/Coverage:\s+([0-9.]+)%/'
  environment:
    name: review/$TARGET
    url: https://$TARGET.example.test
    action: prepare
    on_stop: $STOP_JOB
    auto_stop_in: 2 hours
`, nil, engine.InvocationContext{}, shell)
	if len(diagnostics) != 0 || len(jobs) != 1 {
		t.Fatalf("jobs=%v diagnostics=%v", jobs, diagnostics)
	}
	job := jobs[0]
	want := &workflow.Environment{Name: "review/staging", URL: "https://staging.example.test", Action: "prepare", OnStop: "cleanup", AutoStopIn: 2 * time.Hour, DeploymentTier: "development"}
	if !reflect.DeepEqual(job.Environment, want) || job.Coverage != `Coverage:\s+([0-9.]+)%` || len(job.Requirements) != 0 || job.Hooks == nil {
		t.Fatalf("lowered metadata = %#v", job)
	}
	for _, pattern := range []any{42, "", "plain", "/[/", "/(?<=x)y/", "/" + strings.Repeat("x", 4096) + "/"} {
		if _, err := coveragePattern(pattern); err == nil {
			t.Errorf("accepted invalid coverage %#v", pattern)
		}
	}
	for _, value := range []any{map[string]any{}, map[string]any{"name": "env", "action": "destroy"}, map[string]any{"name": "$MISSING"}, map[string]any{"name": "env", "auto_stop_in": "0 seconds"}} {
		if _, err := environmentValue(value, nil); err == nil {
			t.Errorf("accepted invalid environment %#v", value)
		}
	}
	if !shellAvailable {
		t.Skip("no POSIX shell found on PATH")
	}
	hook := job.Hooks.PreGetSources[0]
	if output, err := exec.CommandContext(context.Background(), hook.Path, hook.Args...).CombinedOutput(); err != nil {
		t.Fatalf("hook scripts did not share shell: %v %s", err, output)
	}
	if len(job.Hooks.PostGetSources) != 1 || len(job.Hooks.PreBuild) != 1 || len(job.Hooks.PostBuild) != 1 {
		t.Fatalf("missing inherited hook stages: %#v", job.Hooks)
	}
}

func TestKeywordTriggerNormalizationAndCallback(t *testing.T) {
	raw := map[string]any{
		"include":  []any{"child.yml", map[string]any{"local": "other.yml", "inputs": map[string]any{"name": "child"}}},
		"strategy": "mirror",
		"forward":  map[string]any{"yaml_variables": false, "pipeline_variables": true},
	}

	definition, err := parseTrigger(raw)
	if err != nil || len(definition.Includes) != 2 || definition.Strategy != "mirror" || definition.YAMLVariables || !definition.PipelineVariables {
		t.Fatalf("trigger definition=%#v error=%v", definition, err)
	}
	called := false
	metadata := &lowerMetadata{trigger: func(name string, value any, env, yamlVariables, pipelineVariables map[string]string) (*workflow.Trigger, error) {
		called = name == "bridge" && env["VAR"] == "expanded"
		return &workflow.Trigger{Strategy: "mirror"}, nil
	}}
	job, _, err := lowerKeywords("bridge", map[string]any{"trigger": raw}, map[string]string{"VAR": "expanded"}, nil, "/bin/sh", metadata, triggerVariables{})
	if err != nil || !called || job.Trigger == nil || job.Action.Path != "" {
		t.Fatalf("trigger callback failed: %v %#v", err, job)
	}
	for _, value := range []any{
		map[string]any{"project": "other/project", "include": "child.yml"},
		map[string]any{"include": "child.yml", "strategy": "unknown"},
		map[string]any{"include": []any{}},
		map[string]any{"include": map[string]any{"artifact": "child.yml"}},
		map[string]any{"include": "child.yml", "forward": map[string]any{"yaml_variables": "yes"}},
	} {
		if _, err := parseTrigger(value); err == nil {
			t.Errorf("accepted invalid trigger %#v", value)
		}
	}
}

func TestKeywordTriggerForwardingSeparatesOriginalYAMLAndPipeline(t *testing.T) {
	var config map[string]any
	if err := yaml.Unmarshal([]byte(`
variables: {GLOBAL: global, OVERLAP: original-global}
workflow:
  rules:
    - when: always
      variables: {WORKFLOW_RULE: workflow-rule}
bridge:
  variables: {LOCAL: "prefix-$PIPELINE", OVERLAP: original-job}
  rules:
    - when: always
      variables: {JOB_RULE: job-rule}
  trigger: {include: child.yml, strategy: mirror}
`), &config); err != nil {
		t.Fatal(err)
	}
	var environment, yamlVariables, pipelineVariables map[string]string
	metadata := &lowerMetadata{trigger: func(name string, raw any, env, yaml, pipeline map[string]string) (*workflow.Trigger, error) {
		environment, yamlVariables, pipelineVariables = env, yaml, pipeline
		return &workflow.Trigger{Strategy: "mirror"}, nil
	}}
	_, diagnostics := lower(config, ".", fstest.MapFS{}, map[string]string{"OVERLAP": "supplied", "PIPELINE": "value"}, engine.InvocationContext{}, nil, &pathglob.Budget{}, "/bin/sh", metadata)
	if len(diagnostics) != 0 {
		t.Fatal(diagnostics)
	}
	if environment["OVERLAP"] != "supplied" || yamlVariables["OVERLAP"] != "original-job" ||
		yamlVariables["LOCAL"] != "prefix-value" || yamlVariables["WORKFLOW_RULE"] != "workflow-rule" ||
		yamlVariables["JOB_RULE"] != "job-rule" || pipelineVariables["OVERLAP"] != "supplied" {
		t.Fatalf("forwarding env=%v yaml=%v pipeline=%v", environment, yamlVariables, pipelineVariables)
	}
	if _, exists := yamlVariables["PIPELINE"]; exists {
		t.Fatal("pipeline-only variable leaked into YAML forwarding")
	}
	if _, exists := yamlVariables["CI_JOB_NAME"]; exists {
		t.Fatal("predefined variable leaked into YAML forwarding")
	}
	if _, exists := pipelineVariables["GLOBAL"]; exists {
		t.Fatal("YAML-only variable leaked into pipeline forwarding")
	}
}

func TestKeywordTriggerSkipsRunnerDefaultsButRejectsExplicitScripts(t *testing.T) {
	var config map[string]any
	if err := yaml.Unmarshal([]byte(`
before_script: [echo global-before]
after_script: [echo global-after]
default:
  image: alpine:3.20
  tags: [runner]
  timeout: 1 minute
  retry: 1
  interruptible: true
  variables: {DEFAULT_VAR: inherited}
bridge:
  trigger: {include: child.yml, strategy: mirror}
ordinary:
  script: echo ordinary
`), &config); err != nil {
		t.Fatal(err)
	}
	metadata := &lowerMetadata{trigger: func(name string, raw any, env, yaml, pipeline map[string]string) (*workflow.Trigger, error) {
		if env["DEFAULT_VAR"] != "inherited" {
			t.Errorf("trigger lost default:variables extension: %v", env)
		}
		return &workflow.Trigger{Strategy: "mirror"}, nil
	}}
	jobs, diagnostics := lower(config, ".", fstest.MapFS{}, nil, engine.InvocationContext{}, nil, &pathglob.Budget{}, "/bin/sh", metadata)
	if len(diagnostics) != 0 || len(jobs) != 2 {
		t.Fatalf("jobs=%v diagnostics=%v", jobs, diagnostics)
	}
	bridge, ordinary := jobs[0], jobs[1]
	if bridge.Trigger == nil || !bridge.Interruptible || bridge.Action.Image != "" || bridge.Action.Timeout != 0 ||
		len(bridge.Tags) != 0 || bridge.Retries != 0 {
		t.Fatalf("trigger inherited inapplicable defaults: %#v", bridge)
	}
	if ordinary.Trigger != nil || ordinary.Action.Image != "alpine:3.20" || !strings.Contains(strings.Join(ordinary.Action.Args, " "), "global-before") ||
		!strings.Contains(strings.Join(ordinary.Action.Args, " "), "global-after") {
		t.Fatalf("ordinary job lost defaults: %#v", ordinary)
	}
	for _, key := range []string{"script", "before_script", "after_script", "services"} {
		_, _, err := lowerKeywords("bridge", map[string]any{"trigger": map[string]any{"include": "child.yml"}, key: []any{"echo explicit"}}, nil, nil, "/bin/sh", metadata, triggerVariables{})
		if err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("explicit trigger %s error = %v", key, err)
		}
	}
}

func TestKeywordPagesFalseDisablesLegacyPublicationWithoutBlocking(t *testing.T) {
	jobs, metadata, diagnostics := lowerKeywordFixture(t, `
pages:
  script: echo ordinary
  pages: false
ordinary:
  script: echo ordinary
  pages: false
`, nil, engine.InvocationContext{})
	if len(diagnostics) != 0 || len(jobs) != 2 || len(metadata.warnings) != 2 {
		t.Fatalf("jobs=%v warnings=%v diagnostics=%v", jobs, metadata.warnings, diagnostics)
	}
	for _, job := range jobs {
		if len(job.Requirements) != 0 || job.Action.Path == "" {
			t.Errorf("pages:false blocked ordinary job: %#v", job)
		}
	}
	for _, warning := range metadata.warnings {
		if !strings.Contains(warning.Message, "publication is disabled") {
			t.Errorf("missing explicit disable warning: %#v", warning)
		}
	}
}

func TestKeywordEnvironmentProvidesDeterministicScriptBindings(t *testing.T) {
	shell, shellAvailable := findKeywordTestShell()
	jobs, _, diagnostics := lowerKeywordFixtureWithShell(t, `
job:
  variables: {TARGET: staging, SLUG_COPY: "slug-$CI_ENVIRONMENT_SLUG", TIER_COPY: "$CI_ENVIRONMENT_TIER"}
  resource_group: "$CI_ENVIRONMENT_SLUG-$CI_ENVIRONMENT_TIER"
  environment:
    name: review/$TARGET
    url: https://example.test/$CI_ENVIRONMENT_NAME/$CI_ENVIRONMENT_TIER
    action: verify
    deployment_tier: $TARGET_TIER
  script:
    - test "$CI_ENVIRONMENT_NAME" = review/staging
    - test "$CI_ENVIRONMENT_URL" = https://example.test/review/staging/production
    - test "$CI_ENVIRONMENT_ACTION" = verify
    - test "$CI_ENVIRONMENT_SLUG" = review-staging-idvs3i
    - test "$CI_ENVIRONMENT_TIER" = production
`, map[string]string{"TARGET_TIER": "production"}, engine.InvocationContext{}, shell)
	if len(diagnostics) != 0 || len(jobs) != 1 {
		t.Fatalf("jobs=%v diagnostics=%v", jobs, diagnostics)
	}
	job := jobs[0]
	if job.Action.Env["CI_ENVIRONMENT_NAME"] != job.Environment.Name ||
		job.Action.Env["CI_ENVIRONMENT_URL"] != job.Environment.URL ||
		job.Action.Env["CI_ENVIRONMENT_ACTION"] != job.Environment.Action ||
		job.Action.Env["CI_ENVIRONMENT_TIER"] != "production" || job.Environment.DeploymentTier != "production" {
		t.Fatalf("environment bindings differ from metadata: %#v", job)
	}
	if job.Action.Env["SLUG_COPY"] != "slug-review-staging-idvs3i" || job.Action.Env["TIER_COPY"] != "production" || job.ResourceGroup != "review-staging-idvs3i-production" {
		t.Fatalf("environment variables unavailable during expansion: SLUG_COPY=%q TIER_COPY=%q resource_group=%q", job.Action.Env["SLUG_COPY"], job.Action.Env["TIER_COPY"], job.ResourceGroup)
	}
	if !shellAvailable {
		t.Skip("no POSIX shell found on PATH")
	}
	command := exec.CommandContext(context.Background(), job.Action.Path, job.Action.Args...)
	for name, value := range job.Action.Env {
		command.Env = append(command.Env, name+"="+value)
	}
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("environment bindings missing from script: %v %s", err, output)
	}
}

func TestKeywordEnvironmentDeploymentTierValidation(t *testing.T) {
	for _, value := range []string{"17", "''", "Production", "invalid", "$UNDEFINED"} {
		config := "job:\n  script: echo ok\n  environment:\n    name: production\n    deployment_tier: " + value + "\n"
		jobs, _, diagnostics := lowerKeywordFixture(t, config, nil, engine.InvocationContext{})
		if len(jobs) != 0 || len(diagnostics) != 1 || !strings.Contains(diagnostics[0].Message, "environment:deployment_tier") {
			t.Errorf("tier %q did not fail validation: jobs=%v diagnostics=%v", value, jobs, diagnostics)
		}
	}
	for _, declaration := range []string{"production", "{name: production, deployment_tier: null}"} {
		config := "job:\n  script: echo ok\n  environment: " + declaration + "\n"
		jobs, _, diagnostics := lowerKeywordFixture(t, config, nil, engine.InvocationContext{})
		if len(diagnostics) != 0 || len(jobs) != 1 {
			t.Fatalf("environment %q: jobs=%v diagnostics=%v", declaration, jobs, diagnostics)
		}
		if jobs[0].Action.Env["CI_ENVIRONMENT_TIER"] != "production" || jobs[0].Environment.DeploymentTier != "production" {
			t.Errorf("environment %q did not infer production: %#v", declaration, jobs[0])
		}
	}
}

func TestKeywordEnvironmentInfersTierInGitLabOrder(t *testing.T) {
	const config = `
job:
  script: echo ok
  variables: {COPY: "$CI_ENVIRONMENT_TIER"}
  environment:
    name: $TARGET
    url: https://$CI_ENVIRONMENT_TIER.example.test
`
	for name, want := range map[string]string{
		"REVIEW/production": "development",
		"quality-prod":      "testing",
		"nonprod":           "staging",
		"LIVE":              "production",
		"customer-portal":   "other",
	} {
		jobs, _, diagnostics := lowerKeywordFixture(t, config, map[string]string{"TARGET": name}, engine.InvocationContext{})
		if len(diagnostics) != 0 || len(jobs) != 1 {
			t.Fatalf("environment %q: jobs=%v diagnostics=%v", name, jobs, diagnostics)
		}
		job := jobs[0]
		if job.Environment.DeploymentTier != want || job.Action.Env["COPY"] != want || job.Environment.URL != "https://"+want+".example.test" {
			t.Errorf("environment %q should infer %q: %#v", name, want, job)
		}
	}
}

func TestKeywordEnvironmentSlugFollowsGitLab(t *testing.T) {
	config := "job:\n  script: echo ok\n  environment:\n    name: PRODUCTION\n    url: https://$CI_ENVIRONMENT_SLUG.example.test\n"
	jobs, _, diagnostics := lowerKeywordFixture(t, config, nil, engine.InvocationContext{})
	if len(diagnostics) != 0 || len(jobs) != 1 || jobs[0].Environment.URL != "https://production-vl4voz.example.test" {
		t.Fatalf("derived slug: jobs=%v diagnostics=%v", jobs, diagnostics)
	}
	jobs, _, diagnostics = lowerKeywordFixture(t, config, map[string]string{"CI_ENVIRONMENT_SLUG": "provided-slug"}, engine.InvocationContext{})
	if len(diagnostics) != 0 || len(jobs) != 1 || jobs[0].Environment.URL != "https://provided-slug.example.test" ||
		jobs[0].Action.Env["CI_ENVIRONMENT_SLUG"] != "provided-slug" {
		t.Fatalf("explicit slug context was not honored: jobs=%v diagnostics=%v", jobs, diagnostics)
	}
	config = "job:\n  script: echo ok\n  environment:\n    name: review-$CI_ENVIRONMENT_SLUG\n"
	jobs, _, diagnostics = lowerKeywordFixture(t, config, nil, engine.InvocationContext{})
	if len(jobs) != 0 || len(diagnostics) != 1 || !strings.Contains(diagnostics[0].Message, "derived from the name") {
		t.Fatalf("self-referential slug was expanded: jobs=%v diagnostics=%v", jobs, diagnostics)
	}
}

func TestKeywordEnvironmentBindingsAgreeWithSuppliedName(t *testing.T) {
	config := "job:\n  script: echo ok\n  variables:\n    COPY: $CI_ENVIRONMENT_NAME\n  environment: production\n"
	jobs, _, diagnostics := lowerKeywordFixture(t, config, map[string]string{"CI_ENVIRONMENT_NAME": "custom"}, engine.InvocationContext{})
	if len(diagnostics) != 0 || len(jobs) != 1 {
		t.Fatalf("jobs=%v diagnostics=%v", jobs, diagnostics)
	}
	if env := jobs[0].Action.Env; env["COPY"] != "production" || env["CI_ENVIRONMENT_NAME"] != "production" {
		t.Fatalf("COPY=%q CI_ENVIRONMENT_NAME=%q, want both production", env["COPY"], env["CI_ENVIRONMENT_NAME"])
	}
}

func TestKeywordTriggerAfterArtifactProducerKeepsOnlyOrdering(t *testing.T) {
	child, err := workflow.New([]workflow.Job{{ID: "child", Action: workflow.Command{Path: "/bin/sh", Args: []string{"-c", "echo child"}}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		need string
	}{
		{"stage-ordering", ""},
		{"plain-needs", "  needs: [producer]\n"},
		{"mapping-needs-default-artifacts", "  needs: [{job: producer}]\n"},
		{"mapping-needs-disabled-artifacts", "  needs: [{job: producer, artifacts: false}]\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var config map[string]any
			if err := yaml.Unmarshal([]byte(`
default:
  image: alpine:3.20
  tags: [runner]
  artifacts: {paths: [output]}
  cache: {paths: [cache]}
  hooks: {pre_get_sources_script: echo prepare}
producer:
  stage: build
  script: echo producer
bridge:
  stage: test
  trigger: {include: child.yml, strategy: mirror}
`+test.need), &config); err != nil {
				t.Fatal(err)
			}
			metadata := &lowerMetadata{trigger: func(name string, raw any, env, yaml, pipeline map[string]string) (*workflow.Trigger, error) {
				return &workflow.Trigger{Workflow: &child, Strategy: "mirror"}, nil
			}}
			jobs, diagnostics := lower(config, ".", fstest.MapFS{}, nil, engine.InvocationContext{}, nil, &pathglob.Budget{}, "/bin/sh", metadata)
			if len(diagnostics) != 0 || len(jobs) != 2 {
				t.Fatalf("jobs=%v diagnostics=%v", jobs, diagnostics)
			}
			graph, err := workflow.New(jobs)
			if err != nil {
				t.Fatalf("frontend violated trigger workflow invariants: %v", err)
			}
			bridge, _ := graph.Job("bridge")
			if len(bridge.Dependencies) != 1 || bridge.Dependencies[0].JobID != "producer" {
				t.Fatalf("trigger lost producer ordering: %#v", bridge.Dependencies)
			}
			if bridge.Artifacts != nil || len(bridge.Caches) != 0 || bridge.Hooks != nil || len(bridge.Tags) != 0 || bridge.Action.Image != "" {
				t.Fatalf("trigger became a runner job/artifact consumer: %#v", bridge)
			}
		})
	}
}

func TestKeywordTriggerRejectsExplicitOperationalAndArtifactTransfers(t *testing.T) {
	for _, keyword := range []string{"artifacts", "cache", "hooks", "secrets", "environment", "image", "tags", "retry", "timeout", "dependencies"} {
		raw := map[string]any{"trigger": map[string]any{"include": "child.yml"}, keyword: nil}
		_, _, err := lowerKeywords("bridge", raw, nil, nil, "/bin/sh", &lowerMetadata{}, triggerVariables{})
		if err == nil || !strings.Contains(err.Error(), keyword) {
			t.Errorf("trigger silently accepted operational %s: %v", keyword, err)
		}
	}
	for _, needs := range []string{
		"  needs: [{job: producer, artifacts: true}]\n",
		"  rules:\n    - when: always\n      needs: [{job: producer, artifacts: true}]\n",
	} {
		var config map[string]any
		if err := yaml.Unmarshal([]byte("producer:\n  stage: build\n  script: echo producer\nbridge:\n  trigger: {include: child.yml}\n"+needs), &config); err != nil {
			t.Fatal(err)
		}
		metadata := &lowerMetadata{trigger: func(name string, raw any, env, yaml, pipeline map[string]string) (*workflow.Trigger, error) {
			return &workflow.Trigger{}, nil
		}}
		jobs, diagnostics := lower(config, ".", fstest.MapFS{}, nil, engine.InvocationContext{}, nil, &pathglob.Budget{}, "/bin/sh", metadata)
		if len(jobs) != 0 || len(diagnostics) != 1 || !strings.Contains(diagnostics[0].Message, "cross-pipeline artifact transfer") {
			t.Fatalf("trigger artifact transfer was not rejected: jobs=%v diagnostics=%v", jobs, diagnostics)
		}
	}
}
