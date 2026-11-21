package ui

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/storage"
)

func TestLogReplayStreamsSanitizedTextAndJSON(t *testing.T) {
	const source = "\x1b]0;unsafe title\x07\x1b[31mhello \"log\"\x1b[0m\nλ終\n"
	const expected = "hello \"log\"\nλ終\n"
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			var stdout bytes.Buffer
			reporter, err := New(Options{Stdout: &stdout, Format: format})
			if err != nil {
				t.Fatal(err)
			}
			defer reporter.Close()
			log := LogContent{
				Record: storage.Record{ID: strings.Repeat("a", 64)},
				Copy: func(output io.Writer) error {
					for _, value := range []byte(source) {
						if _, err := output.Write([]byte{value}); err != nil {
							return err
						}
					}
					return nil
				},
			}
			if err := reporter.Finish(Outcome{Version: 1, Command: "nod log show", Data: log}); err != nil {
				t.Fatal(err)
			}
			if format == "text" {
				if stdout.String() != expected {
					t.Fatalf("replayed text: %q", stdout.String())
				}
			} else {
				var document struct {
					Data struct {
						Record  storage.Record `json:"record"`
						Content string         `json:"content"`
					} `json:"data"`
				}
				if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
					t.Fatalf("invalid JSON stream %q: %v", stdout.String(), err)
				}
				if document.Data.Content != expected || document.Data.Record.ID != log.Record.ID {
					t.Fatalf("replayed JSON: %#v", document)
				}
			}
		})
	}
}

func TestLogReplayFailuresDoNotBecomeSuccessfulDocuments(t *testing.T) {
	failure := errors.New("corrupt blob")
	var stdout bytes.Buffer
	reporter, err := New(Options{Stdout: &stdout, Format: "json"})
	if err != nil {
		t.Fatal(err)
	}
	defer reporter.Close()
	if err := reporter.Finish(Outcome{Version: 1, Command: "nod log show", Data: LogContent{
		Copy: func(io.Writer) error { return failure },
	}}); !errors.Is(err, failure) {
		t.Fatalf("read failure not surfaced: %v", err)
	}
	var document Outcome
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	if document.ExitCode != 3 || document.Error != failure.Error() || document.Data != nil {
		t.Fatalf("read failure became success: %#v", document)
	}
}

func TestLogReplayTextFailureHasErrorMarker(t *testing.T) {
	failure := errors.New("corrupt blob")
	var stderr bytes.Buffer
	reporter, err := New(Options{Stderr: &stderr})
	if err != nil {
		t.Fatal(err)
	}
	defer reporter.Close()
	err = reporter.Finish(Outcome{Data: LogContent{
		Copy: func(io.Writer) error { return failure },
	}})
	if !errors.Is(err, failure) || stderr.String() != "✕ error: corrupt blob\n" {
		t.Fatalf("error = %v, stderr = %q", err, stderr.String())
	}
}

func TestColoredGlyphTruncationPreservesANSIAndWidth(t *testing.T) {
	line := "\x1b[38;5;214m●\x1b[0m build: abcdef01"
	truncated := truncateLine(line, 12)
	if len(cleanBytes([]byte(truncated))) > 12 || !strings.HasSuffix(truncated, "\x1b[0m") ||
		strings.Contains(truncated, "🟡") {
		t.Fatalf("colored line truncation: %q", truncated)
	}
}

func TestMidstreamLogReadFailureFinishesJSONWithFailure(t *testing.T) {
	failure := errors.New("disk read failed")
	var stdout bytes.Buffer
	reporter, err := New(Options{Stdout: &stdout, Format: "json"})
	if err != nil {
		t.Fatal(err)
	}
	defer reporter.Close()
	err = reporter.Finish(Outcome{Version: 1, Command: "nod log show", Data: LogContent{
		Copy: func(output io.Writer) error {
			if _, err := io.WriteString(output, "partial\n"); err != nil {
				return err
			}
			return failure
		},
	}})
	if !errors.Is(err, failure) {
		t.Fatalf("read failure lost: %v", err)
	}
	var document struct {
		ExitCode int    `json:"exit_code"`
		Error    string `json:"error"`
		Data     struct {
			Content string `json:"content"`
		} `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatalf("incomplete JSON on source failure: %v %q", err, stdout.String())
	}
	if document.ExitCode != 3 || document.Error != failure.Error() || document.Data.Content != "partial\n" {
		t.Fatalf("source failure became successful replay: %#v", document)
	}
}
