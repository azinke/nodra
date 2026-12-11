package gitlab_test

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func loadJobs(t *testing.T, content string, files map[string]string) (engine.LoadResult, map[string]workflow.Job) {
	t.Helper()
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", content)
	for name, data := range files {
		write(t, root, name, data)
	}
	result := load(t, root, ".gitlab-ci.yml")
	for _, item := range result.Diagnostics {
		if item.Severity == workflow.SeverityError {
			t.Fatalf("load diagnostics: %s: %s", item.Code, item.Message)
		}
	}
	jobs := make(map[string]workflow.Job)
	for _, job := range result.Workflow.Jobs() {
		jobs[job.ID] = job
	}
	return result, jobs
}

func producers(job workflow.Job) []string {
	if job.Artifacts == nil {
		return nil
	}
	return job.Artifacts.Producers
}

func TestProjectDirResolvesToWorkspacePlaceholder(t *testing.T) {
	_, jobs := loadJobs(t, `variables:
  OUT: $CI_PROJECT_DIR/out
local:
  script: echo "$CI_PROJECT_DIR"
container:
  image: alpine
  script: echo ok
`, nil)
	for _, id := range []string{"local", "container"} {
		job := jobs[id]
		if job.Action.Dir != "" || job.Action.Env["CI_PROJECT_DIR"] != workflow.WorkspacePlaceholder ||
			job.Action.Env["OUT"] != workflow.WorkspacePlaceholder+"/out" {
			t.Fatalf("%s action = %#v", id, job.Action)
		}
	}

	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", "job:\n  script: echo ok\n  artifacts: {paths: [$CI_PROJECT_DIR/dist]}\n")
	result := loadWithVariables(t, root, ".gitlab-ci.yml", map[string]string{"CI_PROJECT_DIR": "/custom"})
	job, _ := result.Workflow.Job("job")
	if job.Action.Env["CI_PROJECT_DIR"] != "/custom" || job.Artifacts == nil || job.Artifacts.Paths[0] != "dist" {
		t.Fatalf("explicit CI_PROJECT_DIR was not kept: %#v %#v", job.Action.Env, job.Artifacts)
	}
}

func TestArtifactsLowerPathsExcludeAndWhen(t *testing.T) {
	result, jobs := loadJobs(t, `build:
  variables:
    OUT: dist
  script: make
  artifacts:
    name: bundle
    expire_in: 1 week
    expose_as: Bundle
    access: developer
    untracked: true
    paths: ["$OUT/", ./bin/app, $CI_PROJECT_DIR/report.txt]
    exclude: ["$OUT/**/*.tmp"]
    when: always
    reports:
      junit: report.xml
`, nil)
	want := &workflow.ArtifactSpec{
		Paths: []string{"dist/", "bin/app", "report.txt"}, Exclude: []string{"dist/**/*.tmp"}, When: artifact.Always, Untracked: true,
		Reports: []artifact.Report{{Type: "junit", Paths: []string{"report.xml"}}},
		Name:    "bundle", ExposeAs: "Bundle", Access: "developer",
	}
	expireIn := 7 * 24 * time.Hour
	want.ExpireIn = &expireIn
	if got := jobs["build"].Artifacts; !reflect.DeepEqual(got, want) {
		t.Fatalf("artifacts = %#v, want %#v", got, want)
	}
	if len(result.Diagnostics) != 0 {
		t.Fatalf("report diagnostics = %#v", result.Diagnostics)
	}
	_, jobs = loadJobs(t, "job:\n  script: build\n  artifacts: {paths: [out], public: false}\n", nil)
	if spec := jobs["job"].Artifacts; spec.Public == nil || *spec.Public || spec.Access != "" {
		t.Fatalf("standalone public metadata was lost: %#v", spec)
	}
}

func TestArtifactReportShapesAndRetention(t *testing.T) {
	_, jobs := loadJobs(t, `stages: [build, deploy]
build:
  stage: build
  variables: {OUT: reports, RETENTION: never}
  script: build
  artifacts:
    name: "$CI_JOB_NAME-bundle"
    expire_in: "$RETENTION"
    exclude: ["reports/**"]
    reports:
      junit: ["$OUT/*.xml", $CI_PROJECT_DIR/extra.xml]
      coverage_report: {coverage_format: jacoco, path: "$OUT/coverage.xml"}
      sarif: [scan.sarif]
      dotenv: [build.env]
deploy:
  stage: deploy
  script: deploy
`, nil)
	spec := jobs["build"].Artifacts
	want := []artifact.Report{
		{Type: "coverage_report", Format: "jacoco", Paths: []string{"reports/coverage.xml"}},
		{Type: "junit", Paths: []string{"reports/*.xml", "extra.xml"}},
		{Type: "sarif", Paths: []string{"scan.sarif"}},
	}
	if spec == nil || !reflect.DeepEqual(spec.Reports, want) || spec.Name != "build-bundle" ||
		spec.ExpireIn == nil || *spec.ExpireIn != 0 {
		t.Fatalf("artifact report metadata = %#v", spec)
	}
	if !reflect.DeepEqual(producers(jobs["deploy"]), []string{"build"}) {
		t.Fatalf("report producer not linked: %#v", jobs["deploy"].Artifacts)
	}
	_, jobs = loadJobs(t, "job:\n  script: build\n  artifacts: {paths: [out], expire_in: 1 year}\n", nil)
	if got := jobs["job"].Artifacts.ExpireIn; got == nil || *got != 31_557_600*time.Second {
		t.Fatalf("long artifact retention = %v", got)
	}
}

