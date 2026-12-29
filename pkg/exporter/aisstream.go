package exporter

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/joluc/maersk-exporter/pkg/config"
	"github.com/joluc/maersk-exporter/pkg/models"
)

// AISMessage represents the structure of messages from AISStream.io.
type AISMessage struct {
	MetaData struct {
		MMSI      int     `json:"MMSI"`
		ShipName  string  `json:"ShipName"`
		Latitude  float64 `json:"latitude"`
		Longitude float64 `json:"longitude"`
		TimeUTC   string  `json:"time_utc"`
	} `json:"MetaData"`
	Message struct {
		PositionReport struct {
			Cog                float64 `json:"Cog"`
			Sog                float64 `json:"Sog"`
			TrueHeading        int     `json:"TrueHeading"`
			NavigationalStatus int     `json:"NavigationalStatus"`
		} `json:"PositionReport"`
	} `json:"Message"`
}

const (
	aisStreamURL = "wss://stream.aisstream.io/v0/stream"
	// The global stream delivers many messages per second. A connection that still answers
	// pings but sends nothing for this long is stalled and gets replaced.
	defaultStallTimeout = 5 * time.Minute
)

// AISStreamClient manages the WebSocket connection to AISStream.io.
type AISStreamClient struct {
	cfg       config.Config
	positions map[string]models.AISPosition
	mu        sync.RWMutex

	url          string
	stallTimeout time.Duration

	lastMessage   atomic.Int64 // unix seconds of the last message of any vessel, 0 before the first
	messagesTotal atomic.Uint64
	reconnects    atomic.Uint64
	stalls        atomic.Uint64
}

// NewAISStreamClient creates a new AISStream client.
func NewAISStreamClient(cfg config.Config) *AISStreamClient {
	return &AISStreamClient{
		cfg:          cfg,
		positions:    make(map[string]models.AISPosition),
		url:          aisStreamURL,
		stallTimeout: defaultStallTimeout,
	}
}

// StreamStats is a point-in-time view of the stream health counters.
type StreamStats struct {
	LastMessage   time.Time // zero before the first message
	MessagesTotal uint64
	Reconnects    uint64
	Stalls        uint64
}

// Stats returns the current stream health counters.
func (c *AISStreamClient) Stats() StreamStats {
	st := StreamStats{
		MessagesTotal: c.messagesTotal.Load(),
		Reconnects:    c.reconnects.Load(),
		Stalls:        c.stalls.Load(),
	}
	if ts := c.lastMessage.Load(); ts > 0 {
		st.LastMessage = time.Unix(ts, 0)
	}
	return st
}

// Run starts the WebSocket client with auto-reconnect.
func (c *AISStreamClient) Run(ctx context.Context) {
	for {
		if err := c.connectAndListen(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Error("aisstream error, reconnecting", "error", err)
			c.reconnects.Add(1)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
		}
	}
}

// connectAndListen establishes WebSocket connection and processes messages.
func (c *AISStreamClient) connectAndListen(ctx context.Context) error {
	dialer := websocket.Dialer{
		HandshakeTimeout: 45 * time.Second,
	}

	conn, _, err := dialer.DialContext(ctx, c.url, nil)
	if err != nil {
		return fmt.Errorf("dialing websocket: %w", err)
	}
	defer conn.Close()

	// Context for managing ping goroutine
	pingCtx, pingCancel := context.WithCancel(ctx)
	defer pingCancel()

	// Set up ping/pong to keep connection alive
	conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	conn.SetPongHandler(func(string) error {
		conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		return nil
	})

	// Start ping goroutine
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-pingCtx.Done():
				return
			case <-ticker.C:
				if err := conn.WriteControl(websocket.PingMessage, []byte{}, time.Now().Add(10*time.Second)); err != nil {
					return
				}
			}
		}
	}()

	// Send subscription
	subscription := map[string]interface{}{
		"APIKey":             c.cfg.AISStreamAPIKey,
		"BoundingBoxes":      [][][]float64{{{-90, -180}, {90, 180}}},
		"FilterMessageTypes": []string{"PositionReport"},
	}

	if err := conn.WriteJSON(subscription); err != nil {
		return fmt.Errorf("sending subscription: %w", err)
	}

	slog.Info("connected to aisstream.io", "filters", c.cfg.FilterVesselNames)

	// Stall watchdog: pongs keep the read deadline alive even when no data arrives, so a
	// connection whose subscription died would otherwise hang forever with stale positions.
	var lastData atomic.Int64
	lastData.Store(time.Now().UnixNano())
	var stalled atomic.Bool
	go func() {
		ticker := time.NewTicker(c.stallTimeout / 5)
		defer ticker.Stop()
		for {
			select {
			case <-pingCtx.Done():
				return
			case <-ticker.C:
				if time.Since(time.Unix(0, lastData.Load())) > c.stallTimeout {
					stalled.Store(true)
					c.stalls.Add(1)
					slog.Warn("aisstream stalled, closing connection", "no_data_for", c.stallTimeout)
					conn.Close()
					return
				}
			}
		}
	}()

	// Read loop
	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			if stalled.Load() {
				return fmt.Errorf("no data for %s", c.stallTimeout)
			}
			return fmt.Errorf("reading message: %w", err)
		}
		now := time.Now()
		lastData.Store(now.UnixNano())
		c.lastMessage.Store(now.Unix())
		c.messagesTotal.Add(1)

		var aisMsg AISMessage
		if err := json.Unmarshal(message, &aisMsg); err != nil {
			slog.Warn("failed to decode AIS message", "error", err)
			continue
		}

		// Filter by vessel name
		if !c.matchesFilter(aisMsg.MetaData.ShipName) {
			continue
		}

		// Store position
		pos := c.convertToPosition(aisMsg)
		c.mu.Lock()
		c.positions[normalizeName(aisMsg.MetaData.ShipName)] = pos
		c.mu.Unlock()
	}
}

// matchesFilter checks if the ship name matches configured filters.
func (c *AISStreamClient) matchesFilter(shipName string) bool {
	if len(c.cfg.FilterVesselNames) == 0 {
		return true
	}

	normalized := strings.ToUpper(strings.TrimSpace(shipName))
	for _, filter := range c.cfg.FilterVesselNames {
		if strings.Contains(normalized, strings.ToUpper(filter)) {
			return true
		}
	}
	return false
}

// convertToPosition converts AIS message to internal position model.
func (c *AISStreamClient) convertToPosition(msg AISMessage) models.AISPosition {
	timestamp := time.Now()
	if msg.MetaData.TimeUTC != "" {
		if t, err := time.Parse(time.RFC3339, msg.MetaData.TimeUTC); err == nil {
			timestamp = t
		}
	}

	return models.AISPosition{
		MMSI:               msg.MetaData.MMSI,
		ShipName:           strings.TrimSpace(msg.MetaData.ShipName),
		Latitude:           msg.MetaData.Latitude,
		Longitude:          msg.MetaData.Longitude,
		COG:                msg.Message.PositionReport.Cog,
		SOG:                msg.Message.PositionReport.Sog,
		TrueHeading:        msg.Message.PositionReport.TrueHeading,
		NavigationalStatus: msg.Message.PositionReport.NavigationalStatus,
		Timestamp:          timestamp,
	}
}

// GetPositions returns a copy of all current positions.
func (c *AISStreamClient) GetPositions() map[string]models.AISPosition {
	c.mu.RLock()
	defer c.mu.RUnlock()

	positions := make(map[string]models.AISPosition, len(c.positions))
	for k, v := range c.positions {
		positions[k] = v
	}
	return positions
}
