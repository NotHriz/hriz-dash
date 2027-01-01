package collector

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func makeDockerFrame(stream byte, payload string) []byte {
	var buf bytes.Buffer
	var hdr [8]byte
	hdr[0] = stream
	binary.BigEndian.PutUint32(hdr[4:8], uint32(len(payload)))
	buf.Write(hdr[:])
	buf.WriteString(payload)
	return buf.Bytes()
}

func readAllLogEntries(t *testing.T, stream *LogStream) []LogEntry {
	t.Helper()
	var entries []LogEntry
	for {
		entry, err := stream.Next()
		if errors.Is(err, io.EOF) {
			return entries
		}
		if err != nil {
			t.Fatalf("stream.Next() unexpected error: %v", err)
		}
		entries = append(entries, entry)
	}
}

func TestDockerClientStreamLogsMultiplexedAndSelfAllowed(t *testing.T) {
	idSelf := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	var queryMu sync.Mutex
	var gotQuery string
	mux := http.NewServeMux()
	mux.HandleFunc("/v1.44/containers/json", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]dockerContainerJSON{
			{ID: idSelf, Names: []string{"/hriz-dash"}, State: "running"},
		})
	})
	mux.HandleFunc("/v1.44/containers/"+idSelf+"/logs", func(w http.ResponseWriter, r *http.Request) {
		queryMu.Lock()
		gotQuery = r.URL.RawQuery
		queryMu.Unlock()
		w.Header().Set("Content-Type", "application/vnd.docker.multiplexed-stream")
		// Zero-length frame should be ignored cleanly.
		_, _ = w.Write(makeDockerFrame(1, ""))
		// Multi-line stdout frame with timestamps and ANSI escapes.
		_, _ = w.Write(makeDockerFrame(1,
			"2026-01-01T12:00:00.123456789Z \x1b[32mhello\x1b[0m world\r\n"+
				"2026-01-01T12:00:01.000000000Z \x1b]0;window-title\x07line two\n",
		))
		// Single stderr line split across two frames.
		_, _ = w.Write(makeDockerFrame(2, "2026-01-01T12:00:02.500Z err "))
		_, _ = w.Write(makeDockerFrame(2, "part two\n"))
		// Final partial stdout line without trailing newline.
		_, _ = w.Write(makeDockerFrame(1, "trailing partial"))
	})

	sock := startMockDockerServer(t, mux)
	dc := NewDockerClient(DockerOptions{
		SocketPath:    sock,
		SelfContainer: "hriz-dash",
		Hostname:      "nonhex",
		MountInfoPath: filepath.Join(t.TempDir(), "missing"),
	})

	stream, err := dc.StreamLogs(context.Background(), "hriz-dash", LogOptions{
		Tail:       100,
		Follow:     true,
		Timestamps: true,
	})
	if err != nil {
		t.Fatalf("StreamLogs on self container failed: %v", err)
	}
	defer stream.Close()

	queryMu.Lock()
	q := gotQuery
	queryMu.Unlock()
	if !strings.Contains(q, "stdout=1") || !strings.Contains(q, "stderr=1") ||
		!strings.Contains(q, "follow=1") || !strings.Contains(q, "timestamps=1") ||
		!strings.Contains(q, "tail=100") {
		t.Errorf("unexpected Docker logs query: %q", q)
	}

	entries := readAllLogEntries(t, stream)
	want := []LogEntry{
		{Stream: "stdout", Timestamp: "2026-01-01T12:00:00.123456789Z", Text: "hello world"},
		{Stream: "stdout", Timestamp: "2026-01-01T12:00:01.000000000Z", Text: "line two"},
		{Stream: "stderr", Timestamp: "2026-01-01T12:00:02.500Z", Text: "err part two"},
		{Stream: "stdout", Timestamp: "", Text: "trailing partial"},
	}
	if len(entries) != len(want) {
		t.Fatalf("got %d entries (%+v), want %d", len(entries), entries, len(want))
	}
	for i := range want {
		if entries[i] != want[i] {
			t.Errorf("entry[%d] = %+v, want %+v", i, entries[i], want[i])
		}
	}
}

