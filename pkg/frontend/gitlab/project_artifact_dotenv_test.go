package gitlab

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestProjectArtifactsRestoreDotenvReports(t *testing.T) {
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	entry, err := writer.Create("output")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write([]byte("archived")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	const report = "VERSION=2.4\nMODE=external\n"
	var compressed bytes.Buffer
	compressor := gzip.NewWriter(&compressed)
	if _, err := compressor.Write([]byte(report)); err != nil {
		t.Fatal(err)
	}
	if err := compressor.Close(); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, version string
		archive       bool
		reportBytes   []byte
		wantError     string
	}{
		{"report only", "19.4.1-ee", false, []byte(report), ""},
		{"archive and compressed report", "19.5.0-pre", true, compressed.Bytes(), ""},
		{"older archive", "18.11.0-ee", true, nil, ""},
		{"older report only", "19.3.7-ee", false, nil, "requires GitLab 19.4"},
		{"wrong response", "19.4.0-ee", true, archive.Bytes(), "ZIP archive instead of a dotenv report"},
	} {
		t.Run(test.name, func(t *testing.T) {
			const host = "gitlab.example"
			resolver, err := NewHTTPSourceResolver(RemoteOptions{
				Endpoint: "https://" + host, TrustedHosts: []string{host}, Tokens: map[string]string{host: "test-token"},
			})
			if err != nil {
				t.Fatal(err)
			}
			var jobRequests, versionRequests, archiveRequests, reportRequests int
			resolver.client.Transport = lintRoundTripper(func(request *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch request.URL.EscapedPath() {
				case "/api/v4/projects/group%2Fproject/jobs":
					jobRequests++
					files := `{"file_type":"dotenv"}`
					if test.archive {
						files += `,{"file_type":"archive"}`
					}
					_, _ = fmt.Fprintf(w, `[{"id":12,"name":"produce","ref":"main","status":"success","artifacts":[%s]}]`, files)
				case "/api/v4/version":
					versionRequests++
					_, _ = fmt.Fprintf(w, `{"version":%q}`, test.version)
				case "/api/v4/projects/group%2Fproject/jobs/12/artifacts":
					if request.URL.Query().Get("file_type") == "dotenv" {
						reportRequests++
						_, _ = w.Write(test.reportBytes)
					} else {
						archiveRequests++
						_, _ = w.Write(archive.Bytes())
					}
				default:
					t.Errorf("unexpected request: %s", request.URL.EscapedPath())
					w.WriteHeader(http.StatusNotFound)
				}
				response := w.Result()
				response.Request = request
				return response, nil
			})
			provider, err := resolver.NewProjectArtifacts(artifact.DefaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			source := workflow.ProjectArtifact{Project: "group/project", Ref: "main", JobID: "produce"}
			for range 2 {
				root := t.TempDir()
				variables, err := provider.RestoreProjectArtifactsWithVariables(t.Context(), source, root)
				if test.wantError != "" {
					if err == nil || !strings.Contains(err.Error(), test.wantError) {
						t.Fatalf("result = %v, %v", variables, err)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				if test.reportBytes != nil && (variables["VERSION"] != "2.4" || variables["MODE"] != "external") ||
					test.reportBytes == nil && len(variables) != 0 {
					t.Fatalf("variables = %v", variables)
				}
				if test.archive {
					if value, err := os.ReadFile(filepath.Join(root, "output")); err != nil || string(value) != "archived" {
						t.Fatalf("archive output = %q, %v", value, err)
					}
				}
			}
			if jobRequests != 1 || versionRequests != 1 || (reportRequests == 2) != (test.reportBytes != nil) ||
				(archiveRequests == 2) != (test.archive && test.wantError == "") {
				t.Fatalf("job requests = %d, version requests = %d, archive requests = %d, report requests = %d",
					jobRequests, versionRequests, archiveRequests, reportRequests)
			}
		})
	}
}
