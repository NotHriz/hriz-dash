package collector

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	defaultLogTail    = 250
	maxLogTail        = 500
	logReadChunkBytes = 4096
	maxLogLineBytes   = 16 * 1024
	truncatedSuffix   = " [truncated]"
)

// ErrLogsUnsupported is returned when Docker reports HTTP 501 for a container's logging driver.
var ErrLogsUnsupported = errors.New("logs unavailable for this container's logging driver")

// LogOptions configures Docker container log streaming.
type LogOptions struct {
	Tail       int
	Follow     bool
	Timestamps bool
}

// LogEntry represents a single decoded, ANSI-stripped log line.
type LogEntry struct {
	Stream    string `json:"stream"`
	Timestamp string `json:"ts,omitempty"`
	Text      string `json:"text"`
}

type lineBuffer struct {
	buf       []byte
	truncated bool
}

func (lb *lineBuffer) hasData() bool {
	return len(lb.buf) > 0 || lb.truncated
}

func (lb *lineBuffer) reset() {
	lb.buf = lb.buf[:0]
	lb.truncated = false
}

// consume appends bytes up to the first newline. When a newline is found, it
// finalizes the line, resets the buffer, and returns ok=true along with the
// number of bytes consumed (including the newline).
func (lb *lineBuffer) consume(stream string, data []byte) (LogEntry, int, bool) {
	nl := bytes.IndexByte(data, '\n')
	if nl >= 0 {
		seg := data[:nl]
		if !lb.truncated {
			lb.appendBounded(seg)
		}
		entry := finalizeLogLine(stream, lb.buf, lb.truncated)
		lb.reset()
		return entry, nl + 1, true
	}
	if !lb.truncated {
		lb.appendBounded(data)
	}
	return LogEntry{}, len(data), false
}

func (lb *lineBuffer) appendBounded(p []byte) {
	avail := maxLogLineBytes - len(lb.buf)
	if len(p) > avail {
		lb.buf = append(lb.buf, p[:avail]...)
		lb.truncated = true
		return
	}
	lb.buf = append(lb.buf, p...)
}

func (lb *lineBuffer) flush(stream string) LogEntry {
	entry := finalizeLogLine(stream, lb.buf, lb.truncated)
	lb.reset()
	return entry
}

// LogStream incrementally decodes a Docker container log HTTP response body.
// Close may be called concurrently with Next to unblock an active read.
type LogStream struct {
	body      io.ReadCloser
	closeOnce sync.Once
	closeErr  error

	isTTY   bool
	eof     bool
	readErr error

	header         [8]byte
	frameRemaining uint32
	frameStream    string

	chunkBuf    [logReadChunkBytes]byte
	chunkPos    int
	chunkEnd    int
	chunkStream string

	stdoutBuf lineBuffer
	stderrBuf lineBuffer
}

// NewLogStream wraps an io.ReadCloser with a Docker raw or multiplexed log decoder.
func NewLogStream(body io.ReadCloser, isTTY bool) *LogStream {
	return &LogStream{
		body:        body,
		isTTY:       isTTY,
		frameStream: "stdout",
		chunkStream: "stdout",
	}
}

// Close closes the underlying stream safely and idempotently without mutating
// decoder state read by Next.
func (s *LogStream) Close() error {
	s.closeOnce.Do(func() {
		if s.body != nil {
			s.closeErr = s.body.Close()
		}
	})
	return s.closeErr
}

// Next decodes and returns the next log line, or io.EOF when the stream ends.
func (s *LogStream) Next() (LogEntry, error) {
	for {
		if s.chunkPos < s.chunkEnd {
			lb := s.bufferFor(s.chunkStream)
			entry, consumed, ok := lb.consume(s.chunkStream, s.chunkBuf[s.chunkPos:s.chunkEnd])
			s.chunkPos += consumed
			if ok {
				return entry, nil
			}
			continue
		}

		if s.eof {
			if s.stdoutBuf.hasData() {
				return s.stdoutBuf.flush("stdout"), nil
			}
			if s.stderrBuf.hasData() {
				return s.stderrBuf.flush("stderr"), nil
			}
			return LogEntry{}, io.EOF
		}
		if s.readErr != nil {
			err := s.readErr
			s.readErr = nil
			return LogEntry{}, err
		}

		if s.isTTY {
			n, err := s.body.Read(s.chunkBuf[:])
			if n > 0 {
				s.chunkPos = 0
				s.chunkEnd = n
				s.chunkStream = "stdout"
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					s.eof = true
					continue
				}
				if n > 0 {
					s.readErr = err
					continue
				}
				return LogEntry{}, err
			}
			continue
		}

		if s.frameRemaining == 0 {
			_, err := io.ReadFull(s.body, s.header[:])
			if err != nil {
				if errors.Is(err, io.EOF) {
					s.eof = true
					continue
				}
				return LogEntry{}, err
			}
			if s.header[0] == 2 {
				s.frameStream = "stderr"
			} else {
				s.frameStream = "stdout"
			}
			s.frameRemaining = binary.BigEndian.Uint32(s.header[4:8])
			if s.frameRemaining == 0 {
				continue
			}
		}

		toRead := len(s.chunkBuf)
		if uint32(toRead) > s.frameRemaining {
			toRead = int(s.frameRemaining)
		}
		n, err := s.body.Read(s.chunkBuf[:toRead])
		if n > 0 {
			s.frameRemaining -= uint32(n)
			s.chunkPos = 0
			s.chunkEnd = n
			s.chunkStream = s.frameStream
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				s.eof = true
				continue
			}
			if n > 0 {
				s.readErr = err
				continue
			}
			return LogEntry{}, err
		}
	}
}

