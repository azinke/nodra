package local

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/storage"
)

func TestRunControlRequests(t *testing.T) {
	store := testStore(t)
	client, err := Open(filepath.Dir(store.path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	first := strings.Repeat("0", 32)
	second := "00" + strings.Repeat("1", 30)
	firstControl, err := store.BeginRunControl(first, []string{"approve release"})
	if err != nil {
		t.Fatal(err)
	}
	defer firstControl.Close()
	secondControl, err := store.BeginRunControl(second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if active, err := client.ActiveRuns(); err != nil || !slices.Equal(active, []string{first, second}) {
		t.Fatalf("active runs = %v, error %v", active, err)
	}
	if _, err := client.CancelRun("00"); !errors.Is(err, storage.ErrAmbiguous) {
		t.Fatalf("ambiguous cancel request error = %v", err)
	}
	if err := secondControl.Close(); err != nil {
		t.Fatal(err)
	}
	childID := strings.Repeat("b", 32)
	manual := RunJobActivity{RunID: first, JobID: "approve release", State: "manual"}
	running := RunJobActivity{RunID: childID, JobID: "test", AttemptID: strings.Repeat("c", 64), State: "running"}
	for _, activity := range []RunJobActivity{manual, running} {
		if err := firstControl.SetJobActivity(activity); err != nil {
			t.Fatal(err)
		}
	}
	if jobs, err := client.RunJobActivities(first); err != nil || !slices.Equal(jobs, []RunJobActivity{manual, running}) {
		t.Fatalf("active jobs = %+v, error %v", jobs, err)
	}
	if err := firstControl.ClearJobActivity(running.RunID, running.JobID); err != nil {
		t.Fatal(err)
	}
	if jobs, err := client.RunJobActivities(first); err != nil || !slices.Equal(jobs, []RunJobActivity{manual}) {
		t.Fatalf("job after unregister = %+v, error %v", jobs, err)
	}
	for range 2 {
		if err := client.ApproveRun(first, "approve release"); err != nil {
			t.Fatal(err)
		}
	}
	if jobs, err := firstControl.Approvals(); err != nil || !slices.Equal(jobs, []string{"approve release"}) {
		t.Fatalf("requested jobs = %v, error %v", jobs, err)
	}
	if accepted, err := client.ApprovalConfirmed(first, "approve release"); err != nil || accepted {
		t.Fatalf("queued approval was treated as accepted: %v, error %v", accepted, err)
	}
	if err := firstControl.ConfirmApproval("approve release"); err != nil {
		t.Fatal(err)
	}
	if accepted, err := client.ApprovalConfirmed(first, "approve release"); err != nil || !accepted {
		t.Fatalf("accepted approval has no receipt: %v, error %v", accepted, err)
	}
	if jobs, err := firstControl.Approvals(); err != nil || len(jobs) != 0 {
		t.Fatalf("approval was delivered twice: %v, error %v", jobs, err)
	}
	if id, err := client.CancelRun("00"); err != nil || id != first {
		t.Fatalf("cancel resolved to %q, error %v", id, err)
	}
	if canceled, err := firstControl.Canceled(); err != nil || !canceled {
		t.Fatalf("cancellation pending = %v, error %v", canceled, err)
	}
	if _, err := client.CancelRun(second); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("cancellation targeted closed run: %v", err)
	}
}

func TestRunControlIgnoresUnlockedLease(t *testing.T) {
	store := testStore(t)
	id := strings.Repeat("a", 32)
	control, err := store.BeginRunControl(id, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := control.lease.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CancelRun(id); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("cancellation targeted an abandoned lease: %v", err)
	}
}
