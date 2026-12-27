package httpinspector

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

const (
	// maxHeadSize limits the request or status line and the headers of a message.
	maxHeadSize   = 1 << 20
	maxMethodSize = 24
	maxChunkLine  = 4096
)

type bodyKind int

const (
	bodyLength bodyKind = iota
	bodyChunked
	bodyUntilClose
)

// body tells where the body of a message ends.
type body struct {
	kind   bodyKind
	length int64 // for bodyLength
}

type filterState int

const (
	stateHead filterState = iota
	stateData
	stateChunkSize
	stateChunkData
	stateTrailer
	stateRaw
)

// messageFilter rewrites the heads of the HTTP messages in a stream of data.
// Bodies pass through as they arrive.
type messageFilter struct {
	isHTTP  func(data []byte) (match, more bool)
	rewrite func(head []byte) ([]byte, body, error)

	state  filterState
	buffer []byte // the incomplete head or chunk line
	left   int64  // bytes left of the body or chunk
}

// passThrough makes the filter pass everything on as it is.
func (f *messageFilter) passThrough() { f.state = stateRaw }

// filter takes the next data and returns what to pass on.
func (f *messageFilter) filter(data []byte) ([]byte, error) {
	var out []byte
	for len(data) > 0 {
		switch f.state {
		case stateHead:
			f.buffer = append(f.buffer, data...)
			data = nil
			start := bytes.TrimLeft(f.buffer, "\r\n") // may follow a body
			match, more := f.isHTTP(start)
			if more {
				continue
			}
			if !match {
				f.passThrough()
				data, f.buffer = f.buffer, nil
				continue
			}
			f.buffer = start
			end := headEnd(f.buffer)
			if end < 0 {
				if len(f.buffer) > maxHeadSize {
					return out, fmt.Errorf("%w: headers are too large", ErrMalformedHTTP)
				}
				continue
			}
			head, next, err := f.rewrite(f.buffer[:end])
			if err != nil {
				return out, err
			}
			out = append(out, head...)
			data, f.buffer = f.buffer[end:], nil
			f.startBody(next)
		case stateData, stateChunkData:
			n := min(int64(len(data)), f.left)
			out = append(out, data[:n]...)
			data = data[n:]
			if f.left -= n; f.left > 0 {
				continue
			}
			if f.state == stateData {
				f.state = stateHead
			} else {
				f.state = stateChunkSize
			}
		case stateChunkSize, stateTrailer:
			n := bytes.IndexByte(data, '\n') + 1
			if n == 0 {
				n = len(data)
			}
			f.buffer = append(f.buffer, data[:n]...)
			out = append(out, data[:n]...)
			data = data[n:]
			if err := f.endLine(); err != nil {
				return out, err
			}
		case stateRaw:
			if len(f.buffer) > 0 {
				out = append(out, f.buffer...)
				f.buffer = nil
			}
			return append(out, data...), nil
		}
	}
	return out, nil
}

func (f *messageFilter) startBody(b body) {
	switch {
	case b.kind == bodyUntilClose:
		f.passThrough()
	case b.kind == bodyChunked:
		f.state = stateChunkSize
	case b.length > 0:
		f.state, f.left = stateData, b.length
	default:
		f.state = stateHead
	}
}

// endLine handles the chunk size or trailer line in the buffer if it is
// complete.
func (f *messageFilter) endLine() error {
	if !bytes.HasSuffix(f.buffer, []byte("\n")) {
		if len(f.buffer) > maxChunkLine {
			return fmt.Errorf("%w: chunk line is too long", ErrMalformedHTTP)
		}
		return nil
	}
	line := strings.TrimRight(string(f.buffer), "\r\n")
	f.buffer = nil
	if f.state == stateTrailer {
		if line == "" {
			f.state = stateHead
		}
		return nil
	}
	digits, _, _ := strings.Cut(line, ";")
	size, err := strconv.ParseUint(strings.TrimSpace(digits), 16, 62)
	if err != nil {
		return fmt.Errorf("%w: chunk size %q", ErrMalformedHTTP, digits)
	}
	if size == 0 {
		f.state = stateTrailer
		return nil
	}
	f.state, f.left = stateChunkData, int64(size)+2 // with the line end after it
	return nil
}

// headEnd returns the length of the head at the start of data, with the empty
// line after it, or -1 if it isn't complete.
func headEnd(data []byte) int {
	for i := 0; ; {
		n := bytes.IndexByte(data[i:], '\n')
		if n < 0 {
			return -1
		}
		i += n + 1
		if bytes.HasPrefix(data[i:], []byte("\n")) {
			return i + 1
		}
		if bytes.HasPrefix(data[i:], []byte("\r\n")) {
			return i + 2
		}
	}
}
