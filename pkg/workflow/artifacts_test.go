package workflow

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/artifact"
)

func TestArtifactSelectionRequiresExplicitOrderingAndCopies(t *testing.T) {
	producer := Job{ID: "build", Action: Command{Path: "build"}, Artifacts: &ArtifactSpec{Paths: []string{"out/file"}}}
	consumer := Job{ID: "test", Action: Command{Path: "test"}, Artifacts: &ArtifactSpec{Producers: []string{"build"}}}
	if _, err := New([]Job{producer, consumer}); err == nil {
		t.Fatal("selection without ordering succeeded")
	}
	// Any dependency orders the producer first, since every planned
	// dependency finishes before its dependent starts.
	consumer.Dependencies = []Dependency{{JobID: "build", Condition: OnSuccess, AnyOf: true, Optional: true}}
	model, err := New([]Job{producer, consumer})
	if err != nil {
		t.Fatal(err)
	}
	producer.Artifacts.Paths[0] = "../unsafe"
	consumer.Artifacts.Producers[0] = "changed"
	got, _ := model.Job("build")
	got.Artifacts.Paths[0] = "changed"
	got, _ = model.Job("build")
	selected, _ := model.Job("test")
	if got.Artifacts.Paths[0] != "out/file" || selected.Artifacts.Producers[0] != "build" {
		t.Fatal("artifact contract was not copied")
	}
}

func TestUpstreamProducersAreValidatedAndCopied(t *testing.T) {
	const runID = "0123456789abcdef0123456789abcdef"
	for name, upstream := range map[string][]UpstreamProducer{
		"run ID":    {{RunID: "parent", JobID: "build"}},
		"job":       {{RunID: runID, JobID: ""}},
		"duplicate": {{RunID: runID, JobID: "build"}, {RunID: runID, JobID: "build", Optional: true}},
	} {
		job := Job{ID: "test", Action: Command{Path: "test"}, Artifacts: &ArtifactSpec{Upstream: upstream}}
		if _, err := New([]Job{job}); err == nil {
			t.Errorf("%s: accepted invalid upstream producers", name)
		}

	}
	job := Job{ID: "test", Action: Command{Path: "test"}, Artifacts: &ArtifactSpec{Upstream: []UpstreamProducer{{RunID: runID, JobID: "build"}}}}
	model, err := New([]Job{job})
	if err != nil {
		t.Fatal(err)
	}
	job.Artifacts.Upstream[0].JobID = "changed"
	if got, _ := model.Job("test"); got.Artifacts.Upstream[0].JobID != "build" {
		t.Fatal("upstream producers were not copied")
	}
}

func TestArtifactReportMetadataIsValidatedCopiedAndSerialized(t *testing.T) {
	public, duration := false, 48*time.Hour
	job := Job{ID: "build", Action: Command{Path: "build"}, Artifacts: &ArtifactSpec{
		Reports: []artifact.Report{{Type: "junit", Paths: []string{"reports/*.xml"}}},
		Exclude: []string{"reports/**"}, Name: "bundle", Access: "none", Public: &public, ExpireIn: &duration,
	}}
	model, err := New([]Job{job})
	if err != nil {
		t.Fatal(err)
	}
	job.Artifacts.Reports[0].Paths[0] = "../outside"
	public, duration = true, 0
	got, _ := model.Job("build")
	if got.Artifacts.Reports[0].Paths[0] != "reports/*.xml" || *got.Artifacts.Public || *got.Artifacts.ExpireIn != 48*time.Hour {
		t.Fatalf("artifact metadata was not copied: %#v", got.Artifacts)
	}
	got.Artifacts.Reports[0].Paths[0] = "changed"
	*got.Artifacts.Public = true
	*got.Artifacts.ExpireIn = 0
	got, _ = model.Job("build")
	if got.Artifacts.Reports[0].Paths[0] != "reports/*.xml" || *got.Artifacts.Public || *got.Artifacts.ExpireIn != 48*time.Hour {
		t.Fatal("workflow accessor exposes mutable metadata")
	}
	data, err := json.Marshal(got.Artifacts)
	if err != nil {
		t.Fatal(err)
	}
	var decoded ArtifactSpec
	if err := json.Unmarshal(data, &decoded); err != nil || decoded.Public == nil ||
		*decoded.Public || decoded.ExpireIn == nil || *decoded.ExpireIn != 48*time.Hour {
		t.Fatalf("metadata JSON roundtrip = %#v, %v", decoded, err)
	}
	got.Artifacts.Reports[0].Paths[0] = "../outside"
	if _, err := New([]Job{got}); err == nil {
		t.Fatal("unsafe report pattern accepted")
	}
}
