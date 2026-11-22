package liveattach

import (
	"encoding/binary"
	"errors"
	"io"
	"sync"
)

const maxFrame = 64 * 1024

var errFrameTooLarge = errors.New("live attachment frame too large")

func readFrame(reader io.Reader) (byte, []byte, error) {
	var header [5]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return 0, nil, err
	}
	size := binary.BigEndian.Uint32(header[1:])
	if size > maxFrame {
		return 0, nil, errFrameTooLarge
	}
	data := make([]byte, size)
	_, err := io.ReadFull(reader, data)
	return header[0], data, err
}

func writeFrame(writer io.Writer, tag byte, data []byte) error {
	if len(data) > maxFrame {
		return errFrameTooLarge
	}
	var header [5]byte
	header[0] = tag
	binary.BigEndian.PutUint32(header[1:], uint32(len(data)))
	for _, part := range [][]byte{header[:], data} {
		for len(part) > 0 {
			n, err := writer.Write(part)
			if err != nil {
				return err
			}
			if n == 0 {
				return io.ErrShortWrite
			}
			part = part[n:]
		}
	}
	return nil
}

type streamWriter struct {
	mu   sync.Mutex
	conn io.Writer
}

func (writer *streamWriter) write(tag byte, data []byte) error {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return writeFrame(writer.conn, tag, data)
}

type taggedWriter struct {
	writer *streamWriter
	tag    byte
}

func (writer taggedWriter) Write(data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		chunk := min(len(data), maxFrame)
		if err := writer.writer.write(writer.tag, data[:chunk]); err != nil {
			return written, err
		}
		written += chunk
		data = data[chunk:]
	}
	return written, nil
}
