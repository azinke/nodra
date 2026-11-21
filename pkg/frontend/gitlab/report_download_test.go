package gitlab_test

import (
	"reflect"
	"testing"
)

func TestOpaqueReportOnlyJobsAreNotArchiveProducers(t *testing.T) {
	_, jobs := loadJobs(t, `stages: [build, test]
reports:
  stage: build
  script: build
  artifacts:
    reports: {junit: checkout.txt}
archive:
  stage: build
  script: build
  artifacts:
    paths: [checkout.txt]
    reports: {junit: checkout.txt}
dotenv:
  stage: build
  script: build
  artifacts:
    reports: {dotenv: build.env}
test:
  stage: test
  script: test
`, nil)
	if got := producers(jobs["test"]); !reflect.DeepEqual(got, []string{"archive", "dotenv"}) {
		t.Fatalf("download producers = %v", got)
	}
	if got := jobs["test"].Artifacts.DotenvInputs; !reflect.DeepEqual(got, []string{"build.env"}) {
		t.Fatalf("dotenv inputs = %v", got)
	}
}
