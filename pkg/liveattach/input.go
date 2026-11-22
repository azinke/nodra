package liveattach

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
)

// ContextReader is an optional source whose reads can be interrupted without
// closing the caller's stream. Attach also supports *os.File and in-memory
// byte/string readers; it rejects other potentially blocking readers.
type ContextReader interface {
	ReadContext(context.Context, []byte) (int, error)
}

type inputTerminalKey struct{}
type nonTerminalInputKey struct{}

// NonTerminalInput reports whether the attachment client supplied non-terminal
// input, including nil. It is false for legacy clients and other contexts.
// A true value does not guarantee that the input will eventually reach EOF.
func NonTerminalInput(ctx context.Context) bool {
	value, _ := ctx.Value(nonTerminalInputKey{}).(bool)
	return value
}

func validateInput(reader io.Reader) error {
	switch reader.(type) {
	case nil, *os.File, *bytes.Reader, *bytes.Buffer, *strings.Reader, ContextReader:
		return nil
	default:
		return errors.New("live attachment stdin must be a file, in-memory reader, or ContextReader")
	}
}

func copyInput(ctx context.Context, writer io.Writer, reader io.Reader) error {
	if file, ok := reader.(*os.File); ok {
		return copyFileInput(ctx, writer, file)
	}
	buffer := make([]byte, 4096)
	for reader != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		var n int
		var err error
		if source, ok := reader.(ContextReader); ok {
			n, err = source.ReadContext(ctx, buffer)
		} else {
			n, err = reader.Read(buffer)
		}
		if n > 0 {
			if _, writeErr := writer.Write(buffer[:n]); writeErr != nil {
				return writeErr
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
	return nil
}
