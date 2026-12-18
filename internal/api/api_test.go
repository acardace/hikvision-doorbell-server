package api

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acardace/hikvision-doorbell-server/internal/hikvision"
)

type mockHikvisionDevice struct {
	addr         string
	ln           net.Listener
	putDelay     time.Duration
	failAudioPut atomic.Bool
	closeCount   atomic.Int32
	received     chan []byte
}

func startMockHikvisionDevice(t *testing.T, putDelay time.Duration) *mockHikvisionDevice {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}

	dev := &mockHikvisionDevice{
		addr:     ln.Addr().String(),
		ln:       ln,
		putDelay: putDelay,
		received: make(chan []byte, 4),
	}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go dev.handleConn(conn)
		}
	}()

	return dev
}

func (d *mockHikvisionDevice) Close() {
	d.ln.Close()
}

func (d *mockHikvisionDevice) handleConn(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)

	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		req.Body.Close()

		switch {
		case req.Method == "GET" && req.URL.Path == "/ISAPI/System/TwoWayAudio/channels":
			body := `<TwoWayAudioChannelList><TwoWayAudioChannel><id>1</id><enabled>false</enabled><audioCompressionType>G.711ulaw</audioCompressionType></TwoWayAudioChannel></TwoWayAudioChannelList>`
			writeHTTPResponse(c, "200 OK", body)

		case req.Method == "PUT" && req.URL.Path == "/ISAPI/System/TwoWayAudio/channels/1/open":
			body := `<TwoWayAudioSession><sessionId>sess-1</sessionId></TwoWayAudioSession>`
			writeHTTPResponse(c, "200 OK", body)

		case req.Method == "PUT" && req.URL.Path == "/ISAPI/System/TwoWayAudio/channels/1/close":
			d.closeCount.Add(1)
			writeHTTPResponse(c, "200 OK", `<ResponseStatus><statusCode>1</statusCode></ResponseStatus>`)

		case req.Method == "PUT" && req.URL.Path == "/ISAPI/System/TwoWayAudio/channels/1/audioData":
			if d.putDelay > 0 {
				time.Sleep(d.putDelay)
			}
			if d.failAudioPut.Load() {
				writeHTTPResponse(c, "500 Internal Server Error", "device busy")
				return
			}
			_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")
			data, _ := io.ReadAll(br)
			d.received <- data
			return

		default:
			writeHTTPResponse(c, "404 Not Found", "not found")
		}
	}
}

func writeHTTPResponse(w io.Writer, status, body string) {
	_, _ = io.WriteString(w, "HTTP/1.1 "+status+"\r\nContent-Length: "+itoa(len(body))+"\r\n\r\n"+body)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func makePlayFileRequest(t *testing.T, audioBytes []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("audio", "chime.ulaw")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := part.Write(audioBytes); err != nil {
		t.Fatalf("part.Write: %v", err)
	}
	mw.Close()

	req := httptest.NewRequest("POST", "/api/audio/play-file", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func TestHandlePlayFile_WaitsForConnectAndDeliversEntireChime(t *testing.T) {
	// Simulate a slow doorbell (250ms to accept PUT /audioData) playing a short 200ms chime.
	// Previously, time.After(200ms) fired before connect completed and cut off 100% of the chime!
	dev := startMockHikvisionDevice(t, 250*time.Millisecond)
	defer dev.Close()

	client := hikvision.NewClient(dev.addr, "admin", "secret")
	h := NewHandler(client)
	router := h.SetupRoutes()

	chime := bytes.Repeat([]byte{0x12, 0x34, 0x56, 0x78}, 400) // 1600 bytes = 200ms
	req := makePlayFileRequest(t, chime)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rr.Code, rr.Body.String())
	}

	select {
	case got := <-dev.received:
		if !bytes.Equal(got, chime) {
			t.Fatalf("doorbell received %d bytes, want all %d bytes", len(got), len(chime))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("doorbell never received audio bytes")
	}

	if dev.closeCount.Load() != 1 {
		t.Fatalf("expected channel to be closed once, got %d", dev.closeCount.Load())
	}
}

func TestHandlePlayFile_SurfacesAudioStreamFailureInsteadOf200(t *testing.T) {
	dev := startMockHikvisionDevice(t, 0)
	defer dev.Close()
	dev.failAudioPut.Store(true)

	client := hikvision.NewClient(dev.addr, "admin", "secret")
	h := NewHandler(client)
	router := h.SetupRoutes()

	chime := bytes.Repeat([]byte{0xAB}, 800) // 100ms
	req := makePlayFileRequest(t, chime)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 when PUT /audioData fails; body = %s", rr.Code, rr.Body.String())
	}

	// Channel must still be released on failure
	if dev.closeCount.Load() != 1 {
		t.Fatalf("expected channel to be released on error, closeCount = %d", dev.closeCount.Load())
	}
}

func TestWebRTCHandler_FailedOfferDoesNotBlockPlayFile(t *testing.T) {
	dev := startMockHikvisionDevice(t, 0)
	defer dev.Close()

	client := hikvision.NewClient(dev.addr, "admin", "secret")
	h := NewHandler(client)
	router := h.SetupRoutes()

	// Send an invalid SDP offer (bad JSON)
	offerReq := httptest.NewRequest("POST", "/api/webrtc/offer", strings.NewReader("{not-valid-json"))
	offerRR := httptest.NewRecorder()
	router.ServeHTTP(offerRR, offerReq)

	if offerRR.Code != http.StatusBadRequest {
		t.Fatalf("offer status = %d, want 400", offerRR.Code)
	}

	if h.abortManager.HasActiveOperation() {
		t.Fatal("failed WebRTC offer leaked active operation in AbortManager")
	}

	// Subsequent play-file must succeed (not 409 Conflict)
	chime := bytes.Repeat([]byte{0x42}, 320) // 40ms
	playReq := makePlayFileRequest(t, chime)
	playRR := httptest.NewRecorder()
	router.ServeHTTP(playRR, playReq)

	if playRR.Code != http.StatusOK {
		t.Fatalf("play-file after failed offer status = %d, want 200; body = %s", playRR.Code, playRR.Body.String())
	}
}

func TestAbortManager_AtomicTryRegisterPlayFile(t *testing.T) {
	am := NewAbortManager(nil)

	const goroutines = 16
	var wg sync.WaitGroup
	var wins atomic.Int32
	start := make(chan struct{})

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, cancel := context.WithCancel(context.Background())
			defer cancel()
			if op, ok := am.TryRegisterPlayFile(cancel); ok {
				wins.Add(1)
				defer func() {
					am.Unregister(op)
					op.MarkCleanupDone()
				}()
				time.Sleep(20 * time.Millisecond)
			}
		}()
	}

	close(start)
	wg.Wait()

	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 concurrent play-file registration to succeed, got %d", wins.Load())
	}
}

func TestOperation_DoubleMarkCleanupDoneDoesNotPanic(t *testing.T) {
	am := NewAbortManager(nil)
	_, cancel := context.WithCancel(context.Background())
	defer cancel()

	op := am.Register(OperationTypeWebRTC, cancel)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			op.MarkCleanupDone()
		}()
	}
	wg.Wait()
	op.Cleanup.Wait()
}
