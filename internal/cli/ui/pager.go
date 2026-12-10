package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"

	"github.com/azinke/nodra/internal/termsafe"
)

// Page spools sanitized output before invoking less, so quitting early does not
// interrupt verification of the stored content. With color, command preview
// lines are styled after sanitization, so less only receives our own SGR codes.
func Page(ctx context.Context, input io.Reader, output, stderr io.Writer, color bool, copyContent func(io.Writer) error) (result error) {
	file, err := os.CreateTemp("", "nodra-pager-*")
	if err != nil {
		return fmt.Errorf("create pager spool: %w", err)
	}
	defer func() { result = errors.Join(result, os.Remove(file.Name())) }()
	var spool io.Writer = &viewerContextWriter{ctx: ctx, output: file}
	var colorWriter *commandPreviewColorWriter
	flags := "-FX"
	if color {
		colorWriter = &commandPreviewColorWriter{output: spool, lineStart: true}
		spool, flags = colorWriter, "-FRX"
	}
	err = copyContent(termsafe.NewWriter(spool))
	if colorWriter != nil {
		err = errors.Join(err, colorWriter.Close())
	}
	err = errors.Join(err, file.Close())
	if err != nil {
		return err
	}
	command := exec.CommandContext(ctx, "less", flags, "--", file.Name())
	command.Stdin, command.Stdout, command.Stderr = input, output, stderr
	command.Env = append(os.Environ(), "LESSSECURE=1")
	if err := command.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("run pager (install less or use --non-interactive): %w", err)
	}
	return nil
}
