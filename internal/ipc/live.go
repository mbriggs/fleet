package ipc

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/coder/websocket"

	"github.com/mbriggs/fleet/internal/fleet"
)

const maxLiveEventBytes = 1024 * 1024

// Watch calls changed once subscribed and again after every event that can alter a list or
// thread. The stream can't replay missed events, so callers must refetch on each call.
func (c *Client) Watch(ctx context.Context, changed func()) error {
	conn, resp, err := websocket.Dial(ctx, "ws://localhost/api/live", &websocket.DialOptions{HTTPClient: c.http})
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err != nil {
		return fmt.Errorf("subscribing to fleet daemon: %w", err)
	}
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(maxLiveEventBytes)

	changed()
	for {
		_, frame, err := conn.Read(ctx)
		if err != nil {
			return fmt.Errorf("reading fleet daemon events: %w", err)
		}
		var ev struct {
			Type fleet.DomainEventType `json:"type"`
		}
		if err := json.Unmarshal(frame, &ev); err != nil {
			return fmt.Errorf("decoding fleet daemon event: %w", err)
		}
		if ev.Type != fleet.DomainSessionOutput && ev.Type != fleet.DomainMetricRecorded {
			changed()
		}
	}
}
