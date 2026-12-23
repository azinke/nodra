package gitlab

import (
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestServerDefaultsDefaultPortAndPredefinedOverride(t *testing.T) {
	endpoint, err := url.Parse("https://gitlab.com")
	if err != nil {
		t.Fatal(err)
	}
	provided := map[string]string{"CI_SERVER_HOST": "custom.example"}
	values := serverDefaults(endpoint, provided)
	if values["CI_SERVER_HOST"] != "custom.example" || values["CI_SERVER_FQDN"] != "gitlab.com" ||
		values["CI_SERVER_PORT"] != "443" || values["CI_SERVER_PROTOCOL"] != "https" ||
		values["CI_SERVER_URL"] != "https://gitlab.com" {
		t.Fatalf("unexpected server defaults: %v", values)
	}
	if len(provided) != 1 {
		t.Fatalf("caller predefined variables mutated: %v", provided)
	}
}

func TestPredefinedSlugsMatchGitLab(t *testing.T) {
	// Expected values come from GitLab's Ruby implementations.
	for name, want := range map[string]string{
		"review/staging":            "review-staging-idvs3i",
		"production":                "production",
		"PRODUCTION":                "production-vl4voz",
		"staging-12345678901234567": "staging-123456789-s729ne",
		"9-staging-123456789012345": "env-9-staging-123-f6hm7j",
		"foo-":                      "foo",
		"":                          "env-qhkd3p",
		"İstanbul":                  "i-stanbul-iw30d7",
	} {
		if got := environmentSlug(name); got != want {
			t.Errorf("environmentSlug(%q) = %q, want %q", name, got, want)
		}
	}
	long := ""
	for range 70 {
		long += "x"
	}
	for value, want := range map[string]string{
		"feature/My_Branch.v2":  "feature-my-branch-v2",
		"--Feature--":           "feature",
		long:                    long[:63],
		"İx":                    "i-x",
		"build: [linux, amd64]": "build---linux--amd64",
	} {
		if got := slugify(value); got != want {
			t.Errorf("slugify(%q) = %q, want %q", value, got, want)
		}
	}
}

func TestJobGroupNameMatchesGitLab(t *testing.T) {
	// Cases from GitLab's gitlab-utils job_spec.rb.
	for name, want := range map[string]string{
		"rspec1":                               "rspec1",
		"rspec1 0/2":                           "rspec1",
		"rspec:windows":                        "rspec:windows",
		"rspec:windows 0":                      "rspec:windows 0",
		"rspec:windows 0 2/2":                  "rspec:windows 0",
		"rspec:windows 0 1 2/2":                "rspec:windows",
		"rspec:windows 0 1 name [aws] 2/2":     "rspec:windows 0 1 name",
		"rspec:windows 0:1":                    "rspec:windows",
		"rspec:windows 0 : / 1 name":           "rspec:windows 0 : / 1 name",
		"0 :/ 1 name ruby":                     "0 :/ 1 name ruby",
		"rspec: [aws] 0/1":                     "rspec",
		"rspec:linux: [aws, max memory, data]": "rspec:linux",
		"rspec: [inception: [something, other thing], value]": "rspec",
		"rspec:windows: [name, 0/1] 0/1":                      "rspec:windows",
		"rspec windows & linux: [ruby, 3.5]":                  "rspec windows & linux",
	} {
		if got := jobGroupName(name); got != want {
			t.Errorf("jobGroupName(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestPipelineDefaultsDeriveServerURLs(t *testing.T) {
	const server, api = "https://gitlab.example", "https://gitlab.example/api/v4"
	for name, test := range map[string]struct {
		supplied, predefined map[string]string
		project, api         string
	}{
		"unknown server":  {predefined: map[string]string{"CI_PROJECT_PATH": "group/app"}},
		"unknown project": {predefined: map[string]string{"CI_SERVER_URL": server}, api: api},
		"known project": {predefined: map[string]string{"CI_SERVER_URL": server, "CI_PROJECT_PATH": "group/app"},
			project: server + "/group/app", api: api},
		"supplied project": {supplied: map[string]string{"CI_PROJECT_PATH": "fork/app"},
			predefined: map[string]string{"CI_SERVER_URL": server, "CI_PROJECT_PATH": "group/app"},
			project:    server + "/fork/app", api: api},
		"local publication": {predefined: map[string]string{"CI_SERVER_URL": server, "CI_API_V4_URL": "http://127.0.0.1:1/api/v4"},
			api: "http://127.0.0.1:1/api/v4"},
	} {
		defaults := pipelineDefaults(test.supplied, test.predefined)
		if defaults["CI_PROJECT_URL"] != test.project || defaults["CI_API_V4_URL"] != test.api {
			t.Errorf("%s: CI_PROJECT_URL = %q, CI_API_V4_URL = %q", name, defaults["CI_PROJECT_URL"], defaults["CI_API_V4_URL"])
		}
	}
}

func loadPredefinedFixture(t *testing.T, frontend Frontend, request engine.LoadRequest, files map[string]string) map[string]workflow.Job {
	t.Helper()
	request.Workspace, request.Offline = t.TempDir(), true
	for name, content := range files {
		path := filepath.Join(request.Workspace, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var jobs map[string]workflow.Job
	for range 2 {
		result, err := frontend.Load(t.Context(), request)
		if err != nil || hasDiagnosticErrors(result.Diagnostics) {
			t.Fatalf("load = %#v, %v", result.Diagnostics, err)
		}
		loaded := make(map[string]workflow.Job)
		for _, job := range result.Workflow.Jobs() {
			loaded[job.ID] = job
		}
		if jobs != nil && !reflect.DeepEqual(jobs, loaded) {
			t.Fatalf("loading twice gave different jobs: %#v and %#v", jobs, loaded)
		}
		jobs = loaded
	}
	return jobs
}

func TestConfigPathIsRelativeToTheProjectRoot(t *testing.T) {
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, ".gitlab-ci.yml"), []byte("job: {script: echo project}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	jobs := loadPredefinedFixture(t, Frontend{Projects: map[string]ProjectWorkspace{"group/other": {Directory: project}}},
		engine.LoadRequest{File: "ci/main.yml"}, map[string]string{
			"ci/main.yml": `
job: {script: echo job}
custom: {script: echo custom, variables: {CI_CONFIG_PATH: custom.yml}}
excluded: {script: echo excluded, rules: [{if: '$CI_CONFIG_PATH != "ci/main.yml"'}]}
child: {trigger: {include: ci/child.yml}}
other: {trigger: group/other}
`,
			"ci/child.yml": "job: {script: echo child}\n",
		})
	if _, exists := jobs["excluded"]; exists {
		t.Error("rules did not see CI_CONFIG_PATH")
	}
	for name, want := range map[string]string{"job": "ci/main.yml", "custom": "custom.yml"} {
		if got := jobs[name].Action.Env["CI_CONFIG_PATH"]; got != want {
			t.Errorf("%s: CI_CONFIG_PATH = %q, want %q", name, got, want)
		}
	}
	for name, want := range map[string]string{"child": "ci/main.yml", "other": ".gitlab-ci.yml"} {
		child, _ := jobs[name].Trigger.Workflow.Job("job")
		if got := child.Action.Env["CI_CONFIG_PATH"]; got != want {
			t.Errorf("%s: CI_CONFIG_PATH = %q, want %q", name, got, want)
		}
	}
}

func TestAttemptVariablesAreDeferredToTheJob(t *testing.T) {
	const id, started = workflow.AttemptIDPlaceholder, workflow.AttemptStartPlaceholder
	jobs := loadPredefinedFixture(t, Frontend{LocalPublish: "http://127.0.0.1:1/api/v4"}, engine.LoadRequest{File: ".gitlab-ci.yml", Variables: map[string]string{"SUPPLIED": "yes"}}, map[string]string{
		".gitlab-ci.yml": `
stages: [build, test, deploy]
variables: {LOG: "log-$CI_JOB_ID"}
job:
  stage: build
  script: echo job
  variables: {STAMP: "$CI_JOB_STARTED_AT/$CI_BUILDS_DIR"}
  image: {name: "alpine:3$CI_JOB_ID", docker: {user: "user$CI_JOB_ID"}}
  tags: ["linux$CI_JOB_ID$CI_BUILDS_DIR"]
  resource_group: "group$CI_JOB_STARTED_AT"
  environment: {name: "review$CI_JOB_ID", url: "https://app.example/$LOG"}
  services: [{name: "redis:7$CI_JOB_ID", alias: "db$CI_JOB_ID", variables: {OWNER: "$CI_JOB_ID"}}]
  cache: {key: "$CI_JOB_ID$CI_BUILDS_DIR", fallback_keys: ["old-$CI_JOB_ID"], paths: ["cache-$CI_JOB_ID"]}
  artifacts: {name: "$CI_BUILDS_DIR$CI_JOB_ID", paths: ["$LOG"], reports: {dotenv: "$CI_JOB_ID.env"}}
  release: {tag_name: "v$CI_JOB_ID", description: x, released_at: $CI_JOB_STARTED_AT}
consumer: {stage: deploy, script: echo consumer}
steps: {run: [{name: one, script: echo step, env: {OWNER: "$CI_JOB_ID"}}]}
yaml: {script: echo yaml, variables: {CI_JOB_ID: "7", CI_BUILDS_DIR: /custom}}
matrix: {script: echo matrix, parallel: 2}
excluded: {script: echo excluded, rules: [{if: $CI_JOB_ID}, {if: $CI_JOB_STARTED_AT}, {if: $CI_BUILDS_DIR}]}
child:
  stage: deploy
  variables: {PARENT: "id=$CI_JOB_ID"}
  trigger: {include: child.yml}
`,
		"child.yml": "job: {script: echo child}\n",
	})
	if _, exists := jobs["excluded"]; exists {
		t.Error("rules saw attempt variables")
	}
	job := jobs["job"]
	for name, want := range map[string]string{
		"CI_JOB_ID": id, "CI_JOB_STARTED_AT": started, "CI_BUILDS_DIR": workflow.WorkspaceParentPlaceholder,
		"LOG": "log-" + id, "STAMP": started + "/" + workflow.WorkspaceParentPlaceholder,
		"CI_ENVIRONMENT_URL": "https://app.example/log-", "CI_JOB_IMAGE": "alpine:3",
	} {
		if got := job.Action.Env[name]; got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if script := strings.Join(job.Action.Args, " "); !strings.Contains(script, `"v`+id+`"`) || !strings.Contains(script, `"released_at":"`+started+`"`) {
		t.Errorf("release command = %s", script)
	}
	for name, values := range map[string][2]any{
		"image":          {job.Action.Image, "alpine:3"},
		"user":           {job.Action.ImageOptions.User, "user"},
		"tags":           {job.Tags, []string{"linux"}},
		"resource group": {job.ResourceGroup, "group"},
		"environment":    {job.Environment.Name + " " + job.Environment.URL, "review https://app.example/log-"},
		"service image":  {job.Services[0].Image, "redis:7"},
		"service names":  {job.Services[0].Aliases, []string{"redis", "db"}},
		"service":        {job.Services[0].Variables, map[string]string{"OWNER": id}},
		"cache":          {job.Caches[0].Key, id},
		"fallback":       {job.Caches[0].FallbackKeys, []string{"old-" + id}},
		"cache paths":    {job.Caches[0].Paths, []string{"cache-" + id}},
		"artifact name":  {job.Artifacts.Name, id},
		"artifact paths": {job.Artifacts.Paths, []string{"log-" + id}},
		"dotenv":         {job.Artifacts.DotenvReports, []string{id + ".env"}},
		"dotenv input":   {jobs["consumer"].Artifacts.DotenvInputs, []string{id + ".env"}},
		"step":           {jobs["steps"].Steps[0].Command.Env["OWNER"], id},
		"yaml":           {jobs["yaml"].Action.Env["CI_JOB_ID"] + jobs["yaml"].Action.Env["CI_BUILDS_DIR"], "7/custom"},
		"matrix":         {jobs["matrix 1/2"].Action.Env["CI_JOB_ID"], id},
	} {
		if !reflect.DeepEqual(values[0], values[1]) {
			t.Errorf("%s = %#v, want %#v", name, values[0], values[1])
		}
	}
	child, _ := jobs["child"].Trigger.Workflow.Job("job")
	if child.Action.Env["PARENT"] != "id=" || child.Action.Env["CI_JOB_ID"] != id {
		t.Errorf("child environment = %v", child.Action.Env)
	}

	supplied := loadPredefinedFixture(t, Frontend{}, engine.LoadRequest{File: ".gitlab-ci.yml", Variables: map[string]string{"CI_JOB_ID": "42"}},
		map[string]string{".gitlab-ci.yml": "job: {script: echo job, rules: [{if: '$CI_JOB_ID == \"42\"'}]}\n"})
	if got := supplied["job"].Action.Env["CI_JOB_ID"]; got != "42" {
		t.Errorf("supplied CI_JOB_ID = %q", got)
	}
}
