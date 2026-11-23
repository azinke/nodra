package artifact

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/azinke/nodra/pkg/pathglob"
)

const (
	MaxJUnitBytes      = 2 << 20
	MaxJUnitTotalBytes = 8 << 20
	MaxJUnitFiles      = 100
	MaxJUnitCases      = 100_000
	MaxJUnitFailures   = 20
	maxJUnitTextBytes  = 2 << 10
)

type TestFailure struct {
	Class   string `json:"class,omitempty"`
	Name    string `json:"name"`
	Message string `json:"message,omitempty"`
}

// TestSummary counts testcase elements rather than trusting suite counters.
// Failures contains a bounded sample; raw reports remain available as artifacts.
type TestSummary struct {
	Tests     int           `json:"tests"`
	Failed    int           `json:"failed"`
	Errors    int           `json:"errors"`
	Skipped   int           `json:"skipped"`
	Failures  []TestFailure `json:"failures,omitempty"`
	Truncated bool          `json:"truncated,omitempty"`
}

type junitTextFilter func(value string, limit int) string

func reportText(value string, filter junitTextFilter) string {
	if filter == nil {
		value = strings.TrimSpace(value)
	} else {
		value = filter(value, maxJUnitTextBytes)
	}
	return strings.Clone(strings.ToValidUTF8(value[:min(len(value), maxJUnitTextBytes)], ""))
}

// ParseJUnit accepts testsuite/testsuites XML, bounded in bytes, depth, cases,
// and retained failure text. DTD directives are rejected; entities are never
// resolved from the network or filesystem.
func ParseJUnit(source io.Reader) (*TestSummary, error) {
	data, err := io.ReadAll(io.LimitReader(source, MaxJUnitBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxJUnitBytes {
		return nil, fmt.Errorf("JUnit report exceeds %d bytes", MaxJUnitBytes)
	}
	return parseJUnit(data, nil)
}

func parseJUnit(data []byte, filter junitTextFilter) (*TestSummary, error) {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	summary := &TestSummary{}
	depth, caseDepth, problemDepth := 0, 0, 0
	rootSeen, rootClosed := false, false
	var current TestFailure
	var failed, errored, skipped bool
	var message strings.Builder
	var messageHasText, startsProblemText bool
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("invalid JUnit XML: %w", err)
		}
		switch value := token.(type) {
		case xml.Directive:
			return nil, errors.New("JUnit XML directives are unsupported")
		case xml.StartElement:
			depth++
			if depth > 64 {
				return nil, errors.New("JUnit XML nesting exceeds 64 levels")
			}
			if depth == 1 {
				if rootSeen || rootClosed || value.Name.Local != "testsuite" && value.Name.Local != "testsuites" {
					return nil, errors.New("JUnit XML requires one testsuite or testsuites root")
				}
				rootSeen = true
			}
			if value.Name.Local == "testcase" {
				if caseDepth != 0 {
					return nil, errors.New("nested JUnit testcases are invalid")
				}
				if summary.Tests == MaxJUnitCases {
					return nil, errors.New("JUnit report exceeds testcase limit")
				}
				caseDepth = depth
				current, failed, errored, skipped = TestFailure{}, false, false, false
				message.Reset()
				messageHasText = false
				for _, attribute := range value.Attr {
					switch attribute.Name.Local {
					case "name":
						current.Name = attribute.Value
					case "classname":
						current.Class = attribute.Value
					}
				}
			} else if caseDepth != 0 && depth == caseDepth+1 {
				switch value.Name.Local {
				case "failure", "error":
					failed = failed || value.Name.Local == "failure"
					errored = errored || value.Name.Local == "error"
					problemDepth = depth
					startsProblemText = true
					for _, attribute := range value.Attr {
						if attribute.Name.Local == "message" && !messageHasText {
							message.Reset()
							message.WriteString(attribute.Value)
							messageHasText = strings.TrimSpace(attribute.Value) != ""
						}
					}
				case "skipped":
					skipped = true
				}
			}
		case xml.CharData:
			if depth == 0 && strings.TrimSpace(string(value)) != "" {
				return nil, errors.New("unexpected text outside JUnit root")
			}
			if problemDepth != 0 {
				// Assemble all character data before filtering so a token
				// split across XML text and CDATA is still recognized.
				if startsProblemText && message.Len() != 0 {
					message.WriteByte(' ')
				}
				startsProblemText = false
				message.Write(value)
				messageHasText = messageHasText || len(bytes.TrimSpace(value)) != 0
			}
		case xml.EndElement:
			if depth == caseDepth {
				summary.Tests++
				if failed {
					summary.Failed++
				}
				if errored {
					summary.Errors++
				}
				if skipped {
					summary.Skipped++
				}
				if failed || errored {
					if len(summary.Failures) < MaxJUnitFailures {
						current.Class = reportText(current.Class, filter)
						current.Name = reportText(current.Name, filter)
						current.Message = reportText(message.String(), filter)
						summary.Failures = append(summary.Failures, current)
					} else {
						summary.Truncated = true
					}
				}
				caseDepth = 0
			}
			if depth == problemDepth {
				problemDepth = 0
			}
			depth--
			if depth == 0 {
				rootClosed = true
			}
		}
	}
	if !rootSeen || depth != 0 {
		return nil, errors.New("incomplete JUnit XML")
	}
	return summary, nil
}

