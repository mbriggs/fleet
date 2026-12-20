package fleet

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"github.com/google/uuid"
)

const (
	maxThreadTitleChars = 160
	maxThreadBodyBytes  = 64 * 1024
)

// ThreadID identifies a durable, single-owner work or discussion thread.
type ThreadID string

func NewThreadID() ThreadID { return ThreadID("thr_" + uuid.NewString()) }

func ParseThreadID(raw string) (ThreadID, error) {
	s, err := validateOpaqueID(raw, "thread id")
	return ThreadID(s), err
}

func (id ThreadID) String() string { return string(id) }
func (id ThreadID) Short() string  { return shortID(string(id)) }

func (id *ThreadID) UnmarshalText(text []byte) error {
	parsed, err := ParseThreadID(string(text))
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}

// ThreadDisposition is the durable workflow state of a thread.
// Live execution state (working, needs_you, last_failed) is derived on read
// from sessions and questions and never stored here.
type ThreadDisposition string

const (
	ThreadOpen      ThreadDisposition = "open"
	ThreadBlocked   ThreadDisposition = "blocked"
	ThreadDelivered ThreadDisposition = "delivered"
	ThreadVerified  ThreadDisposition = "verified"
	ThreadDismissed ThreadDisposition = "dismissed"
)

func ParseThreadDisposition(raw string) (ThreadDisposition, error) {
	val := ThreadDisposition(strings.ToLower(strings.TrimSpace(raw)))
	switch val {
	case ThreadOpen, ThreadBlocked, ThreadDelivered, ThreadVerified, ThreadDismissed:
		return val, nil
	}
	return "", InvalidInput(fmt.Sprintf("unknown thread disposition '%s'", raw))
}

func (d ThreadDisposition) IsTerminal() bool {
	switch d {
	case ThreadVerified, ThreadDismissed:
		return true
	case ThreadOpen, ThreadBlocked, ThreadDelivered:
		return false
	}
	return false
}

func (d ThreadDisposition) IsAttention() bool {
	switch d {
	case ThreadBlocked:
		return true
	case ThreadOpen, ThreadDelivered, ThreadVerified, ThreadDismissed:
		return false
	}
	return false
}

// ThreadDispositionFromReport maps a ReportWork state into a durable ThreadDisposition.
func ThreadDispositionFromReport(state ReportState) (ThreadDisposition, bool) {
	switch state {
	case StateFinding, StateReady, StateInProgress, StateReview:
		return ThreadOpen, true
	case StateBlocked:
		return ThreadBlocked, true
	case StateDelivered:
		return ThreadDelivered, true
	case StateVerified:
		return ThreadVerified, true
	case StateDismissed:
		return ThreadDismissed, true
	case StateAcknowledged, StateRetired, StateStale, StateHealthy, StateNoWork, StatePartial, StateFailed:
		return "", false
	}
	return "", false
}

// ThreadAuthorKind tracks provenance so briefings keep operator messages
// separated from untrusted agent or monitor context.
type ThreadAuthorKind string

const (
	AuthorOperator ThreadAuthorKind = "operator"
	AuthorAgent    ThreadAuthorKind = "agent"
	AuthorMonitor  ThreadAuthorKind = "monitor"
	AuthorSystem   ThreadAuthorKind = "system"
)

func ParseThreadAuthorKind(raw string) (ThreadAuthorKind, error) {
	val := ThreadAuthorKind(strings.ToLower(strings.TrimSpace(raw)))
	switch val {
	case AuthorOperator, AuthorAgent, AuthorMonitor, AuthorSystem:
		return val, nil
	}
	return "", InvalidInput(fmt.Sprintf("unknown thread author kind '%s'", raw))
}

// ThreadPostKind categorizes an append-only entry on a thread.
type ThreadPostKind string

const (
	PostMessage    ThreadPostKind = "message"
	PostUpdate     ThreadPostKind = "update"
	PostDecision   ThreadPostKind = "decision"
	PostArtifact   ThreadPostKind = "artifact"
	PostResolution ThreadPostKind = "resolution"
	PostSystem     ThreadPostKind = "system"
)

func ParseThreadPostKind(raw string) (ThreadPostKind, error) {
	val := ThreadPostKind(strings.ToLower(strings.TrimSpace(raw)))
	switch val {
	case PostMessage, PostUpdate, PostDecision, PostArtifact, PostResolution, PostSystem:
		return val, nil
	}
	return "", InvalidInput(fmt.Sprintf("unknown thread post kind '%s'", raw))
}

// TelegramMessageKind classifies an outbound Telegram message chunk for reply routing.
type TelegramMessageKind string

