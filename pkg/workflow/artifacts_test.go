package workflow

import "testing"

func TestArtifactSelectionRequiresExplicitOrderingAndCopies(t *testing.T) {
	producer := Job{ID: "build", Action: Command{Path: "build"}, Artifacts: &ArtifactSpec{Paths: []string{"out/file"}}}
	consumer := Job{ID: "test", Action: Command{Path: "test"}, Artifacts: &ArtifactSpec{Producers: []string{"build"}}}
	if _, err := New([]Job{producer, consumer}); err == nil {
		t.Fatal("selection without ordering succeeded")
	}
	consumer.Dependencies = []Dependency{{JobID: "build", Condition: OnSuccess, AnyOf: true}}
	if _, err := New([]Job{producer, consumer}); err == nil {
		t.Fatal("OR ordering succeeded")
	}
	consumer.Dependencies[0].AnyOf = false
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
