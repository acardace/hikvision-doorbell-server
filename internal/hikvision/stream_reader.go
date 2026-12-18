package hikvision

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
)

// AudioStreamReader continuously reads audio data from the device
type AudioStreamReader struct {
	client      *Client
	session     *AudioSession
	url         string
	ctx         context.Context
	cancel      context.CancelFunc
	stopChan    chan struct{}
	dataChan    chan []byte
	errChan     chan error
	closeOnce   sync.Once
	buffer      []byte // Buffer for partial reads
	bufferMutex sync.Mutex
	wg          sync.WaitGroup // Wait for streamLoop to complete
}

// NewAudioStreamReader creates a new continuous audio stream reader
func (c *Client) NewAudioStreamReader(session *AudioSession) *AudioStreamReader {
	url := fmt.Sprintf("http://%s/ISAPI/System/TwoWayAudio/channels/%s/audioData", c.host, session.ChannelID)
	if session.SessionID != "" {
		url += "?sessionId=" + session.SessionID
	}

	ctx, cancel := context.WithCancel(context.Background())

	return &AudioStreamReader{
		client:   c,
		session:  session,
		url:      url,
		ctx:      ctx,
		cancel:   cancel,
		stopChan: make(chan struct{}),
		dataChan: make(chan []byte, 128),
		errChan:  make(chan error, 1),
	}
}

// Start begins the continuous streaming
func (a *AudioStreamReader) Start() {
	log.Printf("[Hikvision] AudioStreamReader: Starting stream for channel %s", a.session.ChannelID)
	a.wg.Add(1)
	go a.streamLoop()
}

// streamLoop continuously reads audio data from a single persistent connection
func (a *AudioStreamReader) streamLoop() {
	defer a.wg.Done()

	// Make a single GET request that stays open (bound to a.ctx so Close() unblocks Read immediately)
	req, err := http.NewRequestWithContext(a.ctx, "GET", a.url, nil)
	if err != nil {
		log.Printf("[Hikvision] AudioStreamReader: Failed to create request: %v", err)
		a.sendErr(err)
		return
	}

	// Set headers like go2rtc does
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Length", "0")

	resp, err := a.client.streamClient.Do(req)
	if err != nil {
		if a.ctx.Err() != nil {
			log.Printf("[Hikvision] AudioStreamReader: Stopped while connecting")
			return
		}
		log.Printf("[Hikvision] AudioStreamReader: Request failed: %v", err)
		a.sendErr(err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		log.Printf("[Hikvision] AudioStreamReader: Error status %d, body: %s", resp.StatusCode, string(body))
		a.sendErr(fmt.Errorf("failed to get audio data: status %d, body: %s", resp.StatusCode, string(body)))
		return
	}

	log.Printf("[Hikvision] AudioStreamReader: Connected, streaming audio data...")

	// Continuously read from the persistent connection
	buffer := make([]byte, 8192)
	chunkCount := 0

	for {
		select {
		case <-a.stopChan:
			log.Printf("[Hikvision] AudioStreamReader: Stopped after %d chunks", chunkCount)
			return
		default:
			n, err := resp.Body.Read(buffer)
			if n > 0 {
				chunkCount++
				// Make a copy of the data to send to channel
				data := make([]byte, n)
				copy(data, buffer[:n])

				select {
				case a.dataChan <- data:
					if chunkCount%100 == 0 {
						log.Printf("[Hikvision] AudioStreamReader: Read %d chunks so far", chunkCount)
					}
				case <-a.stopChan:
					log.Printf("[Hikvision] AudioStreamReader: Stopped while sending chunk %d", chunkCount)
					return
				}
			}

			if err != nil {
				if a.ctx.Err() != nil {
					log.Printf("[Hikvision] AudioStreamReader: Stopped after %d chunks", chunkCount)
				} else if err == io.EOF {
					log.Printf("[Hikvision] AudioStreamReader: Stream ended (EOF) after %d chunks", chunkCount)
				} else {
					log.Printf("[Hikvision] AudioStreamReader: Read error after %d chunks: %v", chunkCount, err)
					a.sendErr(err)
				}
				return
			}
		}
	}
}

func (a *AudioStreamReader) sendErr(err error) {
	select {
	case a.errChan <- err:
	default:
	}
}

// Read implements io.Reader interface with buffering for io.ReadFull support
func (a *AudioStreamReader) Read(p []byte) (int, error) {
	a.bufferMutex.Lock()
	defer a.bufferMutex.Unlock()

	// First, use any buffered data
	if len(a.buffer) > 0 {
		n := copy(p, a.buffer)
		a.buffer = a.buffer[n:]
		return n, nil
	}

	// No buffered data, get new data from channel
	select {
	case data := <-a.dataChan:
		n := copy(p, data)
		// If data is larger than p, buffer the remainder
		if n < len(data) {
			a.buffer = data[n:]
		}
		return n, nil
	case err := <-a.errChan:
		return 0, err
	case <-a.stopChan:
		return 0, io.EOF
	}
}

// Close stops the audio stream and waits for cleanup to complete
func (a *AudioStreamReader) Close() error {
	a.closeOnce.Do(func() {
		a.cancel()
		close(a.stopChan)
		a.wg.Wait() // Wait for streamLoop to complete cleanup
		log.Printf("[Hikvision] AudioStreamReader: Cleanup complete for channel %s", a.session.ChannelID)
	})
	return nil
}
