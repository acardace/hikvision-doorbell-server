package hikvision

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/acardace/hikvision-doorbell-server/internal/audio"
	"github.com/icholy/digest"
)

const (
	// DefaultRealtimeMaxQueuedChunks bounds the standing backlog in dataChan
	// for real-time voice (WebRTC). With 20ms G.711 chunks (160 bytes) this
	// caps queue-induced latency at ~60-80ms.
	DefaultRealtimeMaxQueuedChunks = 3

	// playbackTailGrace gives the doorbell speaker's internal buffer time to
	// finish playing the final audio frames before closing the channel.
	playbackTailGrace = 250 * time.Millisecond
)

// AudioStreamWriter continuously sends audio data to the device
type AudioStreamWriter struct {
	client          *Client
	session         *AudioSession
	url             string
	maxQueuedChunks int // 0 = no dropping (file playback); >0 = drop oldest excess (realtime voice)

	ctx        context.Context
	cancel     context.CancelFunc
	stopChan   chan struct{}
	dataChan   chan []byte
	doneChan   chan struct{}
	finishOnce sync.Once
	closeOnce  sync.Once
	wg         sync.WaitGroup

	errMu   sync.Mutex
	sendErr error

	conn          net.Conn
	httpResp      *http.Response
	baseTransport *http.Transport
}

// NewAudioStreamWriter creates a new continuous audio stream writer for reliable
// (lossless, backpressured) audio playback such as play-file.
func (c *Client) NewAudioStreamWriter(session *AudioSession) *AudioStreamWriter {
	return c.newAudioStreamWriter(session, 0)
}

// NewRealtimeAudioStreamWriter creates a new continuous audio stream writer for
// low-latency real-time audio (e.g. WebRTC) that drops stale queued chunks when
// the backlog exceeds maxQueuedChunks.
func (c *Client) NewRealtimeAudioStreamWriter(session *AudioSession, maxQueuedChunks int) *AudioStreamWriter {
	if maxQueuedChunks <= 0 {
		maxQueuedChunks = DefaultRealtimeMaxQueuedChunks
	}
	return c.newAudioStreamWriter(session, maxQueuedChunks)
}

func (c *Client) newAudioStreamWriter(session *AudioSession, maxQueuedChunks int) *AudioStreamWriter {
	url := fmt.Sprintf("http://%s/ISAPI/System/TwoWayAudio/channels/%s/audioData", c.host, session.ChannelID)

	ctx, cancel := context.WithCancel(context.Background())

	return &AudioStreamWriter{
		client:          c,
		session:         session,
		url:             url,
		maxQueuedChunks: maxQueuedChunks,
		ctx:             ctx,
		cancel:          cancel,
		stopChan:        make(chan struct{}),
		dataChan:        make(chan []byte, 100),
		doneChan:        make(chan struct{}),
	}
}

// Start establishes the PUT audio stream connection to the Hikvision device
// synchronously and starts the background send loop. Returns an error if the
// connection or authentication fails.
func (w *AudioStreamWriter) Start(ctx context.Context) error {
	log.Printf("[Hikvision] AudioStreamWriter: Starting stream for channel %s", w.session.ChannelID)

	var connMu sync.Mutex
	var conn net.Conn

	baseTransport := &http.Transport{
		DialContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
			c, err := (&net.Dialer{
				Timeout: defaultDialTimeout,
			}).DialContext(dctx, network, addr)
			if err != nil {
				return nil, err
			}
			connMu.Lock()
			conn = c
			connMu.Unlock()
			return c, nil
		},
		ResponseHeaderTimeout: defaultResponseHeaderTimeout,
	}

	// Wrap digest auth in retryRoundTripper so Hikvision's buggy 401 responses
	// with empty WWW-Authenticate headers are retried just like control requests.
	client := &http.Client{
		Transport: &retryRoundTripper{
			transport: &digest.Transport{
				Username:  w.client.username,
				Password:  w.client.password,
				Transport: baseTransport,
			},
		},
	}

	// Bind request to w.ctx (NOT ctx) so the underlying TCP connection remains
	// open after Start returns. Watch ctx only during the Start handshake.
	req, err := http.NewRequestWithContext(w.ctx, "PUT", w.url, nil)
	if err != nil {
		baseTransport.CloseIdleConnections()
		w.cancel()
		return fmt.Errorf("failed to create audio stream request: %w", err)
	}

	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Length", "0")

	startDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			w.cancel()
		case <-startDone:
		}
	}()

	resp, err := client.Do(req)
	close(startDone)

	if err != nil {
		baseTransport.CloseIdleConnections()
		w.cancel()
		log.Printf("[Hikvision] AudioStreamWriter: PUT request failed: %v", err)
		return fmt.Errorf("failed to establish audio stream: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		baseTransport.CloseIdleConnections()
		w.cancel()
		log.Printf("[Hikvision] AudioStreamWriter: Error status %d, body: %s", resp.StatusCode, string(body))
		return fmt.Errorf("audio stream rejected with status %d: %s", resp.StatusCode, string(body))
	}

	connMu.Lock()
	establishedConn := conn
	connMu.Unlock()

	if establishedConn == nil {
		resp.Body.Close()
		baseTransport.CloseIdleConnections()
		w.cancel()
		return fmt.Errorf("audio stream connection not established")
	}

	w.conn = establishedConn
	w.httpResp = resp
	w.baseTransport = baseTransport

	log.Printf("[Hikvision] AudioStreamWriter: Connection established (status %d), ready to send audio", resp.StatusCode)

	w.wg.Add(1)
	go w.sendLoop()
	return nil
}