// ReadJUnitReports parses matching regular workspace files. Invalid files
// produce an error alongside any summaries from other valid files.
func ReadJUnitReports(ctx context.Context, root string, patterns []string) (*TestSummary, error) {
	return ReadJUnitReportsWithTextFilter(ctx, root, patterns, nil)
}

// ReadJUnitReportsWithTextFilter passes each decoded name, class name, and
// message to filter with the retained byte limit. The filter may return just
// the retained prefix of the trimmed, filtered text. A nil filter trims
// whitespace and otherwise preserves decoded text.
func ReadJUnitReportsWithTextFilter(ctx context.Context, root string, patterns []string, filter func(value string, limit int) string) (*TestSummary, error) {
	paths, err := pathglob.Select(ctx, root, patterns, nil, MaxJUnitFiles)
	if err != nil {
		return nil, fmt.Errorf("select JUnit reports: %w", err)
	}
	if len(paths) == 0 {
		return nil, nil
	}
	files, err := OpenWorkspace(ctx, root)
	if err != nil {
		return nil, err
	}
	defer files.Close()
	var summary *TestSummary
	var resultErr error
	total := int64(0)
	for _, name := range paths {
		if err := ctx.Err(); err != nil {
			return summary, errors.Join(resultErr, err)
		}
		if total >= MaxJUnitTotalBytes {
			return summary, errors.Join(resultErr, errors.New("JUnit reports exceed total byte limit"))
		}
		var data bytes.Buffer
		_, _, copyErr := files.CopyFile(ctx, name, &data, min(int64(MaxJUnitBytes), MaxJUnitTotalBytes-total))
		total += int64(data.Len())
		if copyErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("capture JUnit report %q: %w", name, copyErr))
			continue
		}
		parsed, parseErr := parseJUnit(data.Bytes(), filter)
		if parseErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("read JUnit report %q: %w", name, parseErr))
			continue
		}
		if summary == nil {
			summary = &TestSummary{}
		}
		summary.Tests += parsed.Tests
		summary.Failed += parsed.Failed
		summary.Errors += parsed.Errors
		summary.Skipped += parsed.Skipped
		summary.Truncated = summary.Truncated || parsed.Truncated
		for _, failure := range parsed.Failures {
			if len(summary.Failures) < MaxJUnitFailures {
				summary.Failures = append(summary.Failures, failure)
			} else {
				summary.Truncated = true
			}
		}
	}
	return summary, resultErr
}