const (
	TelegramMsgQuestion     TelegramMessageKind = "question"
	TelegramMsgApproval     TelegramMessageKind = "approval"
	TelegramMsgThreadReply  TelegramMessageKind = "thread_reply"
	TelegramMsgNotification TelegramMessageKind = "notification"
)

func ParseTelegramMessageKind(raw string) (TelegramMessageKind, error) {
	val := TelegramMessageKind(strings.ToLower(strings.TrimSpace(raw)))
	switch val {
	case TelegramMsgQuestion, TelegramMsgApproval, TelegramMsgThreadReply, TelegramMsgNotification:
		return val, nil
	}
	return "", InvalidInput(fmt.Sprintf("unknown telegram message kind '%s'", raw))
}

// ThreadRecord is one persisted durable thread row owned by a single agent.
type ThreadRecord struct {
	ID             ThreadID          `json:"id"`
	AgentID        AgentID           `json:"agent_id"`
	Key            *string           `json:"key,omitempty"`
	Title          string            `json:"title"`
	Disposition    ThreadDisposition `json:"disposition"`
	Revision       int64             `json:"revision"`
	SourceThreadID *ThreadID         `json:"source_thread_id,omitempty"`
	LaneBranch     *string           `json:"lane_branch,omitempty"`
	LaneWorkdir    *string           `json:"lane_workdir,omitempty"`
	CreatedAt      Timestamp         `json:"created_at"`
	UpdatedAt      Timestamp         `json:"updated_at"`
	ClosedAt       *Timestamp        `json:"closed_at,omitempty"`
}

// ThreadPost is one append-only entry on a thread.
type ThreadPost struct {
	ID          int64              `json:"id"`
	ThreadID    ThreadID           `json:"thread_id"`
	SessionID   *SessionID         `json:"session_id,omitempty"`
	AuthorKind  ThreadAuthorKind   `json:"author_kind"`
	AuthorID    string             `json:"author_id"`
	Kind        ThreadPostKind     `json:"kind"`
	Disposition *ThreadDisposition `json:"disposition,omitempty"`
	Body        string             `json:"body"`
	Payload     json.RawMessage    `json:"payload,omitempty"`
	CreatedAt   Timestamp          `json:"created_at"`
}

// ThreadSummary pairs a durable ThreadRecord with live derived execution and gate state.
type ThreadSummary struct {
	Review *OpsDecision `json:"review,omitempty"`
	ThreadRecord
	OpenedByKind     ThreadAuthorKind `json:"opened_by_kind,omitempty"`
	Working          bool             `json:"working"`
	NeedsYou         bool             `json:"needs_you"`
	PendingQuestions int              `json:"pending_questions"`
	PendingApprovals int              `json:"pending_approvals"`
	LastFailed       bool             `json:"last_failed"`
	PostCount        int              `json:"post_count"`
	LatestPostBody   *string          `json:"latest_post_body,omitempty"`
	LatestPostAt     *Timestamp       `json:"latest_post_at,omitempty"`
	PRURL            *string          `json:"pr_url,omitempty"`
}

// TelegramMessageRecord maps an outbound Telegram message chunk ID back to its
// Fleet thread, post, or pending question for deterministic reply routing.
type TelegramMessageRecord struct {
	MessageID  string              `json:"message_id"`
	ThreadID   *ThreadID           `json:"thread_id,omitempty"`
	QuestionID *QuestionID         `json:"question_id,omitempty"`
	PostID     *int64              `json:"post_id,omitempty"`
	Kind       TelegramMessageKind `json:"kind"`
	CreatedAt  Timestamp           `json:"created_at"`
}

// ThreadFilter scopes thread listing queries across store, daemon, and transports.
type ThreadFilter struct {
	NeedsReview     bool
	AgentID         *AgentID
	IncludeClosed   bool
	OnlyDisposition *ThreadDisposition
	Limit           int
}

// DeriveThreadTitle normalizes a single-line title from explicit title, body, or key.
func DeriveThreadTitle(title, key, body string) string {
	for _, candidate := range []string{title, firstNonEmptyLine(body), key} {
		cleaned := cleanSingleLine(candidate)
		if cleaned != "" {
			return ClipChars(cleaned, maxThreadTitleChars)
		}
	}
	return "Untitled thread"
}

// ValidateThreadBody checks that a thread post body is non-empty and within size limits.
func ValidateThreadBody(body string) (string, error) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return "", InvalidInput("thread post body cannot be empty")
	}
	if len(trimmed) > maxThreadBodyBytes {
		return "", InvalidInput(fmt.Sprintf("thread post body exceeds %d bytes", maxThreadBodyBytes))
	}
	return trimmed, nil
}

func firstNonEmptyLine(s string) string {
	for line := range strings.SplitSeq(s, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func cleanSingleLine(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		b.WriteRune(r)
		lastSpace = false
	}
	return strings.TrimSpace(b.String())
}
