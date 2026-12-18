package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/acardace/hikvision-doorbell-server/internal/audio"
	"github.com/acardace/hikvision-doorbell-server/internal/hikvision"
	"github.com/acardace/hikvision-doorbell-server/internal/logger"
	"github.com/acardace/hikvision-doorbell-server/internal/session"
	"github.com/acardace/hikvision-doorbell-server/internal/streaming"
	"github.com/pion/webrtc/v4"
)

const iceGatheringTimeout = 15 * time.Second

type WebRTCHandler struct {
	config         *WebRTCConfig
	hikClient      *hikvision.Client
	sessionManager session.SessionManager
	audioStreamer  streaming.AudioStreamer
	abortManager   *AbortManager
	peerConnection *webrtc.PeerConnection
	activeSession  *session.AudioSession
	activeOp       *Operation // Track active WebRTC operation
	mu             sync.Mutex
	cancelFunc     context.CancelFunc // Cancel function for goroutines
}

func NewWebRTCHandler(hikClient *hikvision.Client, sessionManager session.SessionManager, abortManager *AbortManager) *WebRTCHandler {
	config := NewWebRTCConfig()
	config.LoadFromEnv()

	return &WebRTCHandler{
		config:         config,
		hikClient:      hikClient,
		sessionManager: sessionManager,
		abortManager:   abortManager,
	}
}

// HandleOffer handles WebRTC SDP offer from client
func (h *WebRTCHandler) HandleOffer(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()

	// Create context for managing goroutines lifecycle
	// Use Background() instead of r.Context() so streaming continues after HTTP handler returns
	ctx, cancel := context.WithCancel(context.Background())

	// Abort callback cancels ctx and closes the peer connection asynchronously so
	// blocked track.ReadRTP() calls unblock and cleanup completes without deadlocking.
	abortCancel := func() {
		cancel()
		go h.Close()
	}

	// Atomically check for active WebRTC session and register FIRST
	// This ensures AbortPlayFileOperations won't affect this WebRTC session
	op, ok := h.abortManager.TryRegisterWebRTC(abortCancel)
	if !ok {
		cancel()
		logger.Log.Warn("rejected WebRTC offer: session already active", slog.String("component", "webrtc"))
		http.Error(w, "WebRTC session already active", http.StatusConflict)
		return
	}

	h.cancelFunc = cancel
	h.activeOp = op

	// Ensure any error return path cleans up the registered operation and resources
	succeeded := false
	defer func() {
		if !succeeded {
			h.cleanupLocked()
		}
	}()

	// Abort any ongoing play-file operations to free up the channel
	// WebRTC connections take precedence
	logger.Log.Info("aborting any active play-file operations", slog.String("component", "webrtc"))
	h.abortManager.AbortPlayFileOperations(ctx)

	// Parse SDP offer
	var offer webrtc.SessionDescription
	if err := json.NewDecoder(r.Body).Decode(&offer); err != nil {
		logger.Log.Error("failed to decode SDP offer",
			slog.String("component", "webrtc"),
			slog.String("error", err.Error()))
		http.Error(w, "Invalid offer", http.StatusBadRequest)
		return
	}

	logger.Log.Info("received SDP offer",
		slog.String("component", "webrtc"),
		slog.String("type", offer.Type.String()))

	// Create peer connection using configuration
	peerConnection, err := h.config.CreatePeerConnection()
	if err != nil {
		http.Error(w, "Failed to create peer connection", http.StatusInternalServerError)
		return
	}

	h.peerConnection = peerConnection

	// Create outgoing audio track for sending audio from doorbell to client
	audioTrack, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: audio.CodecMimeType},
		"audio",
		"doorbell-audio",
	)
	if err != nil {
		logger.Log.Error("failed to create audio track",
			slog.String("component", "webrtc"),
			slog.String("error", err.Error()))
		http.Error(w, "Failed to create audio track", http.StatusInternalServerError)
		return
	}

	// Add track to peer connection
	_, err = peerConnection.AddTrack(audioTrack)
	if err != nil {
		logger.Log.Error("failed to add track to peer connection",
			slog.String("component", "webrtc"),
			slog.String("error", err.Error()))
		http.Error(w, "Failed to add track", http.StatusInternalServerError)
		return
	}

	// Handle incoming audio track (from browser/client to device)
	peerConnection.OnTrack(func(track *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
		logger.Log.Info("received remote track",
			slog.String("component", "webrtc"),
			slog.String("kind", track.Kind().String()),
			slog.String("codec", track.Codec().MimeType))

		h.mu.Lock()
		if ctx.Err() != nil {
			h.mu.Unlock()
			return
		}

		var streamer streaming.AudioStreamer
		if h.activeSession == nil {
			logger.Log.Info("acquiring audio session", slog.String("component", "webrtc"))

			sess, err := h.sessionManager.AcquireChannel(ctx)
			if err != nil {
				h.mu.Unlock()
				logger.Log.Error("failed to acquire audio session",
					slog.String("component", "webrtc"),
					slog.String("error", err.Error()))
				h.cleanup()
				return
			}
			h.activeSession = sess

			streamer = streaming.NewHikvisionAudioStreamer(h.hikClient)
			if err := streamer.Start(ctx, sess); err != nil {
				h.mu.Unlock()
				logger.Log.Error("failed to start audio streaming",
					slog.String("component", "webrtc"),
					slog.String("error", err.Error()))
				h.cleanup()
				return
			}
			h.audioStreamer = streamer

			// Start goroutine to stream device audio to client
			go func(s streaming.AudioStreamer) {
				if err := s.StreamDeviceToClient(ctx, audioTrack); err != nil {
					logger.Log.Error("device-to-client streaming error",
						slog.String("component", "webrtc"),
						slog.String("error", err.Error()))
				}
			}(streamer)
		} else {
			streamer = h.audioStreamer
		}
		h.mu.Unlock()

		if streamer == nil {
			return
		}

		// Start goroutine to stream client audio to device
		go func(s streaming.AudioStreamer) {
			defer func() {
				logger.Log.Info("track ended, cleaning up session", slog.String("component", "webrtc"))
				h.cleanup()
			}()

			if err := s.StreamClientToDevice(ctx, track); err != nil {
				logger.Log.Error("client-to-device streaming error",
					slog.String("component", "webrtc"),
					slog.String("error", err.Error()))
			}
		}(streamer)
	})

	// Handle connection state changes
	peerConnection.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		logger.Log.Info("connection state changed",
			slog.String("component", "webrtc"),
			slog.String("state", state.String()))

		if state == webrtc.PeerConnectionStateFailed ||
			state == webrtc.PeerConnectionStateClosed ||
			state == webrtc.PeerConnectionStateDisconnected {
			// Run asynchronously to avoid re-entering h.mu if Close() triggered this callback synchronously
			go h.cleanup()
		}
	})

	// Set remote description (client's offer)
	err = peerConnection.SetRemoteDescription(offer)
	if err != nil {
		logger.Log.Error("failed to set remote description",
			slog.String("component", "webrtc"),
			slog.String("error", err.Error()))
		http.Error(w, "Failed to set remote description", http.StatusInternalServerError)
		return
	}

	// Log ICE candidates for debugging
	peerConnection.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		if candidate != nil {
			logger.Log.Debug("generated ICE candidate",
				slog.String("component", "webrtc"),
				slog.String("type", candidate.Typ.String()),
				slog.String("protocol", candidate.Protocol.String()),
				slog.String("address", candidate.Address),
				slog.Int("port", int(candidate.Port)))
		}
	})

	// Prepare promise for ICE gathering completion before SetLocalDescription
	gatherComplete := webrtc.GatheringCompletePromise(peerConnection)

	// Create answer
	answer, err := peerConnection.CreateAnswer(nil)
	if err != nil {
		logger.Log.Error("failed to create SDP answer",
			slog.String("component", "webrtc"),
			slog.String("error", err.Error()))
		http.Error(w, "Failed to create answer", http.StatusInternalServerError)
		return
	}

	// Set local description (this triggers ICE gathering)
	err = peerConnection.SetLocalDescription(answer)
	if err != nil {
		logger.Log.Error("failed to set local description",
			slog.String("component", "webrtc"),
			slog.String("error", err.Error()))
		http.Error(w, "Failed to set local description", http.StatusInternalServerError)
		return
	}

	// Wait for ICE gathering to complete (bounded by request cancellation and timeout)
	logger.Log.Info("waiting for ICE gathering to complete", slog.String("component", "webrtc"))
	select {
	case <-gatherComplete:
	case <-r.Context().Done():
		logger.Log.Warn("client disconnected during ICE gathering", slog.String("component", "webrtc"))
		http.Error(w, "Client disconnected", http.StatusRequestTimeout)
		return
	case <-time.After(iceGatheringTimeout):
		logger.Log.Error("timed out waiting for ICE gathering", slog.String("component", "webrtc"))
		http.Error(w, "ICE gathering timed out", http.StatusGatewayTimeout)
		return
	}

	succeeded = true

	// Send answer back to client (now with all ICE candidates)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(peerConnection.LocalDescription())

	logger.Log.Info("SDP answer sent successfully", slog.String("component", "webrtc"))
}

