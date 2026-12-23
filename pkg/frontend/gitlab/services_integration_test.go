package gitlab_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/workflow"
)

func TestServicesGlobalExampleAndOverrides(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `image: alpine:3.20
services:
  - name: postgres:$VERSION
    alias: "db,pg database db"
    variables:
      POSTGRES_USER: service_user
      COPIED_PASSWORD: "$POSTGRES_PASSWORD"
      FROM_JOB: "$JOB_VALUE"
      FROM_SERVICE: "$FROM_JOB"
      JOB_IMAGE: "$CI_JOB_IMAGE"
      WORKDIR: "$CI_PROJECT_DIR/data"
      LITERAL: "price-$$VALUE"
test:
  variables:
    VERSION: "16"
    POSTGRES_USER: job_user
    POSTGRES_PASSWORD: job_password
    JOB_VALUE: job_value
  script: echo test
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	job, ok := result.Workflow.Job("test")
	if !ok || job.Action.Image != "alpine:3.20" || len(job.Services) != 1 {
		t.Fatalf("job = %#v", job)
	}
	want := workflow.Service{
		Image:   "postgres:16",
		Aliases: []string{"postgres", "db", "pg", "database"},
		Variables: map[string]string{
			"POSTGRES_USER": "service_user", "COPIED_PASSWORD": "job_password",
			"FROM_JOB": "job_value", "FROM_SERVICE": "$JOB_VALUE",
			"JOB_IMAGE": "alpine:3.20", "WORKDIR": workflow.WorkspacePlaceholder + "/data", "LITERAL": "price-$VALUE",
		},
	}
	if !reflect.DeepEqual(job.Services[0], want) {
		t.Fatalf("service = %#v, want %#v", job.Services[0], want)
	}
	if job.Action.Env["POSTGRES_USER"] != "job_user" || job.Action.Env["POSTGRES_PASSWORD"] != "job_password" {
		t.Fatalf("job variables changed: %#v", job.Action.Env)
	}
	if _, exists := job.Action.Env["COPIED_PASSWORD"]; exists {
		t.Fatal("service-specific variable leaked into job environment")
	}
}

func TestServiceImageAliases(t *testing.T) {
	digest := strings.Repeat("a", 64)
	for _, test := range []struct {
		name     string
		image    string
		alias    string
		expected []string
	}{
		{"shorthand", "redis", "", []string{"redis"}},
		{"tag", "postgres:16", "", []string{"postgres"}},
		{"namespace", "org/redis:7", "", []string{"org__redis", "org-redis"}},
		{"registry port", "registry.example.com:5000/group/db:v1", "", []string{"registry.example.com__group__db", "registry.example.com-group-db"}},
		{"digest", "registry.example.com:5000/group/db@sha256:" + digest, "", []string{"registry.example.com__group__db", "registry.example.com-group-db"}},
		{"tag and digest", "org/db:v1@sha256:" + digest, "", []string{"org__db", "org-db"}},
		{"multiple explicit", "redis:7", "redis, cache db cache", []string{"redis", "cache", "db"}},
		{"expanded explicit", "redis:7", "$SERVICE_HOST other", []string{"redis", "cache", "other"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			service := fmt.Sprintf("- name: %q\n      alias: %q", test.image, test.alias)
			if test.name == "shorthand" {
				service = "- redis"
			}
			write(t, root, ".gitlab-ci.yml", "job:\n  image: alpine\n  script: echo test\n  variables: {SERVICE_HOST: cache}\n  services:\n    "+service+"\n")
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) != 0 {
				t.Fatal(result.Diagnostics)
			}
			job, ok := result.Workflow.Job("job")
			if !ok || len(job.Services) != 1 || job.Services[0].Image != test.image ||
				!reflect.DeepEqual(job.Services[0].Aliases, test.expected) {
				t.Fatalf("service = %#v, want image %q aliases %v", job.Services, test.image, test.expected)
			}
		})
	}
}

func TestServiceExplicitAliasForLongImage(t *testing.T) {
	first, second := strings.Repeat("a", 31), strings.Repeat("b", 31)
	for _, test := range []struct {
		name        string
		image       string
		alias       string
		wantAliases []string
		wantError   bool
	}{
		{name: "both generated aliases too long", image: "registry.example.com/" + strings.Repeat("a", 64) + "/postgres", alias: "db", wantAliases: []string{"db"}},
		{name: "one generated alias too long", image: first + "/" + second, alias: "db", wantAliases: []string{first + "-" + second, "db"}},
		{name: "reserved generated alias", image: "build", alias: "db", wantAliases: []string{"db"}},
		{name: "no usable alias", image: "registry.example.com/" + strings.Repeat("a", 64) + "/postgres", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", fmt.Sprintf(
				"job:\n  image: alpine\n  script: echo test\n  services:\n    - {name: %q, alias: %q}\n",
				test.image, test.alias))
			result := load(t, root, ".gitlab-ci.yml")
			if test.wantError {
				if len(result.Diagnostics) == 0 || result.Diagnostics[len(result.Diagnostics)-1].Severity != workflow.SeverityError {
					t.Fatalf("expected an error for unusable aliases: %#v", result.Diagnostics)
				}
				return
			}
			job, ok := result.Workflow.Job("job")
			if !ok || len(job.Services) != 1 || !reflect.DeepEqual(job.Services[0].Aliases, test.wantAliases) {
				t.Fatalf("service aliases = %#v, want %v; diagnostics = %#v", job.Services, test.wantAliases, result.Diagnostics)
			}
			if len(result.Diagnostics) == 0 {
				t.Fatal("expected a warning for the skipped generated alias")
			}
			for _, diagnostic := range result.Diagnostics {
				if diagnostic.Severity != workflow.SeverityWarning {
					t.Errorf("unexpected diagnostic: %#v", diagnostic)
				}
			}
		})
	}
}

func TestServiceValuesUseRunnerExpandedJobVariables(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `job:
  image: alpine
  script: echo test
  variables:
    SOURCE: "${UNSET}postgres"
    ALIAS: "${UNSET}db"
    RAW: {value: "${UNSET}literal", expand: false}
    ESCAPED: "dollar-$$UNSET"
  services:
    - name: "$SOURCE:16"
      alias: "$ALIAS"
      variables:
        SOURCE_VALUE: "$SOURCE"
        RAW_VALUE: "$RAW"
        ESCAPED_VALUE: "$ESCAPED"
`)
	result := load(t, root, ".gitlab-ci.yml")
	job, ok := result.Workflow.Job("job")
	want := workflow.Service{
		Image: "postgres:16", Aliases: []string{"postgres", "db"},
		Variables: map[string]string{
			"SOURCE_VALUE": "postgres", "RAW_VALUE": "${UNSET}literal", "ESCAPED_VALUE": "dollar-$UNSET",
		},
	}
	if len(result.Diagnostics) != 0 || !ok || len(job.Services) != 1 || !reflect.DeepEqual(job.Services[0], want) {
		t.Fatalf("service = %#v, want %#v; diagnostics = %#v", job.Services, want, result.Diagnostics)
	}
	if job.Action.Env["SOURCE"] != "${UNSET}postgres" || job.Action.Env["ESCAPED"] != "dollar-$$UNSET" {
		t.Fatalf("job variable behavior changed: %#v", job.Action.Env)
	}
}

func TestServicesInheritanceAndDisable(t *testing.T) {
	root := t.TempDir()
	write(t, root, "child.yml", "child:\n  script: echo child\n")
	write(t, root, ".gitlab-ci.yml", `image: alpine
services: [legacy/root:1]
default:
  services: [defaults/db:2]
.template:
  services: [template/db:3]
  script: echo template
inherited:
  script: echo default
extended:
  extends: .template
override:
  extends: .template
  services: [job/db:4]
disabled:
  extends: .template
  services: []
null_entry:
  services: [null]
  script: echo no
null_inherits_default:
  extends: .template
  services: null
no_defaults:
  inherit: {default: false}
  script: echo no
without_services:
  inherit: {default: [image]}
  script: echo no
only_services:
  inherit: {default: [services]}
  script: echo yes
bridge:
  trigger: {include: child.yml}
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	for id, image := range map[string]string{
		"inherited": "defaults/db:2", "extended": "template/db:3",
		"override": "job/db:4", "null_inherits_default": "defaults/db:2",
		"only_services": "defaults/db:2",
		"disabled":      "", "null_entry": "", "no_defaults": "", "without_services": "", "bridge": "",
	} {
		job, ok := result.Workflow.Job(id)
		if !ok {
			t.Errorf("missing job %s", id)
			continue
		}
		if image == "" {
			if len(job.Services) != 0 {
				t.Errorf("%s unexpectedly inherited services: %#v", id, job.Services)
			}
		} else if len(job.Services) != 1 || job.Services[0].Image != image {
			t.Errorf("%s services = %#v, want %s", id, job.Services, image)
		}
	}

	write(t, root, ".gitlab-ci.yml", `services: [legacy/root:1]
global:
  script: echo global
empty:
  services: []
  script: echo empty
`)
	result = load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	global, _ := result.Workflow.Job("global")
	empty, _ := result.Workflow.Job("empty")
	if len(global.Services) != 1 || global.Services[0].Image != "legacy/root:1" || len(empty.Services) != 0 {
		t.Fatalf("legacy inheritance: global=%#v empty=%#v", global.Services, empty.Services)
	}
}

