package json_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	frontend "github.com/azinke/nodra/pkg/frontend/json"
	"github.com/azinke/nodra/pkg/workflow"
)

func load(t *testing.T, input string) engine.LoadResult {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "workflow.json"), []byte(input), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := (frontend.Frontend{}).Load(context.Background(), engine.LoadRequest{File: "workflow.json", Workspace: dir, Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestLoadPoliciesAndSourceManifest(t *testing.T) {
	result := load(t, `{"version":1,"jobs":[
		{"id":"build","command":{"path":"go","args":["test","./..."],"env":{"MODE":"test"},"timeout":"5s"},"retries":2,"secrets":{"token":"API_TOKEN"},"secret_files":["API_TOKEN"]},
		{"id":"report","command":{"path":"true","dir":"sub"},"dependencies":[{"job":"build","condition":"always"}],"manual":true,"allow_failure":true},
		{"id":"publish","command":{"path":"true"},"dependencies":[{"job":"report","condition":"success_or_skipped"}]}
	]}`)
	if len(result.Diagnostics) != 0 || result.Workflow.Len() != 3 {
		t.Fatalf("load: %#v", result)
	}
	build, _ := result.Workflow.Job("build")
	report, _ := result.Workflow.Job("report")
	publish, _ := result.Workflow.Job("publish")
	if build.Action.Timeout != 5*time.Second || build.Action.Env["MODE"] != "test" || build.Retries != 2 ||
		build.Secrets["token"] != "API_TOKEN" || len(build.SecretFiles) != 1 || build.SecretFiles[0] != "API_TOKEN" ||
		!report.Manual || !report.AllowFailure || report.Dependencies[0].Condition != workflow.Always ||
		publish.Dependencies[0].Condition != workflow.OnSuccessOrSkipped {
		t.Fatalf("lost policy or action: %#v %#v %#v", build, report, publish)
	}
	if len(result.Sources) != 1 || !filepath.IsAbs(result.Sources[0].Identity) || len(result.Sources[0].Digest) != 64 {
		t.Fatalf("missing manifest: %#v", result.Sources)
	}
}

func TestLoadImageBackedCommand(t *testing.T) {
	result := load(t, `{"version":1,"jobs":[{"id":"build","tags":["container"],"command":{
		"path":"sh","args":["-c","echo ok"],"image":"alpine:3","image_entrypoint":[""],
		"image_options":{"platform":"arm64/v8","user":"1000:1000","pull_policy":["always","never"],"shell_stdin":true}
	}}]}`)
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load: %#v", result.Diagnostics)
	}
	job, _ := result.Workflow.Job("build")
	if job.Action.Image != "alpine:3" || len(job.Action.ImageEntrypoint) != 1 || job.Action.ImageEntrypoint[0] != "" {
		t.Fatalf("image not retained: %#v", job.Action)
	}
	options := job.Action.ImageOptions
	if options == nil || options.Platform != "arm64/v8" || options.User != "1000:1000" || !options.ShellStdin ||
		strings.Join(options.PullPolicy, ",") != "always,never" {
		t.Fatalf("image options not retained: %+v", options)
	}
}

func TestLoadProviderNeutralMetadataWithoutVariableValues(t *testing.T) {
	result := load(t, `{"version":1,"name":"Release","variables":{
		"TARGET":{"description":"Deployment destination","options":["staging","production"],"expand":false}
	},"jobs":[{"id":"deploy","description":"Deploy the application","command":{"path":"deploy"}}]}`)
	if len(result.Diagnostics) != 0 || result.Workflow.Name() != "Release" {
		t.Fatalf("workflow metadata: %#v", result)
	}
	job, ok := result.Workflow.Job("deploy")
	variables := result.Workflow.Variables()
	if !ok || job.Description != "Deploy the application" || len(variables) != 1 ||
		variables[0].Name != "TARGET" || variables[0].Description != "Deployment destination" ||
		len(variables[0].Options) != 2 || variables[0].Options[1] != "production" ||
		variables[0].Expand == nil || *variables[0].Expand {
		t.Fatalf("metadata was not preserved: job=%#v variables=%#v", job, variables)
	}
}

func TestLoadStepsChildPipelinesAndLocalCapabilities(t *testing.T) {
	result := load(t, `{"version":1,"jobs":[
		{"id":"build","command":{"env":{"MODE":"test"},"timeout":"1m"},"tags":["linux","build"],
		 "steps":[{"name":"compile","command":{"path":"go","args":["build","./..."]}},
		          {"name":"test","command":{"path":"go","args":["test","./..."]}}],
		 "coverage":"coverage: ([0-9.]+)%","hooks":{"pre_get_sources":[{"path":"echo","args":["before sources"]}]},
		 "environment":{"name":"local/test","action":"verify","deployment_tier":"integration preview"}},
		{"id":"child","trigger":{"strategy":"mirror","workflow":{"version":1,"jobs":[
			{"id":"nested","command":{"path":"true"}}
		]}}}
	]}`)
	if len(result.Diagnostics) > 0 {
		t.Fatalf("load: %#v", result.Diagnostics)
	}
	build, _ := result.Workflow.Job("build")
	child, _ := result.Workflow.Job("child")
	if len(build.Steps) != 2 || build.Steps[1].Name != "test" ||
		build.Action.Timeout != time.Minute || len(build.Tags) != 2 ||
		build.Hooks == nil || len(build.Hooks.PreGetSources) != 1 ||
		build.Environment == nil || build.Environment.Action != "verify" || build.Environment.DeploymentTier != "integration preview" ||
		child.Trigger == nil || child.Trigger.Workflow.Len() != 1 || child.Trigger.Strategy != "mirror" {
		t.Fatalf("lost local capability contracts: %#v %#v", build, child)
	}
}

func TestRejectMalformedLocalExecutionContracts(t *testing.T) {
	for _, input := range []string{
		`{"version":1,"jobs":[{"id":"x","steps":[{"name":"a","command":{"path":"true","timeout":"bad"}}]}]}`,
		`{"version":1,"jobs":[{"id":"x","trigger":{"strategy":"mirror"}}]}`,
		`{"version":1,"jobs":[{"id":"x","trigger":{"workflow":{"version":2,"jobs":[]}}}]}`,
		`{"version":1,"jobs":[{"id":"x","command":{"env":{"MODE":"ignored"}},"trigger":{"workflow":{"version":1,"jobs":[{"id":"child","command":{"path":"true"}}]}}}]}`,
		`{"version":1,"jobs":[{"id":"x","command":{"path":"true"},"environment":{"name":"x","auto_stop_in":"-1s"}}]}`,
		`{"version":1,"jobs":[{"id":"x","command":{"path":"true"},"environment":{"name":"x","deployment_tier":"prod\npreview"}}]}`,
		`{"version":1,"jobs":[{"id":"x","command":{"path":"true"},"environment":{"name":"x","deployment_tier":""}}]}`,
		`{"version":1,"jobs":[{"id":"x","steps":[{"Name":"a","command":{"path":"true"}}]}]}`,
		`{"version":1,"jobs":[{"id":"x","command":{"path":"true"},"hooks":{"pre_get_sources":[{"path":"true","extra":1}]}}]}`,
	} {
		result := load(t, input)
		if len(result.Diagnostics) == 0 || result.Workflow.Len() != 0 {
			t.Fatalf("malformed execution contract accepted: %s", input)
		}
	}
}

func TestRejectAmbiguousAndUnsupportedInput(t *testing.T) {
	for _, input := range []string{
		`{"version":2,"jobs":[]}`,
		`{"version":1,"jobs":[]}`,
		`{"version":1,"jobs":[{"id":"x","image":"alpine","command":{"path":"true"}}]}`,
		`{"version":1,"version":1,"jobs":[{"id":"x","command":{"path":"true"}}]}`,
		`{"VERSION":1,"jobs":[{"id":"x","command":{"path":"true"}}]}`,
		`{"version":1,"jobs":[{"ID":"x","command":{"path":"true"}}]}`,
		`{"version":1,"jobs":[{"id":"x","command":{"path":"true","PATH":"false"}}]}`,
		`{"version":1,"jobs":[{"id":"x","command":{"path":"true"},"manual":null}]}`,
		`{"version":1,"variables":{"TARGET":{"value":"runtime-secret"}},"jobs":[{"id":"x","command":{"path":"true"}}]}`,
		`{"version":1,"jobs":[{"id":"x","command":{"path":"true","env":{"MODE":null}}}]}`,
		`{"version":1,"jobs":[{"id":"x","command":{"path":"true"},"secrets":{"token":null}}]}`,
		`{"version":1,"jobs":[{"id":"x","command":{"path":"true"},"secrets":{"token":"TOKEN","token":"OTHER"}}]}`,
		`{"version":1,"jobs":[{"id":"x","command":{"path":"true","env":{"TOKEN":"plain"}},"secrets":{"token":"TOKEN"}}]}`,
		`{"version":1,"jobs":[{"id":"x","command":{"path":"true","path":"false"}}]}`,
		`{"version":1,"jobs":[{"id":"x","command":{"path":"true","timeout":"-1s"}}]}`,
		`{"version":1,"jobs":[{"id":"x","command":{"path":"true"},"dependencies":[{"job":"missing"}]}]}`,
		`{"version":1,"jobs":[{"id":"x","command":{"path":"true"}}]} {}`,
		`{"version":1,"jobs":[{"id":"x","command":{"path":"true"}}]} trailing`,
		strings.Repeat(" ", frontend.MaxSourceBytes+1),
	} {
		t.Run(input[:min(len(input), 65)], func(t *testing.T) {
			result := load(t, input)
			if len(result.Diagnostics) == 0 || result.Workflow.Len() != 0 {
				t.Fatalf("unsupported input accepted: %#v", result)
			}
		})
	}
}

func TestNestingLimitReturnsActionableDiagnostic(t *testing.T) {
	for _, input := range []string{
		strings.Repeat("[", 17) + "0" + strings.Repeat("]", 17),
		strings.Repeat("[", 1<<20),
	} {
		result := load(t, input)
		if len(result.Diagnostics) != 1 || !strings.Contains(result.Diagnostics[0].Message, "nesting exceeds 16 levels") {
			t.Fatalf("missing depth-limit diagnostic: %#v", result.Diagnostics)
		}
	}
}

func TestLoadCancellationAndMissingFile(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (frontend.Frontend{}).Load(ctx, engine.LoadRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	if _, err := (frontend.Frontend{}).Load(context.Background(), engine.LoadRequest{File: filepath.Join(t.TempDir(), "missing")}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing input: %v", err)
	}
	result, err := (frontend.Frontend{}).Load(context.Background(), engine.LoadRequest{File: t.TempDir()})
	if err != nil || len(result.Diagnostics) == 0 {
		t.Fatalf("non-regular source accepted: %#v %v", result, err)
	}
}

func TestLoadArtifactsAndCaches(t *testing.T) {
	result := load(t, `{"version":1,"jobs":[
		{"id":"build","command":{"path":"make"},"artifacts":{"paths":["dist/"],"exclude":["dist/*.tmp"],"when":"always"},
		 "caches":[{"key":"deps","fallback_keys":["main"],"paths":["vendor/"],"policy":"pull"}]},
		{"id":"test","command":{"path":"true"},"dependencies":[{"job":"build"}],"artifacts":{"producers":["build"]}}
	]}`)
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load: %#v", result.Diagnostics)
	}
	build, _ := result.Workflow.Job("build")
	test, _ := result.Workflow.Job("test")
	if build.Artifacts == nil || build.Artifacts.Paths[0] != "dist/" || build.Artifacts.Exclude[0] != "dist/*.tmp" ||
		build.Artifacts.When != "always" || len(build.Caches) != 1 || build.Caches[0].Key != "deps" ||
		build.Caches[0].FallbackKeys[0] != "main" || build.Caches[0].Policy != workflow.CachePull ||
		test.Artifacts == nil || test.Artifacts.Producers[0] != "build" {
		t.Fatalf("artifact or cache lowering: %#v %#v", build, test)
	}
	for name, input := range map[string]string{
		"unknown artifact member": `{"version":1,"jobs":[{"id":"a","command":{"path":"true"},"artifacts":{"name":"x"}}]}`,
		"unknown cache member":    `{"version":1,"jobs":[{"id":"a","command":{"path":"true"},"caches":[{"key":"k","paths":["p"],"bogus":true}]}]}`,
		"unordered producer":      `{"version":1,"jobs":[{"id":"a","command":{"path":"true"},"artifacts":{"paths":["p"]}},{"id":"b","command":{"path":"true"},"artifacts":{"producers":["a"]}}]}`,
		"upstream producer":       `{"version":1,"jobs":[{"id":"a","command":{"path":"true"},"artifacts":{"upstream":[{"run_id":"0123456789abcdef0123456789abcdef","job":"b"}]}}]}`,
	} {
		if result := load(t, input); len(result.Diagnostics) == 0 {
			t.Errorf("%s: accepted invalid workflow", name)
		}
	}
}

func TestLoadProjectArtifactsWithProviderDefinedIdentifiers(t *testing.T) {
	result := load(t, `{"version":1,"jobs":[{"id":"consume","command":{"path":"true"},"artifacts":{"projects":[
		{"project":"42","ref":"published","job":"package"},
		{"project":"release artifacts","ref":"published","job":"package"},
		{"project":"container:release","ref":"published","job":"package"},
		{"project":"one","ref":"published","job":"package"},
		{"project":"two","ref":"published","job":"package"},
		{"project":"three","ref":"published","job":"package"}
	]}}]}`)
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load: %#v", result.Diagnostics)
	}
	job, found := result.Workflow.Job("consume")
	if !found || job.Artifacts == nil || len(job.Artifacts.Projects) != 6 ||
		job.Artifacts.Projects[1] != (workflow.ProjectArtifact{Project: "release artifacts", Ref: "published", JobID: "package"}) ||
		len(job.Dependencies) != 0 {
		t.Fatalf("project artifacts: %#v", job)
	}
}

