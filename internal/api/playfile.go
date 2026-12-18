package api

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"

	"github.com/acardace/hikvision-doorbell-server/internal/audio"
	"github.com/acardace/hikvision-doorbell-server/internal/hikvision"
	"github.com/acardace/hikvision-doorbell-server/internal/session"
)

// HandlePlayFile handles uploading and playing an audio file
// This automatically manages the session lifecycle
func HandlePlayFile(hikClient *hikvision.Client, sessionManager session.SessionManager, abortManager *AbortManager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Create a cancellable context for this operation
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()

		// Atomically check for active operations and register this play-file op
		op, ok := abortManager.TryRegisterPlayFile(cancel)
		if !ok {
			log.Println("[PlayFile] Rejected: another session is active")
			http.Error(w, "Cannot play file while another session is active", http.StatusConflict)
			return
		}
		defer func() {
			abortManager.Unregister(op)
			op.MarkCleanupDone() // Signal cleanup completion
		}()

		log.Println("[PlayFile] Received request to play audio file")

		// Read uploaded file
		err := r.ParseMultipartForm(10 << 20) // 10 MB max
		if err != nil {
			log.Printf("[PlayFile] Failed to parse multipart form: %v", err)
			http.Error(w, "Failed to parse form", http.StatusBadRequest)
			return
		}
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}

		file, _, err := r.FormFile("audio")
		if err != nil {
			log.Printf("[PlayFile] Failed to get file from form: %v", err)
			http.Error(w, "No audio file provided", http.StatusBadRequest)
			return
		}
		defer file.Close()

		// Read file contents
		audioData, err := io.ReadAll(file)
		if err != nil {
			log.Printf("[PlayFile] Failed to read file: %v", err)
			http.Error(w, "Failed to read file", http.StatusInternalServerError)
			return
		}
		if len(audioData) == 0 {
			log.Println("[PlayFile] Rejected: empty audio file")
			http.Error(w, "Audio file is empty", http.StatusBadRequest)
			return
		}

		log.Printf("[PlayFile] Read %d bytes of audio data", len(audioData))

		sess, err := sessionManager.AcquireChannel(ctx)
		if err != nil {
			log.Printf("[PlayFile] Failed to open audio channel: %v", err)
			http.Error(w, fmt.Sprintf("Failed to open audio channel: %v", err), http.StatusInternalServerError)
			return
		}

		// Ensure we close the channel when done
		defer func() {
			log.Println("[PlayFile] Closing audio channel...")
			// Use Background context for cleanup to ensure it completes even if operation was cancelled
			sessionManager.ReleaseChannel(context.Background(), sess.ChannelID)
		}()

		// Create and connect audio writer synchronously before sending audio
		hikvisionSession := hikvision.AudioSession{
			ChannelID: sess.ChannelID,
			SessionID: sess.SessionID,
		}

		writer := hikClient.NewAudioStreamWriter(&hikvisionSession)
		if err := writer.Start(ctx); err != nil {
			log.Printf("[PlayFile] Failed to start audio stream: %v", err)
			http.Error(w, fmt.Sprintf("Failed to start audio stream: %v", err), http.StatusInternalServerError)
			return
		}
		defer writer.Close()

		// Send audio data in 20ms G.711 frames (160 bytes)
		chunkSize := audio.SampleSize
		totalChunks := (len(audioData) + chunkSize - 1) / chunkSize
		log.Printf("[PlayFile] Sending %d chunks (%d bytes)...", totalChunks, len(audioData))

		for i := 0; i < len(audioData); i += chunkSize {
			select {
			case <-ctx.Done():
				http.Error(w, "Operation interrupted", http.StatusServiceUnavailable)
				return
			default:
				end := i + chunkSize
				if end > len(audioData) {
					end = len(audioData)
				}

				chunk := audioData[i:end]
				if _, err := writer.Write(chunk); err != nil {
					log.Printf("[PlayFile] Failed to write chunk: %v", err)
					http.Error(w, "Failed to send audio", http.StatusInternalServerError)
					return
				}
			}
		}

		log.Println("[PlayFile] All chunks queued, waiting for playback to complete...")

		// Wait until every queued chunk has been transmitted and paced through
		// playback (plus tail grace), surfacing any write/network errors.
		if err := writer.Finish(ctx); err != nil {
			if ctx.Err() != nil {
				log.Printf("[PlayFile] Playback interrupted: %v", err)
				http.Error(w, "Operation interrupted", http.StatusServiceUnavailable)
				return
			}
			log.Printf("[PlayFile] Playback failed: %v", err)
			http.Error(w, fmt.Sprintf("Failed to play audio: %v", err), http.StatusInternalServerError)
			return
		}

		log.Println("[PlayFile] Playback complete")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Audio played successfully"))
	}
}
