package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/daemon"
	"github.com/mbriggs/fleet/internal/fleet"
)

// serveAgent serves a daemon that has one agent.
func serveAgent(t *testing.T, d *daemon.Daemon) (web fleet.AgentID, token string, srv *httptest.Server) {
	t.Helper()
	web, _ = fleet.ParseAgentID("web")
	script := fleet.HarnessScript
	if _, err := d.CreateAgent(fleet.OperatorCaller(), daemon.CreateAgentInput{Name: web, Template: fleet.TemplateHome, Harness: &script}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	token = "test-token-123456789012345678901234"
	srv = httptest.NewServer(BuildWebHandler(d, WebAuthConfig{Token: token, CookieSecret: "test-cookie-12345678901234567890123", BindHost: "127.0.0.1"}))
	t.Cleanup(srv.Close)
	return web, token, srv
}

func TestSnapshotIsSentOnlyWhenSomethingChanged(t *testing.T) {
	t.Parallel()
	d := bootTestDaemon(t)
	web, token, srv := serveAgent(t, d)

	get := func(tag string) (int, string, []byte) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/api/snapshot", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		if tag != "" {
			req.Header.Set("If-None-Match", tag)
		}
		// The client asks for gzip and unpacks it.
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("GET /api/snapshot: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("reading: %v", err)
		}
		if resp.StatusCode == http.StatusOK && !resp.Uncompressed {
			t.Fatal("the snapshot wasn't compressed")
		}
		return resp.StatusCode, resp.Header.Get("ETag"), body
	}

	status, first, body := get("")
	var snap api.SnapshotResponse
	if err := json.Unmarshal(body, &snap); err != nil || status != http.StatusOK || len(snap.Agents) != 1 || snap.Agents[0].Name != web {
		t.Fatalf("first snapshot: status %d, agents %+v, err %v", status, snap.Agents, err)
	}

	// Long enough for an uptime or a scheduler's tick to show.
	time.Sleep(1100 * time.Millisecond)
	if status, _, body := get(first); status != http.StatusNotModified || len(body) != 0 {
		t.Fatalf("nothing changed, but got status %d and %d bytes", status, len(body))
	}

	if _, err := d.SetPaused(t.Context(), fleet.OperatorCaller(), web, nil, fleet.ActionPause); err != nil {
		t.Fatalf("SetPaused: %v", err)
	}
	status, second, body := get(first)
	if err := json.Unmarshal(body, &snap); err != nil || status != http.StatusOK || second == first || !snap.Agents[0].Paused {
		t.Fatalf("after pausing: status %d, same tag %v, agents %+v, err %v", status, second == first, snap.Agents, err)
	}
}

func TestQuietLiveConnectionLeavesOutMetrics(t *testing.T) {
	t.Parallel()
	d := bootTestDaemon(t)
	web, token, srv := serveAgent(t, d)

	first := func(path string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		conn, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+path, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err != nil {
			t.Fatalf("dial %s: %v", path, err)
		}
		defer func() { _ = conn.CloseNow() }()
		if _, err := d.RecordMetric(ctx, fleet.OperatorCaller(), &web, "latency", 1, nil, nil); err != nil {
			t.Fatalf("RecordMetric: %v", err)
		}
		if _, err := d.Notify(ctx, fleet.OperatorCaller(), &web, "hello"); err != nil {
			t.Fatalf("Notify: %v", err)
		}
		_, frame, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		return string(frame)
	}

	if frame := first("/api/live"); !strings.Contains(frame, "metric_recorded") {
		t.Fatalf("expected the metric first, got %s", frame)
	}
	if frame := first("/api/live?quiet=1"); !strings.Contains(frame, "notification_created") {
		t.Fatalf("expected only the message, got %s", frame)
	}
}
