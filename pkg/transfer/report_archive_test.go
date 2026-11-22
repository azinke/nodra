package transfer

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestReportCollectionDoesNotOverwriteDownstreamCheckout(t *testing.T) {
	requireArtifactWorkspaceCapture(t)
	for _, test := range []struct {
		name           string
		paths, exclude []string
		downloadable   bool
	}{
		{name: "report only"},
		{name: "excluded ordinary path", paths: []string{"checkout.txt"}, exclude: []string{"checkout.txt"}},
		{name: "explicit ordinary path", paths: []string{"checkout.txt"}, downloadable: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			files := newFiles(t, "scope")
			source, target, inspection := t.TempDir(), t.TempDir(), t.TempDir()
			write(t, source, "checkout.txt", "opaque report contents", 0o644)
			write(t, source, "build.env", "VERSION=2.4\n", 0o644)
			write(t, target, "checkout.txt", "downstream checkout", 0o644)
			job := engine.JobIdentity{RunID: "run", JobID: "build", Attempt: 1}
			published, err := files.PublishArtifacts(ctx, job, workflow.ArtifactSpec{
				Paths: test.paths, Exclude: test.exclude,
				Reports:       []artifact.Report{{Type: "junit", Paths: []string{"checkout.txt"}}},
				DotenvReports: []string{"build.env"},
			}, source)
			if err != nil || !published {
				t.Fatalf("publish = %v, %v", published, err)
			}
			stored, err := artifact.Load(ctx, files.store, files.scope, identity(job))
			if err != nil {
				t.Fatal(err)
			}
			if stored.Downloadable("checkout.txt") != test.downloadable || !stored.Downloadable("build.env") ||
				stored.Downloadable("absent") || len(stored.Paths()) != 2 {
				t.Fatalf("incorrect archive membership: %v", stored.Paths())
			}
			if err := files.RestoreArtifacts(ctx, job, target); err != nil {
				t.Fatal(err)
			}
			want := "downstream checkout"
			if test.downloadable {
				want = "opaque report contents"
			}
			if data, err := os.ReadFile(filepath.Join(target, "checkout.txt")); err != nil || string(data) != want {
				t.Fatalf("downstream checkout = %q, %v; want %q", data, err, want)
			}
			variables, err := artifact.ReadDotenvReports(ctx, target, []string{"build.env"})
			if err != nil || variables["VERSION"] != "2.4" {
				t.Fatalf("dotenv consumption = %v, %v", variables, err)
			}
			if err := artifact.Extract(ctx, stored, inspection, false); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(filepath.Join(inspection, "checkout.txt")); err != nil || string(data) != "opaque report contents" {
				t.Fatalf("report inspection = %q, %v", data, err)
			}
			var report bytes.Buffer
			if err := stored.Copy(ctx, "checkout.txt", &report); err != nil || report.String() != "opaque report contents" {
				t.Fatalf("report copy = %q, %v", report.String(), err)
			}
			republished, err := artifact.Publish(ctx, files.store, "copy", stored)
			if err != nil || republished.Downloadable("checkout.txt") != test.downloadable {
				t.Fatalf("snapshot lost archive membership: %v", err)
			}
		})
	}
}
