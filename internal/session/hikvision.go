package session

import (
	"context"
	"log/slog"
	"time"

	"github.com/acardace/hikvision-doorbell-server/internal/hikvision"
	"github.com/acardace/hikvision-doorbell-server/internal/logger"
)

// HikvisionSessionManager implements SessionManager for Hikvision devices
type HikvisionSessionManager struct {
	client *hikvision.Client
}

// NewHikvisionSessionManager creates a new Hikvision session manager
func NewHikvisionSessionManager(client *hikvision.Client) *HikvisionSessionManager {
	return &HikvisionSessionManager{
		client: client,
	}
}

// AcquireChannel finds and opens an available audio channel
func (m *HikvisionSessionManager) AcquireChannel(ctx context.Context) (*AudioSession, error) {
	// Get available channels from device
	channels, err := m.client.GetTwoWayAudioChannelsContext(ctx, true)
	if err != nil {
		logger.Log.Error("failed to get audio channels",
			slog.String("component", "session_manager"),
			slog.String("error", err.Error()))
		return nil, err
	}

	if len(channels.Channels) == 0 {
		logger.Log.Warn("no audio channels available on device",
			slog.String("component", "session_manager"))
		return nil, ErrNoAvailableChannels
	}

	// Find first available channel (Enabled == "false" means available)
	var channelID string
	for _, ch := range channels.Channels {
		if ch.Enabled == "false" {
			channelID = ch.ID
			break
		}
	}

	if channelID == "" {
		logger.Log.Warn("no available channels, all in use",
			slog.String("component", "session_manager"),
			slog.Int("total_channels", len(channels.Channels)))
		return nil, ErrNoAvailableChannels
	}

	// Open the channel
	hikSession, err := m.client.OpenAudioChannelContext(ctx, channelID)
	if err != nil {
		logger.Log.Error("failed to open audio channel",
			slog.String("component", "session_manager"),
			slog.String("channel_id", channelID),
			slog.String("error", err.Error()))
		return nil, err
	}

	logger.Log.Info("acquired audio channel",
		slog.String("component", "session_manager"),
		slog.String("channel_id", channelID),
		slog.String("session_id", hikSession.SessionID))

	return &AudioSession{
		ChannelID: hikSession.ChannelID,
		SessionID: hikSession.SessionID,
	}, nil
}

// ReleaseChannel closes an audio channel by its ID
func (m *HikvisionSessionManager) ReleaseChannel(ctx context.Context, channelID string) error {
	err := m.client.CloseAudioChannelContext(ctx, channelID)
	if err != nil {
		// Retry once after a short delay to avoid leaving channels stuck open
		// on transient Hikvision ISAPI hiccups.
		select {
		case <-time.After(200 * time.Millisecond):
			err = m.client.CloseAudioChannelContext(ctx, channelID)
		case <-ctx.Done():
		}
	}
	if err != nil {
		logger.Log.Error("failed to close audio channel",
			slog.String("component", "session_manager"),
			slog.String("channel_id", channelID),
			slog.String("error", err.Error()))
		return err
	}

	logger.Log.Info("released audio channel",
		slog.String("component", "session_manager"),
		slog.String("channel_id", channelID))

	return nil
}

// ListChannels returns all available channels and their status
func (m *HikvisionSessionManager) ListChannels(ctx context.Context) ([]ChannelInfo, error) {
	channels, err := m.client.GetTwoWayAudioChannelsContext(ctx, true)
	if err != nil {
		logger.Log.Error("failed to get audio channels",
			slog.String("component", "session_manager"),
			slog.String("error", err.Error()))
		return nil, err
	}

	result := make([]ChannelInfo, 0, len(channels.Channels))
	for _, ch := range channels.Channels {
		result = append(result, ChannelInfo{
			ID:      ch.ID,
			Enabled: ch.Enabled == "true",
		})
	}

	return result, nil
}
