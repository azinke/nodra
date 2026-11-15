package termsafe

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestFragmentedControlsAndCRLFAreNormalized(t *testing.T) {
	var output bytes.Buffer
	writer := NewWriter(&output)
	for _, chunk := range []string{"\x1b]", "0;title", "\x07hello\r", "\n\x1b[3", "1mworld\x1b[0m\r", "\n"} {
		if _, err := io.WriteString(writer, chunk); err != nil {
			t.Fatal(err)
		}
	}
	if output.String() != "hello\nworld\n" {
		t.Fatalf("fragmented text: %q", output.String())
	}
}

type boundedWriter struct {
	max int
}

func (writer *boundedWriter) Write(data []byte) (int, error) {
	writer.max = max(writer.max, len(data))
	return len(data), nil
}

func TestLargeWritesUseBoundedChunks(t *testing.T) {
	target := &boundedWriter{}
	writer := NewWriter(target)
	content := strings.Repeat("x", 20000)
	if n, err := io.WriteString(writer, content); err != nil || n != len(content) || target.max > 4096 {
		t.Fatalf("unbounded/incomplete write: %d %d %v", n, target.max, err)
	}
}

type failedWriter struct{}

func (failedWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestOutputFailuresPropagate(t *testing.T) {
	if _, err := io.WriteString(NewWriter(failedWriter{}), "hello"); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("output error lost: %v", err)
	}
}
