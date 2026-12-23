package fleet

import (
	"encoding/json"
	"fmt"
	"strings"
)

type QuestionStatus string

const (
	QuestionPending  QuestionStatus = "pending"
	QuestionAnswered QuestionStatus = "answered"
	QuestionExpired  QuestionStatus = "expired"
)

func ParseQuestionStatus(raw string) (QuestionStatus, error) {
	switch QuestionStatus(strings.ToLower(strings.TrimSpace(raw))) {
	case QuestionPending, QuestionAnswered, QuestionExpired:
		return QuestionStatus(strings.ToLower(strings.TrimSpace(raw))), nil
	default:
		return "", InvalidInput(fmt.Sprintf("unknown question status '%s'", raw))
	}
}

// ToolApprovalMeta preserves a deferred harness tool-approval request on a QuestionRecord
// so resuming after operator approval can grant a single-use pre-approval for the exact tool call.
type ToolApprovalMeta struct {
	ToolName  string          `json:"tool_name"`
	ToolInput json.RawMessage `json:"tool_input"`
	Summary   string          `json:"summary"`
}

type QuestionRecord struct {
	ID               QuestionID        `json:"id"`
	SessionID        *SessionID        `json:"session_id"`
	AgentID          *AgentID          `json:"agent_id"`
	Status           QuestionStatus    `json:"status"`
	Body             string            `json:"body"`
	Options          []string          `json:"options"`
	Answer           *string           `json:"answer"`
	ExternalID       *string           `json:"external_id"`
	DeliveryStatus   DeliveryStatus    `json:"delivery_status,omitempty"`
	DeliveryAttempts int               `json:"delivery_attempts,omitempty"`
	NextDeliveryAt   *Timestamp        `json:"next_delivery_at,omitempty"`
	DeliveryError    *string           `json:"delivery_error,omitempty"`
	ToolApproval     *ToolApprovalMeta `json:"tool_approval,omitempty"`
	CreatedAt        Timestamp         `json:"created_at"`
	AnsweredAt       *Timestamp        `json:"answered_at"`
}

type NotificationSource string

const (
	NotifySourceAgent    NotificationSource = "agent"
	NotifySourceDaemon   NotificationSource = "daemon"
	NotifySourceWatchdog NotificationSource = "watchdog"
	NotifySourceSummary  NotificationSource = "summary"
)

func ParseNotificationSource(raw string) (NotificationSource, error) {
	switch NotificationSource(strings.ToLower(strings.TrimSpace(raw))) {
	case NotifySourceAgent, NotifySourceDaemon, NotifySourceWatchdog, NotifySourceSummary:
		return NotificationSource(strings.ToLower(strings.TrimSpace(raw))), nil
	default:
		return "", InvalidInput(fmt.Sprintf("unknown notification source '%s'", raw))
	}
}

type DeliveryStatus string

const (
	DeliveryPending   DeliveryStatus = "pending"
	DeliveryDelivered DeliveryStatus = "delivered"
	DeliveryFailed    DeliveryStatus = "failed"
	DeliveryLocalOnly DeliveryStatus = "local_only"
)

func ParseDeliveryStatus(raw string) (DeliveryStatus, error) {
	switch DeliveryStatus(strings.ToLower(strings.TrimSpace(raw))) {
	case DeliveryPending, DeliveryDelivered, DeliveryFailed, DeliveryLocalOnly:
		return DeliveryStatus(strings.ToLower(strings.TrimSpace(raw))), nil
	default:
		return "", InvalidInput(fmt.Sprintf("unknown delivery status '%s'", raw))
	}
}

type NotificationRecord struct {
	ID               NotificationID     `json:"id"`
	SessionID        *SessionID         `json:"session_id"`
	AgentID          *AgentID           `json:"agent_id"`
	Source           NotificationSource `json:"source"`
	DeliveryStatus   DeliveryStatus     `json:"delivery_status"`
	DeliveryAttempts int                `json:"delivery_attempts,omitempty"`
	NextDeliveryAt   *Timestamp         `json:"next_delivery_at,omitempty"`
	DeliveryError    *string            `json:"delivery_error"`
	Body             string             `json:"body"`
	ExternalID       *string            `json:"external_id"`
	CreatedAt        Timestamp          `json:"created_at"`
}

