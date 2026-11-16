package logs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
)

type memorySnapshot struct {
	id   artifact.Identity
	path string
	data string
}

func (s memorySnapshot) Identity() artifact.Identity { return s.id }
func (s memorySnapshot) Paths() []string             { return []string{s.path} }
func (s memorySnapshot) Size(p string) (int64, bool) { return int64(len(s.data)), p == s.path }
func (s memorySnapshot) Digest(p string) ([32]byte, bool) {
	return sha256.Sum256([]byte(s.data)), p == s.path
}
func (s memorySnapshot) Copy(_ context.Context, _ string, dst io.Writer) error {
	_, err := io.WriteString(dst, s.data)
	return err
}

// Recorded job logs, artifacts and cache entries must persist through one
// storage.Store and deduplicate identical content into a single blob.
func TestRecorderLogsArtifactsAndCacheShareOneStore(t *testing.T) {
	store, err := storelocal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const content = "build ok\n"
	identity := engine.JobIdentity{RunID: "run", JobID: "build", Attempt: 1}
	recorder := New(store, events{}, func(context.Context, engine.JobIdentity) (engine.JobOutput, error) {
		return engine.JobOutput{Stdout: io.Discard, Stderr: io.Discard}, nil
	}, func(engine.JobIdentity) {})
	defer recorder.Close()
	output, err := recorder.Output(context.Background(), identity)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(output.Stdout, content); err != nil {
		t.Fatal(err)
	}
	if err := recorder.Emit(context.Background(), engine.Event{
		Type: engine.EventJobAttemptFinished, RunID: "run", JobID: "build", Attempt: 1,
		Status: engine.StatusSuccess,
	}); err != nil {
		t.Fatal(err)
	}
	logRecord, err := store.Lookup("logs", identity.AttemptID(), time.Now())
	if err != nil {
		t.Fatal(err)
	}

	stored, err := artifact.Publish(context.Background(), store, "project", memorySnapshot{
		id: artifact.Identity{RunID: "run", JobID: "build", Attempt: 1}, path: "out/log.txt", data: content,
	})
	if err != nil {
		t.Fatal(err)
	}
	cache, err := storage.NewCache(store)
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.Publish(context.Background(), "project", "key", time.Now().Add(time.Hour), bytes.NewBufferString(content)); err != nil {
		t.Fatal(err)
	}

	for _, kind := range []string{"artifactfiles", "cache"} {
		records, err := store.List(kind, time.Now())
		if err != nil || len(records) != 1 || records[0].Blob != logRecord.Blob {
			t.Fatalf("%s did not share the log blob %s: %+v, %v", kind, logRecord.Blob, records, err)
		}
	}
	var replay bytes.Buffer
	if err := stored.Copy(context.Background(), "out/log.txt", &replay); err != nil || replay.String() != content {
		t.Fatalf("artifact replay = %q, %v", replay.String(), err)
	}
	replay.Reset()
	if err := store.Read(logRecord, &replay); err != nil || replay.String() != content {
		t.Fatalf("log replay = %q, %v", replay.String(), err)
	}
}