func TestServicesAcrossIncludesAndSnapshots(t *testing.T) {
	root := t.TempDir()
	write(t, root, "defaults.yml", `services:
  - name: redis:7
    alias: cache
    variables: {MODE: original}
.template:
  services: [postgres:15]
  script: echo template
`)
	write(t, root, ".gitlab-ci.yml", `include: {local: defaults.yml}
default:
  services: null
first:
  script: echo first
second:
  extends: .template
  services: null
disabled:
  extends: .template
  services: []
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 {
		t.Fatal(result.Diagnostics)
	}
	first, _ := result.Workflow.Job("first")
	second, _ := result.Workflow.Job("second")
	disabled, _ := result.Workflow.Job("disabled")
	if len(first.Services) != 1 || len(second.Services) != 1 ||
		first.Services[0].Image != "redis:7" || second.Services[0].Image != "redis:7" ||
		len(disabled.Services) != 0 {
		t.Fatalf("included service inheritance: first=%#v second=%#v disabled=%#v", first.Services, second.Services, disabled.Services)
	}
	first.Services[0].Aliases[0] = "changed"
	first.Services[0].Variables["MODE"] = "changed"
	again, _ := result.Workflow.Job("first")
	second, _ = result.Workflow.Job("second")
	for _, job := range []workflow.Job{again, second} {
		if job.Services[0].Aliases[0] != "redis" || job.Services[0].Variables["MODE"] != "original" {
			t.Fatalf("service snapshot changed: %#v", job.Services)
		}
	}
}

func TestServicesMatrixExpansionAndAliasCollisions(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `default:
  image: alpine
  services:
    - name: "postgres:$VERSION"
      alias: db
test:
  parallel:
    matrix:
      - VERSION: ["15", "16"]
  script: echo test
`)
	result := load(t, root, ".gitlab-ci.yml")
	if len(result.Diagnostics) != 0 || result.Workflow.Len() != 2 {
		t.Fatalf("matrix diagnostics = %#v, jobs = %#v", result.Diagnostics, result.Workflow.Jobs())
	}
	for _, job := range result.Workflow.Jobs() {
		want := "postgres:" + job.Action.Env["VERSION"]
		if len(job.Services) != 1 || job.Services[0].Image != want {
			t.Errorf("%s service = %#v, want %s", job.ID, job.Services, want)
		}
	}

	write(t, root, ".gitlab-ci.yml", `job:
  image: alpine
  script: echo test
  services:
    - {name: redis:7, alias: cache-one}
    - {name: redis:6, alias: cache-two}
    - redis:5
`)
	result = load(t, root, ".gitlab-ci.yml")
	job, ok := result.Workflow.Job("job")
	if !ok || len(job.Services) != 2 ||
		!reflect.DeepEqual(job.Services[0].Aliases, []string{"redis", "cache-one"}) ||
		!reflect.DeepEqual(job.Services[1].Aliases, []string{"cache-two"}) {
		t.Fatalf("colliding services = %#v", job.Services)
	}
	if len(result.Diagnostics) != 3 {
		t.Fatalf("expected collision and skipped-service warnings, got %#v", result.Diagnostics)
	}
	for _, diagnostic := range result.Diagnostics {
		if diagnostic.Code != "gitlab.services.alias" || diagnostic.Severity != workflow.SeverityWarning {
			t.Errorf("unexpected collision diagnostic: %#v", diagnostic)
		}
	}
}

func TestServiceValuesCannotReferenceSecretBindings(t *testing.T) {
	for name, service := range map[string]string{
		"image":     `{name: "$DB_SECRET"}`,
		"alias":     `{name: postgres, alias: "$DB_SECRET"}`,
		"variables": `{name: postgres, variables: {POSTGRES_PASSWORD: "$DB_SECRET"}}`,
		"indirect":  `{name: postgres, variables: {POSTGRES_PASSWORD: "$REFERENCE"}}`,
		"platform":  `{name: postgres, docker: {platform: "$DB_SECRET"}}`,
		"user":      `{name: postgres, docker: {user: "$DB_SECRET"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", "job:\n  image: alpine\n  script: echo ok\n"+
				"  variables: {REFERENCE: '$DB_SECRET'}\n"+
				"  secrets: {DB_SECRET: {nodra: database, file: false}}\n  services: ["+service+"]\n")
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "gitlab.job.invalid" ||
				!strings.Contains(result.Diagnostics[0].Message, `secret-provider variable "DB_SECRET"`) {
				t.Fatalf("secret reference diagnostic = %#v", result.Diagnostics)
			}
		})
	}

	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `job:
  image: alpine
  script: echo ok
  secrets: {DB_SECRET: {nodra: database, file: false}}
  services:
    - name: postgres
      variables: {DB_SECRET: public-value, LITERAL: "$$DB_SECRET"}
`)
	result := load(t, root, ".gitlab-ci.yml")
	job, ok := result.Workflow.Job("job")
	if len(result.Diagnostics) != 0 || !ok || job.Secrets["database"] != "DB_SECRET" ||
		len(job.Services) != 1 || job.Services[0].Variables["DB_SECRET"] != "public-value" ||
		job.Services[0].Variables["LITERAL"] != "$DB_SECRET" {
		t.Fatalf("independent service override = %#v, diagnostics = %#v", job, result.Diagnostics)
	}
}