func TestDockerClientStreamLogsRawTTYAndInspectFallback(t *testing.T) {
	idRaw := "1111111111111111111111111111111111111111111111111111111111111111"
	idFallback := "2222222222222222222222222222222222222222222222222222222222222222"

	var inspectCalled atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/v1.44/containers/json", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]dockerContainerJSON{
			{ID: idRaw, Names: []string{"/tty-app"}, State: "running"},
			{ID: idFallback, Names: []string{"/fallback-tty"}, State: "running"},
		})
	})
	mux.HandleFunc("/v1.44/containers/"+idRaw+"/logs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.docker.raw-stream")
		_, _ = w.Write([]byte("2026-01-01T00:00:00Z \x1b[1;34mtty line 1\x1b[0m\r\nplain utf8: café 日本語\n"))
	})
	mux.HandleFunc("/v1.44/containers/"+idFallback+"/logs", func(w http.ResponseWriter, r *http.Request) {
		// Ambiguous Content-Type triggers /json inspect fallback.
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte("fallback tty output\r\n"))
	})
	mux.HandleFunc("/v1.44/containers/"+idFallback+"/json", func(w http.ResponseWriter, r *http.Request) {
		inspectCalled.Store(true)
		_, _ = w.Write([]byte(`{"Config":{"Tty":true}}`))
	})

	sock := startMockDockerServer(t, mux)
	dc := NewDockerClient(DockerOptions{
		SocketPath:    sock,
		Hostname:      "nonhex",
		MountInfoPath: filepath.Join(t.TempDir(), "missing"),
	})

	// Direct raw-stream Content-Type
	s1, err := dc.StreamLogs(context.Background(), "tty-app", LogOptions{Tail: 250, Timestamps: true})
	if err != nil {
		t.Fatalf("StreamLogs tty-app: %v", err)
	}
	defer s1.Close()
	got1 := readAllLogEntries(t, s1)
	if len(got1) != 2 || got1[0].Text != "tty line 1" || got1[0].Timestamp != "2026-01-01T00:00:00Z" || got1[1].Text != "plain utf8: café 日本語" {
		t.Fatalf("unexpected raw TTY entries: %+v", got1)
	}

	// Fallback inspect Content-Type
	s2, err := dc.StreamLogs(context.Background(), "fallback-tty", LogOptions{Tail: 250})
	if err != nil {
		t.Fatalf("StreamLogs fallback-tty: %v", err)
	}
	defer s2.Close()
	got2 := readAllLogEntries(t, s2)
	if !inspectCalled.Load() {
		t.Error("expected inspect fallback to be called for ambiguous Content-Type")
	}
	if len(got2) != 1 || got2[0].Text != "fallback tty output" || got2[0].Stream != "stdout" {
		t.Fatalf("unexpected fallback TTY entries: %+v", got2)
	}
}

func TestLogStreamTruncatesOversizedLinesSafely(t *testing.T) {
	// Construct a line exceeding 16 KiB with a 3-byte UTF-8 rune ("€") straddling the boundary.
	utf8Line := strings.Repeat("a", maxLogLineBytes-2) + "€" + strings.Repeat("z", 2048) + "\n"
	// Construct a second oversized line with a partial ANSI CSI sequence cut right at 16 KiB.
	ansiLine := strings.Repeat("b", maxLogLineBytes-3) + "\x1b[31mred\x1b[0m\n"
	nextLine := "after huge lines\n"

	var payload bytes.Buffer
	payload.Write(makeDockerFrame(1, utf8Line))
	payload.Write(makeDockerFrame(1, ansiLine))
	payload.Write(makeDockerFrame(1, nextLine))

	stream := NewLogStream(io.NopCloser(&payload), false)
	defer stream.Close()

	entries := readAllLogEntries(t, stream)
	if len(entries) != 3 {
		t.Fatalf("got %d entries, want 3", len(entries))
	}
	if !strings.HasSuffix(entries[0].Text, truncatedSuffix) {
		t.Errorf("expected truncated suffix on entry 0")
	}
	if !utf8.ValidString(entries[0].Text) {
		t.Errorf("truncated UTF-8 line is not valid UTF-8")
	}
	if len(entries[0].Text) > maxLogLineBytes+len(truncatedSuffix) {
		t.Errorf("truncated line too long: %d", len(entries[0].Text))
	}
	if !strings.HasSuffix(entries[1].Text, truncatedSuffix) || strings.Contains(entries[1].Text, "\x1b") {
		t.Errorf("expected clean ANSI-free truncated suffix on entry 1, got tail %q", entries[1].Text[len(entries[1].Text)-20:])
	}
	if entries[2].Text != "after huge lines" {
		t.Errorf("third line = %q, want %q", entries[2].Text, "after huge lines")
	}
}

