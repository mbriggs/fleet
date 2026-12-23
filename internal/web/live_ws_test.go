package web

import (
	"bytes"
	"context"
	"encoding/json"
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

func TestWebLiveWebSocketMessageAndConversation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	paths := fleet.PathsFromRoot(t.TempDir(), 0)
	d, err := daemon.Boot(ctx, paths, fleet.DefaultConfig(), nil)
	if err != nil {
		t.Fatalf("Boot: %v", err)
	}
	defer d.Shutdown()

	aid, _ := fleet.ParseAgentID("ops")
	scriptH := fleet.HarnessScript
	if _, err := d.CreateAgent(fleet.OperatorCaller(), daemon.CreateAgentInput{
		Name: aid, Template: fleet.TemplateOps, Harness: &scriptH,
	}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	opsMD := "---\nname: ops\ndescription: Ops\nharness: script\nworkspace: readonly\ndelivery: report\n---\necho \"FLEET_SUMMARY=ws reply\"\n"
	if _, err := d.UpdateAgentSource(fleet.OperatorCaller(), aid, opsMD, nil); err != nil {
		t.Fatalf("UpdateAgentSource: %v", err)
	}

	cfg := WebAuthConfig{
		Token:        "test-token-123456789012345678901234",
		CookieSecret: "test-cookie-12345678901234567890123",
		BindHost:     "127.0.0.1",
	}
	srv := httptest.NewServer(BuildWebHandler(d, cfg))
	defer srv.Close()

	// 1. POST /api/agents/ops/messages with wait=true executes and returns completed session.
	msgBody, _ := json.Marshal(api.SendMessageRequest{Text: "hello via web", Wait: true})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/agents/ops/messages", bytes.NewReader(msgBody))
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("POST /api/agents/ops/messages: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on message, got %d", resp.StatusCode)
	}

	// Invalid agent ID & missing body return 400.
	badReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/agents/ops/messages", strings.NewReader(""))
	badReq.Header.Set("Authorization", "Bearer "+cfg.Token)
	badResp, err := srv.Client().Do(badReq)
	if err != nil {
		t.Fatalf("POST empty message: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on empty message body, got %d", badResp.StatusCode)
	}

	// 2. GET /api/agents/ops/conversation returns the conversation history.
	convReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/agents/ops/conversation?sessions=10", nil)
	convReq.Header.Set("Authorization", "Bearer "+cfg.Token)
	convResp, err := srv.Client().Do(convReq)
	if err != nil {
		t.Fatalf("GET /api/agents/ops/conversation: %v", err)
	}
	defer func() { _ = convResp.Body.Close() }()
	if convResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on conversation, got %d", convResp.StatusCode)
	}
	var conv []api.ConversationSessionDTO
	if err := json.NewDecoder(convResp.Body).Decode(&conv); err != nil || len(conv) != 1 {
		t.Fatalf("expected 1 session in conversation, got %+v err=%v", conv, err)
	}

	// 3. WebSocket /api/live streams live events when daemon emits notifications, then closes on shutdown.
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/live"
	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, wsResp, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": []string{"Bearer " + cfg.Token},
			"Origin":        []string{srv.URL},
		},
	})
	if wsResp != nil && wsResp.Body != nil {
		_ = wsResp.Body.Close()
	}
	if err != nil {
		t.Fatalf("websocket.Dial /api/live: %v", err)
	}
	defer func() { _ = conn.CloseNow() }()

	if _, err := d.Notify(ctx, fleet.OperatorCaller(), &aid, "live-ws-ping"); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	_, frame, err := conn.Read(dialCtx)
	if err != nil {
		t.Fatalf("ws Read: %v", err)
	}
	if !strings.Contains(string(frame), "live-ws-ping") {
		t.Fatalf("expected live-ws-ping in WebSocket frame, got %s", string(frame))
	}

	d.Shutdown()
	_, _, closeErr := conn.Read(dialCtx)
	if closeErr == nil {
		t.Fatal("expected WebSocket close on daemon shutdown")
	}
}
