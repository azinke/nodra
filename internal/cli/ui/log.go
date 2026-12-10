package ui

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"

	"github.com/azinke/nodra/internal/termsafe"
	"github.com/azinke/nodra/pkg/storage"
	"github.com/azinke/nodra/pkg/workflow"
)

type LogContent struct {
	Record storage.Record
	Copy   func(io.Writer) error
}

type commandPreviewColorWriter struct {
	output    io.Writer
	prefix    [2]byte
	prefixLen int
	lineStart bool
	colored   bool
	err       error
}

func (writer *commandPreviewColorWriter) Write(data []byte) (int, error) {
	if writer.err != nil {
		return 0, writer.err
	}
	output := make([]byte, 0, len(data)+16)
	for _, value := range data {
		if writer.lineStart {
			if value == '\n' {
				output = append(output, writer.prefix[:writer.prefixLen]...)
				output = append(output, value)
				writer.prefixLen = 0
				continue
			}
			writer.prefix[writer.prefixLen] = value
			writer.prefixLen++
			if writer.prefixLen < len(writer.prefix) {
				continue
			}
			if writer.prefix == [2]byte{'$', ' '} {
				output = append(output, "\x1b[36m"...)
				writer.colored = true
			}
			output = append(output, writer.prefix[:]...)
			writer.prefixLen = 0
			writer.lineStart = false
			continue
		}
		if value == '\n' {
			if writer.colored {
				output = append(output, "\x1b[0m"...)
				writer.colored = false
			}
			writer.lineStart = true
		}
		output = append(output, value)
	}
	if err := writeFull(writer.output, output); err != nil {
		writer.err = err
		return 0, err
	}
	return len(data), nil
}

func (writer *commandPreviewColorWriter) Close() error {
	if writer.err != nil {
		return writer.err
	}
	var output []byte
	if writer.prefixLen > 0 {
		output = append(output, writer.prefix[:writer.prefixLen]...)
		writer.prefixLen = 0
	}
	if writer.colored {
		output = append(output, "\x1b[0m"...)
		writer.colored = false
	}
	writer.err = writeFull(writer.output, output)
	return writer.err
}

type jsonLogWriter struct {
	output  io.Writer
	prefix  []byte
	started bool
	pending []byte
	err     error
}

func (writer *jsonLogWriter) write(data []byte) error {
	if writer.err == nil {
		writer.err = writeFull(writer.output, data)
	}
	return writer.err
}

func (writer *jsonLogWriter) start() error {
	if writer.started {
		return nil
	}
	writer.started = true
	return writer.write(writer.prefix)
}

func (writer *jsonLogWriter) Write(data []byte) (int, error) {
	length := len(data)
	data = append(writer.pending, data...)
	writer.pending = nil
	for index := 0; index < len(data); {
		if !utf8.FullRune(data[index:]) {
			writer.pending = append(writer.pending, data[index:]...)
			data = data[:index]
			break
		}
		_, size := utf8.DecodeRune(data[index:])
		index += size
	}
	if len(data) == 0 {
		return length, nil
	}
	if err := writer.start(); err != nil {
		return 0, err
	}
	encoded, err := json.Marshal(string(data))
	if err != nil {
		return 0, err
	}
	if err := writer.write(encoded[1 : len(encoded)-1]); err != nil {
		return 0, err
	}
	return length, nil
}

func (writer *jsonLogWriter) finish(sourceErr error) error {
	if err := writer.start(); err != nil {
		return err
	}
	if len(writer.pending) > 0 {
		encoded, err := json.Marshal(string(writer.pending))
		if err != nil {
			return err
		}
		if err := writer.write(encoded[1 : len(encoded)-1]); err != nil {
			return err
		}
	}
	ending := "\"},\"exit_code\":0}\n"
	if sourceErr != nil {
		message, err := json.Marshal(sourceErr.Error())
		if err != nil {
			return err
		}
		ending = "\"},\"exit_code\":3,\"error\":" + string(message) + "}\n"
	}
	return writer.write([]byte(ending))
}

func (reporter *Reporter) writeLog(outcome Outcome, log LogContent) error {
	if reporter.format == "text" {
		var colorWriter *commandPreviewColorWriter
		output := reporter.options.Stdout
		if reporter.color {
			colorWriter = &commandPreviewColorWriter{output: output, lineStart: true}
			output = colorWriter
		}
		err := log.Copy(termsafe.NewWriter(output))
		if colorWriter != nil {
			err = errors.Join(err, colorWriter.Close())
		}
		if err != nil {
			reporter.recordError(err)
			return errors.Join(err, reporter.writeSeverity(workflow.SeverityError, "error: "+err.Error()+"\n"))
		}
		return nil
	}
	record, err := json.Marshal(log.Record)
	if err != nil {
		return err
	}
	command, err := json.Marshal(outcome.Command)
	if err != nil {
		return err
	}
	prefix := "{"
	if reporter.format == "jsonl" {
		prefix = "{\"type\":\"result\","
	}
	stream := &jsonLogWriter{
		output: reporter.options.Stdout,
		prefix: fmt.Appendf(nil, "%s\"version\":%d,\"command\":%s,\"data\":{\"record\":%s,\"content\":\"",
			prefix, outcome.Version, command, record),
	}
	err = log.Copy(termsafe.NewWriter(stream))
	if err == nil {
		return stream.finish(nil)
	}
	if !stream.started {
		outcome.Data, outcome.ExitCode, outcome.Error = nil, 3, err.Error()
		encodeErr := reporter.writeJSON(reporter.resultDocument(outcome))
		return errors.Join(err, encodeErr)
	}
	if stream.err != nil {
		return errors.Join(err, stream.err)
	}
	return errors.Join(err, stream.finish(err))
}