func (s *LogStream) bufferFor(stream string) *lineBuffer {
	if stream == "stderr" {
		return &s.stderrBuf
	}
	return &s.stdoutBuf
}

// StreamLogs opens a live or historical log stream for the named container.
// Unlike Action, StreamLogs intentionally allows streaming the dashboard's own container.
func (dc *DockerClient) StreamLogs(ctx context.Context, name string, opts LogOptions) (*LogStream, error) {
	cleanName := strings.TrimPrefix(strings.TrimSpace(name), "/")
	if cleanName == "" {
		return nil, ErrContainerNotFound
	}

	list, err := dc.listContainers(ctx)
	if err != nil {
		return nil, err
	}

	var match *dockerContainerJSON
	for i := range list {
		if primaryContainerName(list[i].Names, list[i].ID) == cleanName {
			match = &list[i]
			break
		}
	}
	if match == nil {
		return nil, ErrContainerNotFound
	}

	tail := opts.Tail
	if tail <= 0 {
		tail = defaultLogTail
	} else if tail > maxLogTail {
		tail = maxLogTail
	}

	followParam := "0"
	if opts.Follow {
		followParam = "1"
	}
	tsParam := "0"
	if opts.Timestamps {
		tsParam = "1"
	}

	endpoint := fmt.Sprintf(
		"http://docker/%s/containers/%s/logs?stdout=1&stderr=1&follow=%s&timestamps=%s&tail=%d",
		dockerAPIVersion,
		url.PathEscape(match.ID),
		followParam,
		tsParam,
		tail,
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	resp, err := dc.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker logs %s: %w", cleanName, err)
	}

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusNotFound:
			return nil, ErrContainerNotFound
		case http.StatusNotImplemented:
			return nil, ErrLogsUnsupported
		default:
			return nil, fmt.Errorf("docker logs %s returned HTTP %d", cleanName, resp.StatusCode)
		}
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	var isTTY bool
	switch {
	case strings.Contains(ct, "raw-stream"):
		isTTY = true
	case strings.Contains(ct, "multiplexed-stream"):
		isTTY = false
	default:
		isTTY = dc.inspectContainerTTY(ctx, match.ID)
	}

	return NewLogStream(resp.Body, isTTY), nil
}

func (dc *DockerClient) inspectContainerTTY(ctx context.Context, id string) bool {
	reqCtx, cancel := context.WithTimeout(ctx, dc.statsTimeout)
	defer cancel()

	endpoint := fmt.Sprintf("http://docker/%s/containers/%s/json", dockerAPIVersion, url.PathEscape(id))
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false
	}
	resp, err := dc.httpClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}

	var info struct {
		Config struct {
			Tty bool `json:"Tty"`
		} `json:"Config"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return false
	}
	return info.Config.Tty
}

func finalizeLogLine(stream string, raw []byte, truncated bool) LogEntry {
	raw = bytes.TrimSuffix(raw, []byte{'\r'})
	if truncated {
		raw = trimIncompleteUTF8(raw)
	}

	var ts string
	payload := raw
	if sp := bytes.IndexByte(raw, ' '); sp > 0 {
		candidate := string(raw[:sp])
		if _, err := time.Parse(time.RFC3339Nano, candidate); err == nil {
			ts = candidate
			payload = raw[sp+1:]
		}
	}

	text := stripANSI(string(payload))
	if truncated {
		text += truncatedSuffix
	}

	return LogEntry{
		Stream:    stream,
		Timestamp: ts,
		Text:      text,
	}
}

func trimIncompleteUTF8(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	// Walk back at most 3 continuation bytes to find the last rune start.
	start := len(b) - 1
	for steps := 0; steps < 3 && start > 0 && (b[start]&0xC0) == 0x80; steps++ {
		start--
	}
	if (b[start]&0xC0) != 0x80 && !utf8.FullRune(b[start:]) {
		return b[:start]
	}
	return b
}

// stripANSI removes ANSI CSI, OSC, and 2-byte escape sequences as well as stray CR bytes.
func stripANSI(s string) string {
	if strings.IndexByte(s, 0x1b) < 0 && strings.IndexByte(s, '\r') < 0 {
		return s
	}

	var b strings.Builder
	b.Grow(len(s))

	for i := 0; i < len(s); {
		c := s[i]
		if c == '\r' {
			i++
			continue
		}
		if c != 0x1b {
			b.WriteByte(c)
			i++
			continue
		}

		// Escape sequence starting at i.
		i++
		if i >= len(s) {
			break
		}
		switch s[i] {
		case '[':
			// CSI sequence: ESC [ <params 0x30-0x3F>* <intermediates 0x20-0x2F>* <final 0x40-0x7E>
			i++
			for i < len(s) && s[i] >= 0x30 && s[i] <= 0x3f {
				i++
			}
			for i < len(s) && s[i] >= 0x20 && s[i] <= 0x2f {
				i++
			}
			if i < len(s) && s[i] >= 0x40 && s[i] <= 0x7e {
				i++
			}
		case ']':
			// OSC sequence: ESC ] ... (BEL or ST = ESC \)
			i++
			for i < len(s) {
				if s[i] == 0x07 {
					i++
					break
				}
				if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
					i += 2
					break
				}
				i++
			}
		default:
			// 2-byte escape (e.g. Fe sequences 0x40-0x5F) or charset designation.
			i++
		}
	}

	return b.String()
}