func (w *AudioStreamWriter) setErr(err error) {
	if err == nil {
		return
	}
	w.errMu.Lock()
	if w.sendErr == nil {
		w.sendErr = err
	}
	w.errMu.Unlock()
}

// Err returns the first error encountered by the send loop, if any.
func (w *AudioStreamWriter) Err() error {
	w.errMu.Lock()
	defer w.errMu.Unlock()
	return w.sendErr
}

// sendLoop continuously sends audio data via the established connection,
// pacing against a running absolute deadline to avoid cumulative drift.
func (w *AudioStreamWriter) sendLoop() {
	defer w.wg.Done()
	defer close(w.doneChan)
	defer func() {
		if w.httpResp != nil && w.httpResp.Body != nil {
			w.httpResp.Body.Close()
		}
		if w.conn != nil {
			w.conn.Close()
		}
		if w.baseTransport != nil {
			w.baseTransport.CloseIdleConnections()
		}
		w.cancel()
	}()

	chunkCount := 0
	droppedCount := 0
	var deadline time.Time
	var timer *time.Timer

	defer func() {
		if timer != nil {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
	}()

	sleepUntil := func(d time.Duration) bool {
		if d <= 0 {
			return true
		}
		if timer == nil {
			timer = time.NewTimer(d)
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(d)
		}
		select {
		case <-timer.C:
			return true
		case <-w.stopChan:
			return false
		}
	}

	for {
		select {
		case <-w.stopChan:
			log.Printf("[Hikvision] AudioStreamWriter: Stopped after %d chunks", chunkCount)
			return

		case data, ok := <-w.dataChan:
			if !ok {
				// Input finished cleanly; wait a short grace period for the
				// doorbell speaker buffer to finish playing before closing.
				if chunkCount > 0 {
					sleepUntil(playbackTailGrace)
				}
				log.Printf("[Hikvision] AudioStreamWriter: Finished sending %d chunks", chunkCount)
				return
			}

			if len(data) == 0 {
				continue
			}

			// Real-time voice latency guard: drop oldest excess queued chunks so
			// startup or stall backlogs don't persist as standing latency.
			if w.maxQueuedChunks > 0 {
				for len(w.dataChan) > w.maxQueuedChunks {
					newer, more := <-w.dataChan
					if !more {
						break
					}
					data = newer
					droppedCount++
				}
			}

			if chunkCount == 0 {
				deadline = time.Now()
			}

			chunkCount++
			if _, err := w.conn.Write(data); err != nil {
				log.Printf("[Hikvision] AudioStreamWriter: Failed to write data: %v", err)
				w.setErr(err)
				return
			}

			// Pace against a running absolute deadline so syscall/timer
			// overshoot does not accumulate as growing delay.
			chunkDuration := time.Duration(len(data)) * time.Second / audio.SampleRate
			deadline = deadline.Add(chunkDuration)

			// If we fell far behind (e.g. stall or GC pause), resync instead
			// of bursting to catch up.
			if time.Until(deadline) < -200*time.Millisecond {
				deadline = time.Now()
			}

			if d := time.Until(deadline); d > 0 {
				if !sleepUntil(d) {
					log.Printf("[Hikvision] AudioStreamWriter: Stopped during pacing after %d chunks", chunkCount)
					return
				}
			}

			if chunkCount%100 == 0 {
				if droppedCount > 0 {
					log.Printf("[Hikvision] AudioStreamWriter: Sent %d chunks so far (dropped %d to keep latency low)", chunkCount, droppedCount)
				} else {
					log.Printf("[Hikvision] AudioStreamWriter: Sent %d chunks so far", chunkCount)
				}
			}
		}
	}
}

// Write implements io.Writer interface
func (w *AudioStreamWriter) Write(p []byte) (n int, err error) {
	if err := w.Err(); err != nil {
		return 0, err
	}

	data := make([]byte, len(p))
	copy(data, p)

	select {
	case w.dataChan <- data:
		return len(p), nil
	case <-w.stopChan:
		return 0, io.ErrClosedPipe
	case <-w.doneChan:
		if err := w.Err(); err != nil {
			return 0, err
		}
		return 0, io.ErrClosedPipe
	}
}

// Finish signals that no more audio will be written and waits until all queued
// chunks have been transmitted and paced, or until ctx is cancelled.
func (w *AudioStreamWriter) Finish(ctx context.Context) error {
	w.finishOnce.Do(func() {
		close(w.dataChan)
	})

	select {
	case <-w.doneChan:
		return w.Err()
	case <-ctx.Done():
		w.Close()
		return ctx.Err()
	}
}

// Close immediately stops the audio stream writer and waits for cleanup to complete.
func (w *AudioStreamWriter) Close() error {
	w.closeOnce.Do(func() {
		close(w.stopChan)
		w.cancel()
		w.wg.Wait()
		log.Printf("[Hikvision] AudioStreamWriter: Cleanup complete for channel %s", w.session.ChannelID)
	})
	return nil
}
