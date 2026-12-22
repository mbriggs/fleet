package telegram

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mbriggs/fleet/internal/daemon"
	"github.com/mbriggs/fleet/internal/fleet"
)

func TestTelegramMultiChunkThreadReplyRouting(t *testing.T) {
	ctx := t.Context()
	var mu sync.Mutex
	var sent []sendMessagePayload
	nextMsgID := 700

	client, err := NewClient("12345:TEST_TOKEN", 42, "http://127.0.0.1:9")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var p sendMessagePayload
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			return nil, err
		}
		mu.Lock()
		nextMsgID++
		id := nextMsgID
		sent = append(sent, p)
		mu.Unlock()
		return jsonHTTPResp(200, fmt.Sprintf(`{"ok":true,"result":{"message_id":%d}}`, id)), nil
	})

	paths := fleet.PathsFromRoot(t.TempDir(), 0)
	d, err := daemon.Boot(ctx, paths, fleet.DefaultConfig(), NewOutbound(client))
	if err != nil {
		t.Fatalf("Boot: %v", err)
	}
	defer d.Shutdown()

	// Create a repo-backed workspace agent that emits a long multi-chunk (>4096 char) summary.
	repoDir := filepath.Join(t.TempDir(), "app")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agentDir := filepath.Join(paths.AgentsDir, "app")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	longWord := strings.Repeat("pagination ", 450)
	agentMD := "---\nname: app\ndescription: App repo\nharness: script\nrepo: " + repoDir + "\nworkspace: readonly\ndelivery: report\n---\n" +
		"echo \"FLEET_SUMMARY=" + longWord + "prompt:$FLEET_PROMPT\"\n"
	if err := os.WriteFile(filepath.Join(agentDir, "agent.md"), []byte(agentMD), 0o600); err != nil {
		t.Fatal(err)
	}

	// Start a workspace thread from Telegram -> delivers multi-chunk reply prefixed with [app · ...].
	thr, s1, err := d.StartTelegramThread(ctx, fleet.OperatorCaller(), "app", "initial brief", fleet.HandoffAsk)
	if err != nil {
		t.Fatalf("StartTelegramThread: %v", err)
	}
	if _, err := d.WaitForSession(ctx, s1.ID); err != nil {
		t.Fatal(err)
	}

	// Outbox delivery runs immediately after session cleanup signals WaitForSession.
	deadline := time.Now().Add(3 * time.Second)
	var firstRunChunks int
	var firstChunkText string
	for time.Now().Before(deadline) {
		mu.Lock()
		firstRunChunks = len(sent)
		if firstRunChunks > 0 {
			firstChunkText = sent[0].Text
		}
		mu.Unlock()
		if firstRunChunks >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if firstRunChunks < 2 {
		t.Fatalf("expected >=2 Telegram chunks for long reply, got %d", firstRunChunks)
	}
	if !strings.Contains(firstChunkText, "[app · ") {
		t.Fatalf("expected workspace thread prefix in first chunk, got %q", firstChunkText[:min(len(firstChunkText), 120)])
	}

	// Fleet records message IDs after it has sent every chunk.
	for {
		if rec, err := d.LookupTelegramMessage(ctx, fleet.OperatorCaller(), "701"); err == nil && rec != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("chunk 1 was never recorded")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Replying to chunk #1 (message_id=701, NOT the last chunk!) must route directly to the 'app' thread.
	handleReplyMessage(ctx, client, d, "701", "follow-up from chunk one")

	detail, err := d.GetThreadDetail(ctx, fleet.OperatorCaller(), thr.ID.String())
	if err != nil {
		t.Fatalf("GetThreadDetail: %v", err)
	}
	if len(detail.Sessions) != 2 {
		t.Fatalf("expected chunk-1 swipe-reply to start a 2nd session on thread %s, got %d sessions", thr.ID, len(detail.Sessions))
	}
	if _, err := d.WaitForSession(ctx, detail.Sessions[1].ID); err != nil {
		t.Fatal(err)
	}
	foundReply := false
	for _, p := range detail.Posts {
		if p.AuthorKind == fleet.AuthorOperator && p.Body == "follow-up from chunk one" {
			foundReply = true
		}
	}
	if !foundReply {
		t.Fatalf("expected operator reply post recorded on thread %s, got posts: %+v", thr.ID, detail.Posts)
	}
}
