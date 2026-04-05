// Package mjpeg parses the raw MJPEG stream produced by libcamera-vid and
// ffmpeg when piping to stdout.
//
// Both tools emit concatenated JPEG frames with no MIME multipart headers.
// Each frame starts with the JPEG SOI marker (0xFF 0xD8) and ends with the
// EOI marker (0xFF 0xD9). The Reader scans for these markers in a buffered
// read loop.
package mjpeg

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
)

var (
	soiMarker = []byte{0xFF, 0xD8}
	eoiMarker = []byte{0xFF, 0xD9}
)

const maxFrameSize = 64 * 1024 * 1024 // 64 MB — covers a full 64MP JPEG

// Frame holds one complete JPEG frame.
type Frame struct {
	Data []byte
}

// Reader parses a raw MJPEG byte stream from an io.Reader.
type Reader struct {
	r   *bufio.Reader
	buf []byte
}

// NewReader creates a Reader wrapping r.
func NewReader(r io.Reader) *Reader {
	return &Reader{r: bufio.NewReaderSize(r, 64*1024)}
}

// Next blocks until the next complete JPEG frame is available.
// Returns io.EOF when the stream ends cleanly.
// Partial frames at EOF (no closing EOI) are discarded.
func (mr *Reader) Next() (Frame, error) {
	for {
		// Refill the buffer.
		chunk := make([]byte, 32*1024)
		n, err := mr.r.Read(chunk)
		if n > 0 {
			mr.buf = append(mr.buf, chunk[:n]...)
		}
		if err != nil {
			if err == io.EOF {
				return Frame{}, io.EOF
			}
			return Frame{}, fmt.Errorf("read stream: %w", err)
		}

		if len(mr.buf) > maxFrameSize {
			// Runaway buffer — likely a corrupt stream. Reset to next SOI.
			mr.buf = mr.buf[:0]
			continue
		}

		// Find SOI to establish frame start.
		soiIdx := bytes.Index(mr.buf, soiMarker)
		if soiIdx < 0 {
			continue
		}
		if soiIdx > 0 {
			// Discard bytes before SOI.
			mr.buf = mr.buf[soiIdx:]
		}

		// Find EOI after SOI.
		eoiIdx := bytes.Index(mr.buf[2:], eoiMarker)
		if eoiIdx < 0 {
			continue
		}
		eoiIdx += 2 // adjust for the slice offset above

		// Extract the complete JPEG frame.
		end := eoiIdx + 2
		frame := make([]byte, end)
		copy(frame, mr.buf[:end])

		// Advance the buffer past this frame.
		mr.buf = mr.buf[end:]

		return Frame{Data: frame}, nil
	}
}