// OutboundReplyRecord tracks durable delivery of a Telegram ops reply through the outbox.
type OutboundReplyRecord struct {
	ID               OutboundReplyID `json:"id"`
	SessionID        *SessionID      `json:"session_id"`
	AgentID          AgentID         `json:"agent_id"`
	Body             string          `json:"body"`
	DeliveryStatus   DeliveryStatus  `json:"delivery_status"`
	DeliveryAttempts int             `json:"delivery_attempts"`
	NextDeliveryAt   *Timestamp      `json:"next_delivery_at"`
	DeliveryError    *string         `json:"delivery_error"`
	ExternalID       *string         `json:"external_id"`
	CreatedAt        Timestamp       `json:"created_at"`
}

// PendingMessage is a queued inbound message waiting to coalesce into the next turn of a serialized agent or thread.
type PendingMessage struct {
	Mode         *HandoffMode `json:"mode,omitempty"`
	ID           int64        `json:"id"`
	AgentID      AgentID      `json:"agent_id"`
	ThreadID     *ThreadID    `json:"thread_id,omitempty"`
	Body         string       `json:"body"`
	ReplyChannel *string      `json:"reply_channel,omitempty"`
	CreatedAt    Timestamp    `json:"created_at"`
}

type AskOutcome struct {
	Outcome    string     `json:"outcome"` // "answered" | "parked"
	QuestionID QuestionID `json:"question_id"`
	Answer     *string    `json:"answer,omitempty"`
}

func AskAnswered(qid QuestionID, answer string) AskOutcome {
	return AskOutcome{Outcome: "answered", QuestionID: qid, Answer: &answer}
}

func AskParked(qid QuestionID) AskOutcome {
	return AskOutcome{Outcome: "parked", QuestionID: qid}
}

type MetricPoint struct {
	ID         int64           `json:"id"`
	AgentID    AgentID         `json:"agent_id"`
	SessionID  *SessionID      `json:"session_id"`
	Name       string          `json:"name"`
	Value      float64         `json:"value"`
	Unit       *string         `json:"unit"`
	Tags       json.RawMessage `json:"tags"`
	RecordedAt Timestamp       `json:"recorded_at"`
}

type ArtifactRecord struct {
	ID        int64     `json:"id"`
	SessionID SessionID `json:"session_id"`
	AgentID   AgentID   `json:"agent_id"`
	ThreadID  *ThreadID `json:"thread_id,omitempty"`
	Kind      string    `json:"kind"`
	Label     string    `json:"label"`
	Location  string    `json:"location"`
	CreatedAt Timestamp `json:"created_at"`
}

type OneShotStatus string

const (
	OneShotPending   OneShotStatus = "pending"
	OneShotTriggered OneShotStatus = "triggered"
	OneShotCancelled OneShotStatus = "cancelled"
)

func ParseOneShotStatus(raw string) (OneShotStatus, error) {
	switch OneShotStatus(strings.ToLower(strings.TrimSpace(raw))) {
	case OneShotPending, OneShotTriggered, OneShotCancelled:
		return OneShotStatus(strings.ToLower(strings.TrimSpace(raw))), nil
	default:
		return "", InvalidInput(fmt.Sprintf("unknown one-shot status '%s'", raw))
	}
}

type OneShotSchedule struct {
	ID             OneShotID     `json:"id"`
	AgentID        AgentID       `json:"agent_id"`
	RoutineID      *RoutineID    `json:"routine_id"`
	PromptOverride *string       `json:"prompt_override"`
	RunAt          Timestamp     `json:"run_at"`
	Status         OneShotStatus `json:"status"`
	SessionID      *SessionID    `json:"session_id"`
	CreatedAt      Timestamp     `json:"created_at"`
}

// MemoryTarget selects a typed destination for `fleet memory append`.
type MemoryTarget struct {
	Target  string  `json:"target"` // "long_term" | "daily" | "agent" | "agent_self"
	Date    *string `json:"date,omitempty"`
	AgentID AgentID `json:"agent_id,omitempty"`
}

type MemoryFileSummary struct {
	Path      RelMemoryPath `json:"path"`
	Scope     string        `json:"scope"`
	Bytes     int           `json:"bytes"`
	UpdatedAt Timestamp     `json:"updated_at"`
}

type MemorySearchHit struct {
	Path    RelMemoryPath `json:"path"`
	Scope   string        `json:"scope"`
	Snippet string        `json:"snippet"`
}

type MemoryMetricPoint struct {
	Label string  `json:"label"`
	Value float64 `json:"value"`
	Note  *string `json:"note"`
}

type MemoryMetricChart struct {
	Path   string              `json:"path"`
	Scope  string              `json:"scope"`
	Title  string              `json:"title"`
	Unit   *string             `json:"unit"`
	Target *float64            `json:"target"`
	Points []MemoryMetricPoint `json:"points"`
}
