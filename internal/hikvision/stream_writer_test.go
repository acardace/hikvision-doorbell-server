package hikvision

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// startMockAudioPutServer starts a raw TCP HTTP server that mimics Hikvision's
// PUT /ISAPI/System/TwoWayAudio/channels/{id}/audioData behavior: replies 200 OK
// and then reads raw audio bytes from the same TCP connection until EOF.
func startMockAudioPutServer(t *testing.T, failFirstWithEmpty401 bool, received chan []byte) (string, func()) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}

	var attempts atomic.Int32
	done := make(chan struct{})

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				select {
				case <-done:
					return
				default:
					return
				}
			}

			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				for {
					req, err := http.ReadRequest(br)
					if err != nil {
						return
					}
					req.Body.Close()

					n := attempts.Add(1)
					if failFirstWithEmpty401 && n == 1 {
						// Mimic Hikvision's buggy 401 with empty WWW-Authenticate header
						_, _ = io.WriteString(c, "HTTP/1.1 401 Unauthorized\r\nContent-Length: 0\r\n\r\n")
						continue
					}

					// Reply 200 OK and keep TCP connection open to read raw audio stream
					_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")

					data, _ := io.ReadAll(br)
					select {
					case received <- data:
					default:
					}
					return
				}
			}(conn)
		}
	}()

	cleanup := func() {
		close(done)
		ln.Close()
	}
	return ln.Addr().String(), cleanup
}

func TestAudioStreamWriter_RetriesEmpty401AndDeliversAllBytes(t *testing.T) {
	received := make(chan []byte, 1)
	addr, cleanup := startMockAudioPutServer(t, true, received)
	defer cleanup()

	client := NewClient(addr, "admin", "secret")
	writer := client.NewAudioStreamWriter(&AudioSession{ChannelID: "1", SessionID: "s1"})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := writer.Start(ctx); err != nil {
		t.Fatalf("Start() failed despite empty-401 retry: %v", err)
	}
	defer writer.Close()

	// 1600 bytes = 200ms of 8kHz G.711 audio in 160-byte chunks
	payload := bytes.Repeat([]byte{0x55, 0xAA}, 800)
	for i := 0; i < len(payload); i += 160 {
		if _, err := writer.Write(payload[i : i+160]); err != nil {
			t.Fatalf("Write() failed: %v", err)
		}
	}

	if err := writer.Finish(ctx); err != nil {
		t.Fatalf("Finish() failed: %v", err)
	}

	select {
	case got := <-received:
		if !bytes.Equal(got, payload) {
			t.Fatalf("received %d bytes, want %d bytes", len(got), len(payload))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for mock server to receive audio bytes")
	}
}

func TestAudioStreamWriter_SurfacesStartError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "channel busy", http.StatusForbidden)
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	client := NewClient(host, "admin", "secret")
	writer := client.NewAudioStreamWriter(&AudioSession{ChannelID: "1"})

	err := writer.Start(context.Background())
	if err == nil {
		writer.Close()
		t.Fatal("expected Start() to return error on HTTP 403, got nil")
	}
}

func TestAudioStreamWriter_NoCumulativeDrift(t *testing.T) {
	// Verify Issue #5: pacing against a running absolute deadline prevents
	// per-chunk write overhead from accumulating linearly over time.
	received := make(chan []byte, 1)
	addr, cleanup := startMockAudioPutServer(t, false, received)
	defer cleanup()

	client := NewClient(addr, "admin", "secret")
	writer := client.NewAudioStreamWriter(&AudioSession{ChannelID: "1"})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := writer.Start(ctx); err != nil {
		t.Fatalf("Start() failed: %v", err)
	}
	defer writer.Close()

	// Wrap conn to inject 3ms of artificial write overhead per 20ms chunk.
	// With naive time.Sleep(20ms), 25 chunks would take >= 25 * 23ms = 575ms
	// (+250ms tail = 825ms). With deadline pacing, 25 chunks take ~500ms
	// (+250ms tail = ~750ms).
	origConn := writer.conn
	writer.conn = &slowWriteConn{Conn: origConn, delay: 3 * time.Millisecond}

	start := time.Now()
	chunk := bytes.Repeat([]byte{0x7F}, 160) // 20ms
	const numChunks = 25                     // 500ms total audio
	for i := 0; i < numChunks; i++ {
		if _, err := writer.Write(chunk); err != nil {
			t.Fatalf("Write() failed: %v", err)
		}
	}

	if err := writer.Finish(ctx); err != nil {
		t.Fatalf("Finish() failed: %v", err)
	}
	elapsed := time.Since(start)

	// Expected: 500ms audio + 250ms tail grace = 750ms.
	// Without deadline pacing, 25 * 3ms = 75ms of drift would push this >= 825ms.
	if elapsed < 700*time.Millisecond || elapsed > 810*time.Millisecond {
		t.Fatalf("elapsed = %v, expected ~750ms (500ms audio + 250ms tail without cumulative drift)", elapsed)
	}
}

func TestAudioStreamWriter_RealtimeDropsStaleBacklog(t *testing.T) {
	received := make(chan []byte, 1)
	addr, cleanup := startMockAudioPutServer(t, false, received)
	defer cleanup()

	client := NewClient(addr, "admin", "secret")
	writer := client.NewRealtimeAudioStreamWriter(&AudioSession{ChannelID: "1"}, 3)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := writer.Start(ctx); err != nil {
		t.Fatalf("Start() failed: %v", err)
	}
	defer writer.Close()

	// Enqueue 15 chunks rapidly; realtime mode should drop excess stale chunks
	for i := 0; i < 15; i++ {
		chunk := bytes.Repeat([]byte{byte(i)}, 160)
		if _, err := writer.Write(chunk); err != nil {
			t.Fatalf("Write() failed: %v", err)
		}
	}

	if err := writer.Finish(ctx); err != nil {
		t.Fatalf("Finish() failed: %v", err)
	}

	select {
	case got := <-received:
		if len(got) >= 15*160 {
			t.Fatalf("expected realtime writer to drop stale chunks, but received all %d bytes", len(got))
		}
		// The last byte written should be from the newest chunk (14)
		if got[len(got)-1] != 14 {
			t.Fatalf("expected newest chunk (14) at end of stream, got %d", got[len(got)-1])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for mock server to receive audio bytes")
	}
}

func TestAudioStreamReader_CloseUnblocksBlockedRead(t *testing.T) {
	unblockServer := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// Hang forever without sending body bytes
		select {
		case <-r.Context().Done():
		case <-unblockServer:
		}
	}))
	defer func() {
		close(unblockServer)
		srv.Close()
	}()

	host := strings.TrimPrefix(srv.URL, "http://")
	client := NewClient(host, "admin", "secret")
	reader := client.NewAudioStreamReader(&AudioSession{ChannelID: "1"})
	reader.Start()

	// Give streamLoop time to connect and block inside resp.Body.Read
	time.Sleep(100 * time.Millisecond)

	closed := make(chan struct{})
	go func() {
		reader.Close()
		close(closed)
	}()

	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("AudioStreamReader.Close() hung while resp.Body.Read was blocked")
	}
}

type slowWriteConn struct {
	net.Conn
	delay time.Duration
}

func (s *slowWriteConn) Write(p []byte) (int, error) {
	time.Sleep(s.delay)
	return s.Conn.Write(p)
}
