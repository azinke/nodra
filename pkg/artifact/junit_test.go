package artifact

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseJUnitNestedSuitesAndBoundedFailures(t *testing.T) {
	var data strings.Builder
	data.WriteString(`<testsuites><testsuite tests="999"><testsuite><testcase name="okay"/><testcase name="skip"><skipped/></testcase><testcase classname="suite" name="error"><error message="oops">trace</error></testcase>`)
	for index := 0; index < 25; index++ {
		fmt.Fprintf(&data, `<testcase name="failure%d"><failure message="broken"/></testcase>`, index)
	}
	data.WriteString(`</testsuite></testsuite></testsuites>`)
	got, err := ParseJUnit(strings.NewReader(data.String()))
	if err != nil || got.Tests != 28 || got.Failed != 25 || got.Errors != 1 || got.Skipped != 1 || !got.Truncated || len(got.Failures) != MaxJUnitFailures || got.Failures[0].Class != "suite" {
		t.Fatalf("summary: %#v %v", got, err)
	}
}

func TestParseJUnitRejectsMalformedUnsafeAndOversizedXML(t *testing.T) {
	for _, source := range []string{`<testsuite>`, `<testsuite/><testsuite/>`, `<!DOCTYPE testsuite><testsuite/>`, `<wrong/>`, `<testsuite><testcase><testcase/></testcase></testsuite>`, strings.Repeat(" ", MaxJUnitBytes+1), strings.Repeat("<testsuite>", 65) + strings.Repeat("</testsuite>", 65)} {
		if _, err := ParseJUnit(strings.NewReader(source)); err == nil {
			t.Fatalf("invalid report accepted: %.100s", source)
		}
	}
}

func TestParseJUnitKeepsLaterMessageAfterWhitespace(t *testing.T) {
	source := `<testsuite>
<testcase name="attribute"><failure message="  "/><error message="useful details"/></testcase>
<testcase name="body"><failure>  <![CDATA[  ]]></failure><error message="other details"/></testcase>
</testsuite>`
	result, err := ParseJUnit(strings.NewReader(source))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Failures) != 2 || result.Failures[0].Message != "useful details" || result.Failures[1].Message != "other details" {
		t.Fatalf("failure details: %#v", result.Failures)
	}
}

func TestReadJUnitReportsPreservesValidSummariesAndSkipsSymlinks(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{"a.xml": `<testsuite><testcase name="bad"><failure/></testcase></testsuite>`, "b.xml": "invalid"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "a.xml"), filepath.Join(root, "link.xml")); err != nil {
		t.Skip(err)
	}
	got, err := ReadJUnitReports(context.Background(), root, []string{"*.xml", "a.xml"})
	if err == nil || got == nil || got.Tests != 1 || got.Failed != 1 {
		t.Fatalf("summary: %#v %v", got, err)
	}
}