func TestRejectsInvalidServicesAndUnsupportedAttributes(t *testing.T) {
	tests := map[string]string{
		"not a list":          "services: redis\njob: {script: echo ok}\n",
		"invalid list entry":  "job: {script: echo ok, services: [42]}\n",
		"missing name":        "job: {script: echo ok, services: [{alias: db}]}\n",
		"empty image":         "job: {script: echo ok, services: ['']}\n",
		"undefined image":     "job: {script: echo ok, services: ['$UNDEFINED']}\n",
		"invalid image":       "job: {script: echo ok, services: ['redis:bad tag']}\n",
		"invalid digest":      "job: {script: echo ok, services: ['redis@sha256:abc']}\n",
		"alias type":          "job: {script: echo ok, services: [{name: redis, alias: [db]}]}\n",
		"alias syntax":        "job: {script: echo ok, services: [{name: redis, alias: bad/alias}]}\n",
		"reserved job alias":  "job: {script: echo ok, services: [{name: redis, alias: build}]}\n",
		"variables type":      "job: {script: echo ok, services: [{name: redis, variables: [a]}]}\n",
		"invalid variable":    "job: {script: echo ok, services: [{name: redis, variables: {BAD-NAME: x}}]}\n",
		"variable mapping":    "job: {script: echo ok, services: [{name: redis, variables: {MODE: {value: x}}}]}\n",
		"entrypoint":          "job: {script: echo ok, services: [{name: redis, entrypoint: sh}]}\n",
		"command":             "job: {script: echo ok, services: [{name: redis, command: [42]}]}\n",
		"pull policy":         "job: {script: echo ok, services: [{name: redis, pull_policy: sometimes}]}\n",
		"executor options":    "job: {script: echo ok, services: [{name: redis, kubernetes: {namespace: test}}]}\n",
		"unknown attribute":   "job: {script: echo ok, services: [{name: redis, bogus: [80]}]}\n",
		"unused default":      "default: {services: [{name: redis, command: run}]}\njob: {script: echo ok, services: []}\n",
		"unused global":       "services: [{name: redis, pull_policy: unknown}]\ndefault: {services: []}\njob: {script: echo ok}\n",
		"excluded job":        "job: {script: echo ok, rules: [{when: never}], services: [{name: redis, entrypoint: sh}]}\nother: {script: echo ok}\n",
		"trigger combination": "job: {trigger: {include: child.yml}, services: [redis]}\n",
	}

	for name, content := range tests {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", content)
			result := load(t, root, ".gitlab-ci.yml")
			if len(result.Diagnostics) == 0 || result.Diagnostics[len(result.Diagnostics)-1].Severity != workflow.SeverityError {
				t.Fatalf("accepted invalid services: %#v", result)
			}
		})
	}
}

