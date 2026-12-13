package gitlab

import (
	"net/url"
	"testing"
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
