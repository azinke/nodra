package engine

import (
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"sync"
)

const maxCoverageLine = 64 * 1024

var coverageNumber = regexp.MustCompile(`[0-9]+(?:\.[0-9]+)?`)

// Coverage is deliberately line-scoped and bounded. Oversized lines are
// discarded rather than retaining unbounded logs or matching truncated data.
type coverageStream struct {
	mu              sync.Mutex
	pattern         *regexp.Regexp
	value           *float64
	err             error
	streams         [2]coverageLine
	sequence        uint64
	matchedSequence uint64
}

type coverageLine struct {
	data     []byte
	dropping bool
	sequence uint64
}

type coverageWriter struct {
	collector *coverageStream
	stream    int
	writer    io.Writer
}

func (writer coverageWriter) Write(data []byte) (int, error) {
	n, err := writer.writer.Write(data)
	writer.collector.feed(writer.stream, data[:n])
	return n, err
}

func (collector *coverageStream) feed(stream int, data []byte) {
	collector.mu.Lock()
	defer collector.mu.Unlock()
	line := &collector.streams[stream]
	collector.sequence++
	for _, b := range data {
		line.sequence = collector.sequence
		if b == '\n' {
			if !line.dropping {
				collector.match(line.data, line.sequence)
			}
			line.data, line.dropping = line.data[:0], false
		} else if !line.dropping {
			if len(line.data) == maxCoverageLine {
				collector.err = fmt.Errorf("coverage line exceeds %d bytes; line discarded", maxCoverageLine)
				line.data, line.dropping = line.data[:0], true
			} else {
				line.data = append(line.data, b)
			}
		}
	}
}

func (collector *coverageStream) match(line []byte, sequence uint64) {
	spans := collector.pattern.FindAllIndex(line, -1)
	if len(spans) == 0 || sequence < collector.matchedSequence {
		return
	}
	collector.matchedSequence = sequence
	collector.value = nil
	span := spans[len(spans)-1]
	number := coverageNumber.Find(line[span[0]:span[1]])
	if len(number) == 0 {
		collector.err = fmt.Errorf("coverage regexp matched output without a numeric value")
		return
	}
	value, err := strconv.ParseFloat(string(number), 64)
	if err != nil || math.IsInf(value, 0) || value < 0 || value > 100 {
		collector.err = fmt.Errorf("coverage value is not a finite percentage between 0 and 100")
		return
	}
	collector.value = &value
}

func (collector *coverageStream) finish() (*float64, error) {
	collector.mu.Lock()
	defer collector.mu.Unlock()
	for i := range collector.streams {
		line := &collector.streams[i]
		if !line.dropping && len(line.data) > 0 {
			collector.match(line.data, line.sequence)
		}
		line.data = nil
	}
	return collector.value, collector.err
}

func coverageOutput(pattern string, output JobOutput) (JobOutput, *coverageStream) {
	if pattern == "" {
		return output, nil
	}
	collector := &coverageStream{pattern: regexp.MustCompile(pattern)}
	return JobOutput{
		Stdout:      coverageWriter{collector: collector, writer: output.Stdout},
		Stderr:      coverageWriter{collector: collector, stream: 1, writer: output.Stderr},
		Diagnostics: output.Diagnostics,
		Preview:     output.Preview,
	}, collector
}
