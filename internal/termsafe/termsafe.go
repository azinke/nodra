// Package termsafe removes terminal controls from untrusted streamed text.
package termsafe

import "io"

type state uint8

const (
	normal state = iota
	escape
	csi
	osc
	oscEscape
)

type Filter struct {
	state state
	cr    bool
}

func (filter *Filter) Next(value byte) (byte, bool) {
	switch filter.state {
	case escape:
		switch value {
		case '[':
			filter.state = csi
		case ']':
			filter.state = osc
		default:
			filter.state = normal
		}
		return 0, false
	case csi:
		if value >= 0x40 && value <= 0x7e {
			filter.state = normal
		}
		return 0, false
	case osc:
		if value == 0x07 {
			filter.state = normal
		} else if value == 0x1b {
			filter.state = oscEscape
		}
		return 0, false
	case oscEscape:
		if value == '\\' {
			filter.state = normal
		} else {
			filter.state = osc
		}
		return 0, false
	}
	if value == 0x1b {
		filter.state = escape
		return 0, false
	}
	if value == '\r' {
		filter.cr = true
		return '\n', true
	}
	if value == '\n' && filter.cr {
		filter.cr = false
		return 0, false
	}
	if value < 0x20 && value != '\n' && value != '\t' || value == 0x7f {
		return 0, false
	}
	filter.cr = false
	return value, true
}

func Clean(data []byte) []byte {
	var filter Filter
	clean := make([]byte, 0, len(data))
	for _, value := range data {
		if safe, ok := filter.Next(value); ok {
			clean = append(clean, safe)
		}
	}
	return clean
}

type Writer struct {
	output io.Writer
	filter Filter
}

func NewWriter(output io.Writer) *Writer { return &Writer{output: output} }

func (writer *Writer) Write(data []byte) (int, error) {
	chunk := make([]byte, 0, 4096)
	flush := func() error {
		for remaining := chunk; len(remaining) > 0; {
			n, err := writer.output.Write(remaining)
			remaining = remaining[n:]
			if err != nil {
				return err
			}
			if n == 0 {
				return io.ErrShortWrite
			}
		}
		chunk = chunk[:0]
		return nil
	}
	for _, value := range data {
		if safe, ok := writer.filter.Next(value); ok {
			chunk = append(chunk, safe)
			if len(chunk) == 4096 {
				if err := flush(); err != nil {
					return 0, err
				}
			}
		}
	}
	if err := flush(); err != nil {
		return 0, err
	}
	return len(data), nil
}