func TestDockerClientStreamLogsErrorMapping(t *testing.T) {
	idMissing := "3333333333333333333333333333333333333333333333333333333333333333"
	idNoneDriver := "4444444444444444444444444444444444444444444444444444444444444444"

	mux := http.NewServeMux()
	mux.HandleFunc("/v1.44/containers/json", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]dockerContainerJSON{
			{ID: idMissing, Names: []string{"/vanished"}, State: "running"},
			{ID: idNoneDriver, Names: []string{"/no-logs"}, State: "running"},
		})
	})
	mux.HandleFunc("/v1.44/containers/"+idMissing+"/logs", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/v1.44/containers/"+idNoneDriver+"/logs", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotImplemented)
	})

	sock := startMockDockerServer(t, mux)
	dc := NewDockerClient(DockerOptions{
		SocketPath:    sock,
		Hostname:      "nonhex",
		MountInfoPath: filepath.Join(t.TempDir(), "missing"),
	})

	if _, err := dc.StreamLogs(context.Background(), "not-in-list", LogOptions{}); !errors.Is(err, ErrContainerNotFound) {
		t.Errorf("unlisted container err = %v, want ErrContainerNotFound", err)
	}
	if _, err := dc.StreamLogs(context.Background(), "vanished", LogOptions{}); !errors.Is(err, ErrContainerNotFound) {
		t.Errorf("404 container err = %v, want ErrContainerNotFound", err)
	}
	if _, err := dc.StreamLogs(context.Background(), "no-logs", LogOptions{}); !errors.Is(err, ErrLogsUnsupported) {
		t.Errorf("501 container err = %v, want ErrLogsUnsupported", err)
	}
}

func TestDockerClientStreamLogsContextCancellation(t *testing.T) {
	idLive := "5555555555555555555555555555555555555555555555555555555555555555"
	handlerDone := make(chan struct{})

	mux := http.NewServeMux()
	mux.HandleFunc("/v1.44/containers/json", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]dockerContainerJSON{
			{ID: idLive, Names: []string{"/live-app"}, State: "running"},
		})
	})
	mux.HandleFunc("/v1.44/containers/"+idLive+"/logs", func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		w.Header().Set("Content-Type", "application/vnd.docker.multiplexed-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write(makeDockerFrame(1, "first line\n"))
		if flusher != nil {
			flusher.Flush()
		}
		<-r.Context().Done()
	})

	sock := startMockDockerServer(t, mux)
	dc := NewDockerClient(DockerOptions{
		SocketPath:    sock,
		Hostname:      "nonhex",
		MountInfoPath: filepath.Join(t.TempDir(), "missing"),
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream, err := dc.StreamLogs(ctx, "live-app", LogOptions{Tail: 50, Follow: true})
	if err != nil {
		t.Fatalf("StreamLogs: %v", err)
	}
	defer stream.Close()

	entry, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next(): %v", err)
	}
	if entry.Text != "first line" {
		t.Fatalf("first entry = %+v, want 'first line'", entry)
	}

	nextDone := make(chan error, 1)
	go func() {
		_, err := stream.Next()
		nextDone <- err
	}()

	cancel()

	select {
	case err := <-nextDone:
		if err == nil {
			t.Fatal("expected error after context cancel, got nil")
		}
	case <-time.After(time.Second):
		t.Fatal("stream.Next() did not unblock promptly after context cancellation")
	}

	select {
	case <-handlerDone:
	case <-time.After(time.Second):
		t.Fatal("mock Docker handler did not exit promptly after context cancellation")
	}
}