func TestServiceExecutionOptions(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `job:
  image: alpine
  script: echo ok
  variables: {ARCH: arm64, USER: "1000:1001"}
  services:
    - name: redis
      command: ["redis-server", "--requirepass", "$LITERAL"]
      entrypoint: [""]
      pull_policy: [always, if-not-present]
      docker: {platform: "linux/$ARCH", user: "$USER"}
`)
	result := load(t, root, ".gitlab-ci.yml")
	job, ok := result.Workflow.Job("job")
	if len(result.Diagnostics) != 0 || !ok || len(job.Services) != 1 {
		t.Fatalf("load = %#v", result)
	}
	want := workflow.Service{
		Image: "redis", Aliases: []string{"redis"},
		Command: []string{"redis-server", "--requirepass", "$LITERAL"}, Entrypoint: []string{""},
		PullPolicy: []string{"always", "if-not-present"}, Platform: "linux/arm64", User: "1000:1001",
	}
	if !reflect.DeepEqual(job.Services[0], want) {
		t.Fatalf("service = %#v, want %#v", job.Services[0], want)
	}
	encoded, err := json.Marshal(job.Services[0])
	if err != nil {
		t.Fatal(err)
	}
	var decoded workflow.Service
	if err := json.Unmarshal(encoded, &decoded); err != nil || !reflect.DeepEqual(decoded, want) {
		t.Fatalf("service JSON roundtrip = %#v, %v", decoded, err)
	}
	job.Services[0].Command[0] = "changed"
	job.Services[0].Entrypoint[0] = "changed"
	job.Services[0].PullPolicy[0] = "changed"
	again, _ := result.Workflow.Job("job")
	if !reflect.DeepEqual(again.Services[0], want) {
		t.Fatalf("service options not cloned: %#v", again.Services[0])
	}
}
