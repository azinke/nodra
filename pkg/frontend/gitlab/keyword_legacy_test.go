package gitlab

import (
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/pathglob"
)

func TestKeywordLegacyEligibility(t *testing.T) {
	tests := []struct {
		name       string
		job        map[string]any
		env        map[string]string
		invocation engine.InvocationContext
		want       bool
	}{
		{"ordinary-local", map[string]any{}, nil, engine.InvocationContext{}, true},
		{"ordinary-mr", map[string]any{}, nil, engine.InvocationContext{Event: "merge_request_event"}, false},
		{"except-only-default-mr", map[string]any{"except": []any{"other"}}, nil, engine.InvocationContext{Event: "merge_request_event", Ref: "main"}, false},
		{"branch", map[string]any{"only": []any{"branches"}}, map[string]string{"CI_COMMIT_BRANCH": "main"}, engine.InvocationContext{}, true},
		{"not-tag", map[string]any{"only": []any{"tags"}}, map[string]string{"CI_COMMIT_BRANCH": "main"}, engine.InvocationContext{}, false},
		{"explicit-empty-tag", map[string]any{"only": []any{"branches"}}, map[string]string{"CI_COMMIT_TAG": ""}, engine.InvocationContext{Ref: "main"}, true},
		{"tag", map[string]any{"only": []any{"tags"}}, map[string]string{"CI_COMMIT_TAG": "v1"}, engine.InvocationContext{}, true},
		{"ref", map[string]any{"only": []any{"main"}}, nil, engine.InvocationContext{Ref: "main"}, true},
		{"regex", map[string]any{"only": []any{"/^release-/i"}}, nil, engine.InvocationContext{Ref: "RELEASE-v1"}, true},
		{"except", map[string]any{"except": []any{"main"}}, nil, engine.InvocationContext{Ref: "main"}, false},
		{"event", map[string]any{"only": []any{"merge_requests"}}, nil, engine.InvocationContext{Event: "merge_request_event"}, true},
		{"all-dimensions", map[string]any{"only": map[string]any{"refs": []any{"main"}, "variables": []any{`$FLAG == "yes"`}, "changes": []any{"src/**"}}}, map[string]string{"FLAG": "yes"}, engine.InvocationContext{Ref: "main", ChangedPaths: []string{"src/main.go"}}, true},
		{"dimension-fails", map[string]any{"only": map[string]any{"refs": []any{"main"}, "variables": []any{`$FLAG == "yes"`}}}, map[string]string{"FLAG": "no"}, engine.InvocationContext{Ref: "main"}, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := legacyPolicy(test.job, test.env, test.invocation, &pathglob.Budget{})
			if err != nil || got != test.want {
				t.Fatalf("included=%v want=%v error=%v", got, test.want, err)
			}
		})
	}
}

func TestKeywordLegacyRejectsMissingContextAndUnsupportedForms(t *testing.T) {
	tests := []struct {
		job  map[string]any
		want string
	}{
		{map[string]any{"only": []any{"main"}}, "ref context"},
		{map[string]any{"only": []any{"branches"}}, "CI_COMMIT_BRANCH"},
		{map[string]any{"only": []any{"merge_requests"}}, "event context"},
		{map[string]any{"only": map[string]any{"changes": []any{"src/**"}}}, "changed-path context"},
		{map[string]any{"only": map[string]any{"variables": []any{`$CI_COMMIT_BRANCH == "main"`}}}, "explicit invocation context"},
		{map[string]any{"only": []any{"branches"}, "rules": []any{}}, "cannot be combined"},
		{map[string]any{"except": []any{}, "rules": []any{}}, "cannot be combined"},
		{map[string]any{"only": map[string]any{"kubernetes": "active"}}, "not supported"},
		{map[string]any{"only": []any{"main@project"}}, "project selectors"},
		{map[string]any{"only": []any{"/(?<=bad)pattern/"}}, "RE2"},
	}
	for _, test := range tests {
		_, err := legacyPolicy(test.job, nil, engine.InvocationContext{}, &pathglob.Budget{})
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%#v error=%v want %q", test.job, err, test.want)
		}
	}
}