func TestRejectsMalformedArtifactReportsAndMetadata(t *testing.T) {
	for _, config := range []string{
		"reports: bad", "reports: {junit: {path: test.xml}}",
		"reports: {junit: [test.xml, 42]}", "reports: {junit: []}",
		"reports: {unknown: test.xml}", "reports: {coverage_report: coverage.xml}",
		"reports: {coverage_report: {coverage_format: invalid, path: cov.xml}}",
		"reports: {coverage_report: {coverage_format: jacoco, path: [cov.xml]}}",
		"reports: {coverage_report: {coverage_format: jacoco, path: cov.xml, typo: true}}",
		"reports: {dotenv: {path: build.env}}", "expire_in: 0 seconds", "expire_in: -1 day",
		"expire_in: true", "name: 3", "expose_as: false", "public: hidden", "access: owner",
		"public: false, access: developer", "public: true, access: maintainer",
	} {
		t.Run(config, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", "job:\n  script: echo ok\n  artifacts: {"+config+"}\n")
			result := load(t, root, ".gitlab-ci.yml")
			for _, diagnostic := range result.Diagnostics {
				if diagnostic.Severity == workflow.SeverityError {
					return
				}
			}
			t.Fatalf("malformed artifacts accepted: %s", config)
		})
	}
}

func TestUntrackedOnlyArtifactsAndCaches(t *testing.T) {
	_, jobs := loadJobs(t, `job:
  script: echo
  artifacts:
    untracked: true
  cache:
    untracked: true
`, nil)
	job := jobs["job"]
	if job.Artifacts == nil || !job.Artifacts.Untracked {
		t.Fatalf("untracked-only artifact = %#v", job.Artifacts)
	}
	if len(job.Caches) != 1 || !job.Caches[0].Untracked {
		t.Fatalf("untracked cache = %#v", job.Caches)
	}
}

func TestDotenvReportsAreUploadedAndLinkedToDependentJobs(t *testing.T) {
	_, jobs := loadJobs(t, `stages: [build, deploy]
build:
  stage: build
  script: build
  artifacts:
    reports:
      dotenv: reports/build.env
deploy:
  stage: deploy
  script: deploy
`, nil)
	if got := jobs["build"].Artifacts; got == nil ||
		!reflect.DeepEqual(got.DotenvReports, []string{"reports/build.env"}) {
		t.Fatalf("build dotenv report = %#v", got)
	}
	if got := jobs["deploy"].Artifacts; got == nil ||
		!reflect.DeepEqual(got.Producers, []string{"build"}) ||
		!reflect.DeepEqual(got.DotenvInputs, []string{"reports/build.env"}) {
		t.Fatalf("deploy artifact input = %#v", got)
	}
}

func TestDotenvDoesNotOverrideSuppliedPipelineVariables(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `stages: [build, deploy]
build:
  stage: build
  script: build
  artifacts:
    reports:
      dotenv: build.env
deploy:
  stage: deploy
  script: deploy
`)
	result := loadWithVariables(t, root, ".gitlab-ci.yml", map[string]string{"DEPLOY_TOKEN": "provided"})
	if len(result.Diagnostics) != 0 {
		t.Fatalf("load diagnostics = %#v", result.Diagnostics)
	}
	job, ok := result.Workflow.Job("deploy")
	if !ok || job.Artifacts == nil ||
		!reflect.DeepEqual(job.Artifacts.DotenvProtected, []string{"CI_PROJECT_DIR", "DEPLOY_TOKEN"}) {
		t.Fatalf("deploy dotenv precedence = %#v", job.Artifacts)
	}
}

func TestArtifactConsumptionFollowsStagesNeedsAndDependencies(t *testing.T) {
	_, jobs := loadJobs(t, `stages: [build, test, deploy]
compile:
  stage: build
  script: make
  artifacts: {paths: [bin/]}
docs:
  stage: build
  script: make docs
  artifacts: {paths: [site/]}
prepare:
  stage: build
  script: echo no artifacts
lint:
  stage: test
  script: lint
  artifacts: {paths: [lint.txt]}
deploy:
  stage: deploy
  script: deploy
selective:
  stage: deploy
  script: deploy
  dependencies: [compile]
none:
  stage: deploy
  script: deploy
  dependencies: []
needy:
  stage: deploy
  script: deploy
  needs: [lint, {job: compile, artifacts: false}, {job: docs, optional: true}, prepare]
recover:
  stage: deploy
  when: on_failure
  script: recover
`, nil)
	for id, want := range map[string][]string{
		"lint":      {"compile", "docs"},
		"deploy":    {"compile", "docs", "lint"},
		"selective": {"compile"},
		"none":      nil,
		"needy":     {"docs", "lint"},
		"recover":   {"compile", "docs", "lint"},
	} {
		if got := producers(jobs[id]); !reflect.DeepEqual(got, want) {
			t.Errorf("%s producers = %v, want %v", id, got, want)
		}
	}
	if jobs["none"].Artifacts != nil {
		t.Errorf("dependencies: [] kept an artifact spec: %#v", jobs["none"].Artifacts)
	}
}