// cleanup acquires h.mu and cleans up the active WebRTC session
func (h *WebRTCHandler) cleanup() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cleanupLocked()
}

// cleanupLocked closes the session and cleans up resources. Caller must hold h.mu.
func (h *WebRTCHandler) cleanupLocked() {
	// Cancel all goroutines first
	if h.cancelFunc != nil {
		h.cancelFunc()
		h.cancelFunc = nil
	}

	// Close peer connection before stopping streamer so track.ReadRTP() unblocks
	if h.peerConnection != nil {
		h.peerConnection.Close()
		h.peerConnection = nil
	}

	// Stop audio streaming
	if h.audioStreamer != nil {
		h.audioStreamer.Stop()
		h.audioStreamer = nil
	}

	// Release audio session
	if h.activeSession != nil {
		ctx := context.Background()
		if err := h.sessionManager.ReleaseChannel(ctx, h.activeSession.ChannelID); err != nil {
			logger.Log.Error("failed to release audio session",
				slog.String("component", "webrtc"),
				slog.String("channel_id", h.activeSession.ChannelID),
				slog.String("error", err.Error()))
		}
		h.activeSession = nil
	}

	// Unregister from abort manager (last step after all cleanup)
	if h.activeOp != nil {
		op := h.activeOp
		h.activeOp = nil
		h.abortManager.Unregister(op)
		op.MarkCleanupDone() // Signal cleanup completion
	}
}

// Close closes all WebRTC resources
func (h *WebRTCHandler) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cleanupLocked()
}