func TestRejectInvalidProjectArtifacts(t *testing.T) {
	for _, projects := range []string{
		`[{"project":"42","job":"package"}]`,
		`[{"project":"   ","ref":"published","job":"package"}]`,
		`[{"project":"42","ref":"published","job":"package\n"}]`,
		`[{"project":"42","ref":"published","job":"package","unknown":true}]`,
		`[{"project":"42","ref":"published","job":"package"},{"project":"42","ref":"published","job":"package"}]`,
	} {
		result := load(t, `{"version":1,"jobs":[{"id":"consume","command":{"path":"true"},"artifacts":{"projects":`+projects+`}}]}`)
		if len(result.Diagnostics) == 0 || result.Workflow.Len() != 0 {
			t.Errorf("accepted invalid project sources %s", projects)
		}
	}
}

func TestLoadPages(t *testing.T) {
	result := load(t, `{"version":1,"jobs":[
		{"id":"site","command":{"path":"make"},"pages":{}},
		{"id":"review","command":{"path":"make"},"artifacts":{"paths":["log.txt"]},
		 "pages":{"publish":"dist","path_prefix":"mr-1","expire_in":"2h"}},
		{"id":"default","command":{"path":"make"},"pages":{"path_prefix":"mr-2"}},
		{"id":"kept","command":{"path":"make"},"pages":{"path_prefix":"mr-3","expire_in":"never"}}
	]}`)
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load: %#v", result.Diagnostics)
	}
	site, _ := result.Workflow.Job("site")
	review, _ := result.Workflow.Job("review")
	if site.Pages == nil || *site.Pages != (workflow.Pages{Publish: "public"}) || strings.Join(site.Artifacts.Paths, ",") != "public" ||
		review.Pages == nil || *review.Pages != (workflow.Pages{Publish: "dist", PathPrefix: "mr-1", ExpireIn: 2 * time.Hour}) ||
		strings.Join(review.Artifacts.Paths, ",") != "log.txt,dist" {
		t.Fatalf("pages lowering: %#v %#v", site, review)
	}
	defaultExpiry, _ := result.Workflow.Job("default")
	kept, _ := result.Workflow.Job("kept")
	if defaultExpiry.Pages.ExpireIn != 24*time.Hour || kept.Pages.ExpireIn != 0 {
		t.Fatalf("prefix expiry: %v %v", defaultExpiry.Pages.ExpireIn, kept.Pages.ExpireIn)
	}
	for name, input := range map[string]string{
		"unknown member": `{"version":1,"jobs":[{"id":"a","command":{"path":"true"},"pages":{"url":"x"}}]}`,
		"bad expiry":     `{"version":1,"jobs":[{"id":"a","command":{"path":"true"},"pages":{"expire_in":"-1h"}}]}`,
		"escaping":       `{"version":1,"jobs":[{"id":"a","command":{"path":"true"},"pages":{"publish":"../x"}}]}`,
		"bad prefix":     `{"version":1,"jobs":[{"id":"a","command":{"path":"true"},"pages":{"path_prefix":"Not Valid"}}]}`,
		"failure only":   `{"version":1,"jobs":[{"id":"a","command":{"path":"true"},"artifacts":{"paths":["public"],"when":"on_failure"},"pages":{}}]}`,
	} {
		if result := load(t, input); len(result.Diagnostics) == 0 {
			t.Errorf("%s: accepted invalid workflow", name)
		}
	}
}
