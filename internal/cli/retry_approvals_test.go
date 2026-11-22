package cli

import (
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func TestApprovedChildActivationUsesAllPlannedTriggerPrefixes(t *testing.T) {
	state := &engine.RetryState{Jobs: []engine.RetryJob{{JobID: "bridge", Status: engine.StatusSuccess}, {JobID: "bridge/long", Status: engine.StatusManual}}, Children: map[string]*engine.RetryState{
		"bridge": {Jobs: []engine.RetryJob{{JobID: "long/publish", Status: engine.StatusManual}}},
	}}
	plan := &engine.PlanSnapshot{Jobs: []engine.JobSnapshot{
		{ID: "bridge", Child: &engine.PlanSnapshot{}},
		{ID: "bridge/long", Child: &engine.PlanSnapshot{}},
	}}
	if activateApprovedChildren(state, plan, []string{"bridge/long/publish"}) || state.Jobs[0].Status != engine.StatusSuccess {
		t.Fatal("unexecuted longer trigger approval activated a different shorter branch")
	}
}

func TestApprovedChildActivationSchedulesOnlyApprovedAncestorChain(t *testing.T) {
	leaf := &engine.RetryState{Jobs: []engine.RetryJob{{JobID: "publish", Status: engine.StatusManual}}}
	mid := &engine.RetryState{Jobs: []engine.RetryJob{{JobID: "inner", Status: engine.StatusReused}}, Children: map[string]*engine.RetryState{"inner": leaf}}
	state := &engine.RetryState{Jobs: []engine.RetryJob{{JobID: "outer", Status: engine.StatusSuccess}, {JobID: "sibling", Status: engine.StatusSuccess}}, Children: map[string]*engine.RetryState{"outer": mid}}
	plan := &engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "outer", Child: &engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "inner", Child: &engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "publish", Manual: true}}}}}}}, {ID: "sibling"}}}
	if !activateApprovedChildren(state, plan, []string{"outer/inner/publish"}) {
		t.Fatal("pending manual descendant not activated")
	}
	if state.Jobs[0].Status != engine.StatusFailed || mid.Jobs[0].Status != engine.StatusFailed || state.Jobs[1].Status != engine.StatusSuccess || leaf.Jobs[0].Status != engine.StatusManual {
		t.Fatalf("wrong activation chain: %#v %#v", state, mid)
	}
}
