package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mbriggs/fleet/internal/fleet"
)

func TestLiveEventStripsExternalIDAndProjectsAllEventKinds(t *testing.T) {
	t.Parallel()
	ext := "telegram-secret-msg-42"
	q := fleet.QuestionRecord{
		ID:         "q-1",
		Status:     fleet.QuestionPending,
		Body:       "ship?",
		Options:    []string{"yes"},
		ExternalID: &ext,
		CreatedAt:  fleet.Now(),
	}
	rawQ, err := MarshalLiveEvent(fleet.DomainEvent{
		Type:     fleet.DomainQuestionCreated,
		Question: &q,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawQ), "external_id") || strings.Contains(string(rawQ), ext) {
		t.Fatalf("QuestionCreated leaked external_id: %s", rawQ)
	}

	n := fleet.NotificationRecord{
		ID:             "n-1",
		Source:         fleet.NotifySourceAgent,
		DeliveryStatus: fleet.DeliveryDelivered,
		Body:           "done",
		ExternalID:     &ext,
		CreatedAt:      fleet.Now(),
	}
	rawN, err := MarshalLiveEvent(fleet.DomainEvent{
		Type:         fleet.DomainNotificationCreated,
		Notification: &n,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawN), "external_id") || strings.Contains(string(rawN), ext) {
		t.Fatalf("NotificationCreated leaked external_id: %s", rawN)
	}

	// Verify all SessionEventKind variants project with expected payload_json presence.
	tid := "t1"
	pre := int64(12000)
	cases := []struct {
		ev         fleet.SessionEventKind
		kind       string
		hasPayload bool
	}{
		{fleet.SessionEventKind{Kind: fleet.EventUser, Text: "hi"}, "user", false},
		{fleet.SessionEventKind{Kind: fleet.EventResume, Text: "go"}, "resume", false},
		{fleet.SessionEventKind{Kind: fleet.EventAnswer, QuestionID: "q1", Question: "ship?", Answer: "yes"}, "answer", true},
		{fleet.SessionEventKind{Kind: fleet.EventTrigger, Trigger: "manual", Prompt: "run"}, "trigger", true},
		{fleet.SessionEventKind{Kind: fleet.EventBriefing, Summary: "brief", CarriedMessages: 2}, "briefing", true},
		{fleet.SessionEventKind{Kind: fleet.EventAssistant, Text: "ok"}, "assistant", false},
		{fleet.SessionEventKind{Kind: fleet.EventAssistantDelta, Text: "o"}, "assistant_delta", false},
		{fleet.SessionEventKind{Kind: fleet.EventResult, Text: "done"}, "result", false},
		{fleet.SessionEventKind{Kind: fleet.EventTool, ID: &tid, Name: "Bash", Input: json.RawMessage(`{"cmd":"ls"}`)}, "tool", true},
		{fleet.SessionEventKind{Kind: fleet.EventToolResult, ToolUseID: &tid, Text: "out", Chars: 3}, "tool_result", true},
		{fleet.SessionEventKind{Kind: fleet.EventCompaction, Trigger: "auto", PreTokens: &pre}, "compaction", true},
		{fleet.SessionEventKind{Kind: fleet.EventMemory, Path: "agents/a.md", Text: "saved"}, "memory", true},
		{fleet.SessionEventKind{Kind: fleet.EventPreCheck, Output: "ok"}, "pre_check", false},
		{fleet.SessionEventKind{Kind: fleet.EventPostCheck, Output: "ok"}, "post_check", false},
		{fleet.SessionEventKind{Kind: fleet.EventWorkspace, Text: "lane 0"}, "workspace", false},
		{fleet.SessionEventKind{Kind: fleet.EventWarning, Text: "warn"}, "warning", false},
		{fleet.SessionEventKind{Kind: fleet.EventError, Text: "err"}, "error", false},
		{fleet.SessionEventKind{Kind: fleet.EventStdout, Text: "out"}, "stdout", false},
		{fleet.SessionEventKind{Kind: fleet.EventStderr, Text: "err"}, "stderr", false},
	}
	for i, tc := range cases {
		dto := ToSessionEventDTO(fleet.SessionEvent{
			ID:        int64(i + 1),
			SessionID: "s-1",
			Seq:       int64(i),
			Event:     tc.ev,
			CreatedAt: fleet.Now(),
		})
		if dto.Kind != tc.kind || (dto.PayloadJSON != nil) != tc.hasPayload || dto.Text == nil {
			t.Fatalf("case %s failed: %+v", tc.kind, dto)
		}
	}
}