func TestCacheLoweringFromJobDefaultAndTopLevel(t *testing.T) {
	files := map[string]string{"go.sum": "checksums"}
	_, jobs := loadJobs(t, `cache:
  paths: [legacy/]
default:
  cache:
    key: deps-$CI_JOB_NAME
    paths: [vendor/]
    policy: pull
inherits:
  script: echo
legacy:
  inherit:
    default: [cache]
  script: echo
own:
  script: echo
  cache:
    - key: {files: [go.sum, missing.lock], prefix: go}
      paths: [.cache/go]
      fallback_keys: [go-main]
      when: always
      unprotect: true
    - key: {files: [missing.lock]}
      paths: [tmp/]
      policy: push
    - key: {files: [missing.lock], prefix: none}
      paths: [other/]
disabled:
  script: echo
  cache: []
branch:
  variables: {REF: feature/x, UNSET: ""}
  script: echo
  cache: {key: $REF, fallback_keys: [$UNSET, main], paths: [p/]}
`, files)
	if got := jobs["inherits"].Caches; !reflect.DeepEqual(got, []workflow.CacheSpec{{
		Key: "deps-inherits", Paths: []string{"vendor/"}, Policy: workflow.CachePull, When: artifact.OnSuccess,
	}}) {
		t.Fatalf("default cache = %#v", got)
	}
	if got := jobs["legacy"].Caches; len(got) != 1 || got[0].Key != "deps-legacy" {
		t.Fatalf("restricted default inheritance cache = %#v", got)
	}
	own := jobs["own"].Caches
	if len(own) != 3 || !strings.HasPrefix(own[0].Key, "go-") || len(own[0].Key) != len("go-")+40 ||
		own[0].When != artifact.Always || own[0].Policy != workflow.CachePullPush ||
		!reflect.DeepEqual(own[0].FallbackKeys, []string{"go-main"}) ||
		own[1].Key != "default" || own[1].Policy != workflow.CachePush || own[2].Key != "none-default" {
		t.Fatalf("job caches = %#v", own)
	}
	if got := jobs["branch"].Caches; len(got) != 1 || got[0].Key != "feature-x" || !reflect.DeepEqual(got[0].FallbackKeys, []string{"main"}) {
		t.Fatalf("expanded cache keys = %#v", got)
	}
	if jobs["disabled"].Caches != nil {
		t.Fatalf("cache: [] kept caches: %#v", jobs["disabled"].Caches)
	}

	_, changed := loadJobs(t, "job:\n  script: echo\n  cache: {key: {files: [go.sum]}, paths: [p/]}\n", map[string]string{"go.sum": "other"})
	_, same := loadJobs(t, "job:\n  script: echo\n  cache: {key: {files: [go.sum]}, paths: [p/]}\n", files)
	if changed["job"].Caches[0].Key == same["job"].Caches[0].Key {
		t.Fatal("cache key:files did not depend on file contents")
	}

	_, legacyOnly := loadJobs(t, "cache: {paths: [legacy/]}\njob:\n  script: echo\n", nil)
	if got := legacyOnly["job"].Caches; len(got) != 1 || got[0].Key != "default" || got[0].Paths[0] != "legacy/" {
		t.Fatalf("top-level cache = %#v", got)
	}
}

func TestRejectsUnsupportedArtifactAndCacheForms(t *testing.T) {
	for name, content := range map[string]string{
		"artifacts unknown when":  "job:\n  script: echo\n  artifacts: {paths: [a], when: never}\n",
		"artifacts escaping path": "job:\n  script: echo\n  artifacts: {paths: [../a]}\n",
		"cache slash key":         "job:\n  script: echo\n  cache: {key: a/b, paths: [a]}\n",
		"cache dot key":           "job:\n  script: echo\n  cache: {key: .., paths: [a]}\n",
		"cache policy":            "job:\n  script: echo\n  cache: {policy: sometimes, paths: [a]}\n",
		"too many caches":         "job:\n  script: echo\n  cache: [{paths: [a]}, {paths: [b]}, {paths: [c]}, {paths: [d]}, {paths: [e]}]\n",
		"dependency later stage":  "a:\n  stage: build\n  script: echo\n  dependencies: [b]\nb:\n  stage: test\n  script: echo\n",
		"dependency undefined":    "a:\n  script: echo\n  dependencies: [missing]\n",
		"dependency not needed":   "a:\n  stage: build\n  script: echo\nb:\n  script: echo\nc:\n  stage: deploy\n  needs: [b]\n  dependencies: [a]\n  script: echo\n",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", content)
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) != 1 || result.Diagnostics[0].Severity != workflow.SeverityError {
				t.Fatalf("diagnostics = %#v, want one error", result.Diagnostics)
			}
		})
	}
}
