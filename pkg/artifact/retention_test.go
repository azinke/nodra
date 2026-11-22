package artifact_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/storage"
	"github.com/azinke/nodra/pkg/storage/local"
)

type clockStore struct {
	storage.Store
	now time.Time
}

func (s *clockStore) Now() time.Time { return s.now }

func (s *clockStore) Read(record storage.Record, dst io.Writer) error {
	if !record.Expires.IsZero() && !s.now.Before(record.Expires) {
		return storage.ErrNotFound
	}
	return s.Store.Read(record, dst)
}

func TestArtifactRetentionAndRetentionAwareReads(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("artifact workspace capture requires Linux or Windows")
	}
	for _, test := range []struct {
		name     string
		duration *time.Duration
		want     time.Duration
	}{
		{name: "default", want: 24 * time.Hour},
		{name: "explicit", duration: durationPointer(48 * time.Hour), want: 48 * time.Hour},
		{name: "never", duration: durationPointer(0)},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			localStore, err := local.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer localStore.Close()
			store := &clockStore{Store: localStore, now: time.Now().UTC()}
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "report.xml"), []byte("opaque"), 0o600); err != nil {
				t.Fatal(err)
			}
			output, err := artifact.NewOutput([]string{"report.xml"}, artifact.OnSuccess)
			if err != nil {
				t.Fatal(err)
			}
			output, err = output.WithMetadata(artifact.Metadata{
				Reports: []artifact.Report{{Type: "junit", Paths: []string{"report.xml"}}},
			}, test.duration)
			if err != nil {
				t.Fatal(err)
			}
			id := artifact.Identity{RunID: "run", JobID: "job", Attempt: 1}
			stored, err := artifact.PublishWorkspace(ctx, store, "project", root, id, output, artifact.DefaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			for _, kind := range []string{"artifactfiles", "artifacts"} {
				records, err := localStore.List(kind, store.now)
				if err != nil || len(records) != 1 {
					t.Fatalf("%s records = %v, %v", kind, records, err)
				}
				record := records[0]
				if test.want > 0 && record.Expires.Sub(record.Created) != test.want ||
					test.want == 0 && (!record.Expires.IsZero() || !record.Retain) {
					t.Fatalf("retention metadata = %+v", record)
				}
			}
			store.now = store.now.Add(25 * time.Hour)
			_, midReadErr := artifact.Load(ctx, store, "project", id)
			if test.name == "default" && !errors.Is(midReadErr, storage.ErrNotFound) ||
				test.name != "default" && midReadErr != nil {
				t.Fatalf("read after default retention: %v", midReadErr)
			}
			store.now = store.now.Add(24 * time.Hour)
			_, loadErr := artifact.Load(ctx, store, "project", id)
			var contents bytes.Buffer
			copyErr := stored.Copy(ctx, "report.xml", &contents)
			if test.want > 0 {
				if !errors.Is(loadErr, storage.ErrNotFound) || !errors.Is(copyErr, storage.ErrNotFound) {
					t.Fatalf("expired reads: load %v, copy %v", loadErr, copyErr)
				}
			} else {
				if loadErr != nil || copyErr != nil || contents.String() != "opaque" {
					t.Fatalf("never-expiring reads: load %v, copy %v, contents %q", loadErr, copyErr, contents.String())
				}
				if _, err := localStore.PruneSelected(store.now, storage.PruneOptions{Before: store.now}); err != nil {
					t.Fatal(err)
				}
				if _, err := artifact.Load(ctx, store, "project", id); err != nil {
					t.Fatalf("never-expiring artifacts removed by age pruning: %v", err)
				}
			}
		})
	}
}

func durationPointer(value time.Duration) *time.Duration { return &value }
