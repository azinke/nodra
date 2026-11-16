package artifact

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"testing"
)

func TestContractsAreDefensive(t *testing.T) {
	paths := []string{"out/result.txt"}
	output, err := NewOutput(paths, "")
	if err != nil {
		t.Fatal(err)
	}
	paths[0] = "../changed"
	got := output.Paths()
	got[0] = "changed"
	if output.When() != OnSuccess || !reflect.DeepEqual(output.Paths(), []string{"out/result.txt"}) {
		t.Fatalf("output was not defensively copied: %#v", output.Paths())
	}
	producers := []string{"compile"}
	input, err := NewInput(producers)
	if err != nil {
		t.Fatal(err)
	}
	producers[0] = "changed"
	got = input.Producers()
	got[0] = "changed"
	if !reflect.DeepEqual(input.Producers(), []string{"compile"}) {
		t.Fatalf("input was not defensively copied: %#v", input.Producers())
	}
	for _, name := range []string{"../outside", "/absolute", "*.txt", "file:stream", `a\b`, "a/../b", "a//b"} {
		if _, err := NewOutput([]string{name}, OnSuccess); err == nil {
			t.Errorf("accepted unsafe path %q", name)
		}
	}
}

type cancelAfterRead struct {
	cancel context.CancelFunc
	done   bool
}

func (reader *cancelAfterRead) Read(data []byte) (int, error) {
	if reader.done {
		return 0, io.EOF
	}
	reader.done = true
	copy(data, "first")
	reader.cancel()
	return len("first"), nil
}

func TestBoundedCopyStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var destination bytes.Buffer
	_, err := copyBounded(ctx, &destination, &cancelAfterRead{cancel: cancel}, 100)
	if !errors.Is(err, context.Canceled) || destination.Len() != 0 {
		t.Fatalf("copy wrote data after cancellation: %q, %v", destination.String(), err)
	}
}
