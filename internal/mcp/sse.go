package mcp

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

type sseEvent struct {
	Data     []byte
	Type     string
	ID       string
	HasID    bool
	Retry    time.Duration
	HasRetry bool
}

// sseDecoder limits each event, rather than buffering a potentially infinite
// stream. Control-only events are retained for resumability and retry timing.
type sseDecoder struct {
	scanner *bufio.Scanner
	first   bool
}

func newSSEDecoder(reader io.Reader) *sseDecoder {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), int(maxHTTPResponseBodyBytes)+2)
	scanner.Split(splitSSELines)
	return &sseDecoder{scanner: scanner, first: true}
}

func splitSSELines(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.IndexAny(data, "\r\n"); i >= 0 {
		if data[i] == '\r' {
			if i+1 == len(data) && !atEOF {
				return 0, nil, nil
			}
			if i+1 < len(data) && data[i+1] == '\n' {
				return i + 2, data[:i], nil
			}
		}
		return i + 1, data[:i], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func (d *sseDecoder) Next() (sseEvent, error) {
	var event sseEvent
	var data strings.Builder
	var size int64
	flush := func() sseEvent {
		if data.Len() > 0 {
			event.Data = []byte(strings.TrimSuffix(data.String(), "\n"))
		}
		return event
	}
	for d.scanner.Scan() {
		line := d.scanner.Text()
		if d.first {
			line = strings.TrimPrefix(line, "\ufeff")
			d.first = false
		}
		size += int64(len(line)) + 1
		if size > maxHTTPResponseBodyBytes {
			return sseEvent{}, fmt.Errorf("MCP SSE event exceeds %d-byte limit", maxHTTPResponseBodyBytes)
		}
		if line == "" {
			return flush(), nil
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "data":
			data.WriteString(value)
			data.WriteByte('\n')
		case "event":
			event.Type = value
		case "id":
			if !strings.ContainsRune(value, '\x00') {
				event.ID, event.HasID = value, true
			}
		case "retry":
			if value != "" && strings.IndexFunc(value, func(r rune) bool { return r < '0' || r > '9' }) < 0 {
				if ms, err := strconv.ParseUint(value, 10, 64); err == nil && ms <= uint64((1<<63-1)/time.Millisecond) {
					event.Retry, event.HasRetry = time.Duration(ms)*time.Millisecond, true
				}
			}
		}
	}
	if err := d.scanner.Err(); err != nil {
		return sseEvent{}, fmt.Errorf("MCP SSE read failed: %w", err)
	}
	// A disconnected stream can end halfway through an event. Only a blank
	// line commits it; accepting an unterminated event could advance a resume
	// cursor past data the server still considers undelivered.
	return sseEvent{}, io.EOF
}
