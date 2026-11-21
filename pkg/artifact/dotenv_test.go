package artifact

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type failedDotenvReader struct{ err error }

func (reader failedDotenvReader) Read([]byte) (int, error) { return 0, reader.err }

func TestParseDotenv(t *testing.T) {
	input := "\ufeffA=one\r\nB = two=three \r\nQUOTED=\"quoted\"\nEMPTY=\nUTF8=olá\nLITERAL=${A}\\n # text\nUNICODE_SPACE=\u00a0text\u00a0\n"
	got, err := ParseDotenv(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"A": "one", "B": "two=three", "QUOTED": `"quoted"`, "EMPTY": "", "UTF8": "olá",
		"LITERAL": `${A}\n # text`, "UNICODE_SPACE": "\u00a0text\u00a0",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseDotenv() = %#v, want %#v", got, want)
	}
}

func TestParseDotenvSizeBoundary(t *testing.T) {
	input := "A=" + strings.Repeat("x", MaxDotenvBytes-3)
	if _, err := ParseDotenv(strings.NewReader(input)); err != nil {
		t.Fatalf("report below size limit rejected: %v", err)
	}
	if _, err := ParseDotenv(strings.NewReader(input + "x")); err == nil {
		t.Fatal("report at size limit accepted")
	}
}

func TestParseDotenvRejectsInvalidInput(t *testing.T) {
	tests := map[string]string{
		"empty line":       "A=one\n\nB=two",
		"comment":          "# comment\nA=one",
		"missing equals":   "VALUE",
		"invalid name":     "A-B=value",
		"unicode name":     "\u00a0A=value",
		"key control":      "\tA=value",
		"trailing key tab": "A\t=value",
		"duplicate name":   "A=one\nA=two",
		"control":          "A=private\x01value",
		"leading control":  "A=\tvalue",
		"unicode control":  "A=value\u0085",
		"invalid encoding": "A=\xff",
		"oversized":        "A=" + strings.Repeat("x", MaxDotenvBytes),
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := ParseDotenv(strings.NewReader(input))
			if err == nil {
				t.Fatal("invalid dotenv report was accepted")
			}
			if strings.Contains(err.Error(), "private") {
				t.Fatal("error disclosed a report value")
			}
		})
	}
}

func TestParseDotenvVariableLimit(t *testing.T) {
	var input strings.Builder
	for i := 0; i < MaxDotenvVariables; i++ {
		fmt.Fprintf(&input, "V%d=x\n", i)
	}
	if _, err := ParseDotenv(strings.NewReader(input.String())); err != nil {
		t.Fatalf("report at variable limit rejected: %v", err)
	}
	fmt.Fprintf(&input, "V%d=x\n", MaxDotenvVariables)
	if _, err := ParseDotenv(strings.NewReader(input.String())); err == nil {
		t.Fatal("dotenv report exceeded the variable limit")
	}
}

func TestParseDotenvPropagatesReadFailure(t *testing.T) {
	want := errors.New("reader failure")
	if _, err := ParseDotenv(failedDotenvReader{err: want}); !errors.Is(err, want) {
		t.Fatalf("ParseDotenv error = %v, want reader failure", err)
	}
	if _, err := ParseDotenv(nil); err == nil {
		t.Fatal("nil dotenv reader was accepted")
	}
}

func TestReadDotenvReportsUsesPatternOrder(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"first.env": "VALUE=first\n",
		"last.env":  "VALUE=last\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ReadDotenvReports(context.Background(), root, []string{"first.env", "last.env"})
	if err != nil {
		t.Fatal(err)
	}
	if got["VALUE"] != "last" {
		t.Fatalf("dotenv value = %q, want the later report's value", got["VALUE"])
	}
}

func BenchmarkParseDotenv(b *testing.B) {
	var builder strings.Builder
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&builder, "VALUE_%d=payload\n", i)
	}
	input := builder.String()
	b.SetBytes(int64(len(input)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ParseDotenv(strings.NewReader(input)); err != nil {
			b.Fatal(err)
		}
	}
}
