package fleet

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// SessionStatus is the explicit lifecycle state machine for a session.
type SessionStatus string

const (
	StatusQueued      SessionStatus = "queued"
	StatusPreparing   SessionStatus = "preparing"
	StatusRunning     SessionStatus = "running"
	StatusParking     SessionStatus = "parking"
	StatusParked      SessionStatus = "parked"
	StatusFinalizing  SessionStatus = "finalizing"
	StatusCompleted   SessionStatus = "completed"
	StatusSkipped     SessionStatus = "skipped"
	StatusFailed      SessionStatus = "failed"
	StatusTimedOut    SessionStatus = "timed_out"
	StatusCancelled   SessionStatus = "cancelled"
	StatusInterrupted SessionStatus = "interrupted"
)

// ExecutingStatusesSQL is the SQL IN(...) list for all executing states.
const ExecutingStatusesSQL = "'queued', 'preparing', 'running', 'parking', 'finalizing'"

func ParseSessionStatus(raw string) (SessionStatus, error) {
	switch SessionStatus(strings.ToLower(strings.TrimSpace(raw))) {
	case StatusQueued, StatusPreparing, StatusRunning, StatusParking, StatusParked,
		StatusFinalizing, StatusCompleted, StatusSkipped, StatusFailed,
		StatusTimedOut, StatusCancelled, StatusInterrupted:
		return SessionStatus(strings.ToLower(strings.TrimSpace(raw))), nil
	default:
		return "", InvalidInput(fmt.Sprintf("unknown session status '%s'", raw))
	}
}

func (s SessionStatus) IsExecuting() bool {
	switch s {
	case StatusQueued, StatusPreparing, StatusRunning, StatusParking, StatusFinalizing:
		return true
	default:
		return false
	}
}

func (s SessionStatus) IsParked() bool { return s == StatusParked }

func (s SessionStatus) IsTerminal() bool {
	switch s {
	case StatusCompleted, StatusSkipped, StatusFailed, StatusTimedOut, StatusCancelled, StatusInterrupted:
		return true
	default:
		return false
	}
}

func (s SessionStatus) IsResumable() bool {
	switch s {
	case StatusParked, StatusCompleted, StatusFailed, StatusTimedOut, StatusCancelled, StatusInterrupted:
		return true
	default:
		return false
	}
}

func (s SessionStatus) IsFailure() bool {
	return s == StatusFailed || s == StatusTimedOut
}

var validSessionTransitions = map[SessionStatus][]SessionStatus{
	StatusQueued:      {StatusPreparing, StatusRunning, StatusCancelled, StatusFailed, StatusInterrupted},
	StatusPreparing:   {StatusRunning, StatusSkipped, StatusCancelled, StatusFailed, StatusInterrupted},
	StatusRunning:     {StatusParking, StatusFinalizing, StatusCompleted, StatusFailed, StatusTimedOut, StatusCancelled, StatusInterrupted},
	StatusParking:     {StatusParked, StatusCancelled, StatusTimedOut, StatusFailed, StatusInterrupted},
	StatusParked:      {StatusQueued, StatusRunning, StatusCancelled, StatusFailed},
	StatusFinalizing:  {StatusCompleted, StatusFailed, StatusCancelled, StatusInterrupted},
	StatusCompleted:   {StatusQueued, StatusRunning},
	StatusFailed:      {StatusQueued, StatusRunning},
	StatusTimedOut:    {StatusQueued, StatusRunning},
	StatusCancelled:   {StatusQueued, StatusRunning},
	StatusInterrupted: {StatusQueued, StatusRunning},
}

// CanTransitionTo encodes the authoritative session transition table enforced by both
// session actors and SQLite CAS updates.
func (s SessionStatus) CanTransitionTo(next SessionStatus) bool {
	return slices.Contains(validSessionTransitions[s], next)
}

// TriggerKind records how a session was started.
type TriggerKind string

const (
	TriggerManual      TriggerKind = "manual"
	TriggerCalibration TriggerKind = "calibration"
	TriggerSchedule    TriggerKind = "schedule"
	TriggerOneShot     TriggerKind = "one_shot"
	TriggerTelegram    TriggerKind = "telegram"
	TriggerResume      TriggerKind = "resume"
	TriggerRetro       TriggerKind = "retro"
	TriggerHandoff     TriggerKind = "handoff"
	TriggerMessage     TriggerKind = "message"
)

func ParseTriggerKind(raw string) (TriggerKind, error) {
	switch TriggerKind(strings.ToLower(strings.TrimSpace(raw))) {
	case TriggerManual, TriggerCalibration, TriggerSchedule, TriggerOneShot,
		TriggerTelegram, TriggerResume, TriggerRetro, TriggerHandoff, TriggerMessage:
		return TriggerKind(strings.ToLower(strings.TrimSpace(raw))), nil
	default:
		return "", InvalidInput(fmt.Sprintf("unknown trigger kind '%s'", raw))
	}
}

func (t TriggerKind) HumanLabel() string {
	switch t {
	case TriggerManual:
		return "a manual run"
	case TriggerCalibration:
		return "a calibration run"
	case TriggerSchedule:
		return "its schedule"
	case TriggerOneShot:
		return "a one-off schedule"
	case TriggerTelegram:
		return "a Telegram message"
	case TriggerResume:
		return "a resumed session"
	case TriggerRetro:
		return "the retrospective"
	case TriggerHandoff:
		return "a handoff"
	case TriggerMessage:
		return "a message"
	default:
		return string(t)
	}
}

// ExecutionSnapshot freezes the execution policy captured when a session is created.
type ExecutionSnapshot struct {
	ReviewOnly      bool              `json:"review_only,omitempty"`
	Harness         HarnessKind       `json:"harness"`
	Model           *string           `json:"model"`
	Effort          *string           `json:"effort"`
	Repo            *string           `json:"repo"`
	WorkspacePolicy WorkspacePolicy   `json:"workspace_policy"`
	Delivery        DeliveryPolicy    `json:"delivery"`
	Permissions     PermissionMode    `json:"permissions"`
	MemoryAccess    MemoryAccess      `json:"memory_access,omitempty"`
	Notify          NotifyPolicy      `json:"notify"`
	PreCheck        *string           `json:"pre_check"`
	PostCheck       *string           `json:"post_check"`
	Secrets         []SecretKey       `json:"secrets"`
	Env             map[string]string `json:"env"`
	Guardrails      Guardrails        `json:"guardrails"`
	ExtraArgs       []string          `json:"extra_args"`
	HandoffMode     *HandoffMode      `json:"handoff_mode"`
	RoutineID       *RoutineID        `json:"routine_id,omitempty"`
	Capabilities    []AgentCapability `json:"capabilities"`
	Instructions    string            `json:"instructions"`
}

func SnapshotFromAgent(agent AgentDef, handoffMode *HandoffMode) ExecutionSnapshot {
	perms := agent.Meta.Permissions
	delivery := agent.Meta.Delivery
	ws := agent.Meta.Workspace
	caps := slices.Clone(agent.Meta.Capabilities)
	preCheck := cloneStrPtr(agent.Meta.PreCheck)
	postCheck := cloneStrPtr(agent.Meta.PostCheck)

	if handoffMode != nil && *handoffMode == HandoffAsk {
		perms = PermissionReadOnly
		delivery = DeliveryReport
		ws = WorkspaceReadonly
		caps = []AgentCapability{}
		preCheck = nil
		postCheck = nil
	}
	if caps == nil {
		caps = []AgentCapability{}
	}
	secrets := slices.Clone(agent.Meta.Secrets)
	if secrets == nil {
		secrets = []SecretKey{}
	}
	env := maps.Clone(agent.Meta.Env)
	if env == nil {
		env = map[string]string{}
	}
	extra := slices.Clone(agent.Meta.ExtraArgs)
	if extra == nil {
		extra = []string{}
	}

	return ExecutionSnapshot{
		Harness:         agent.Meta.Harness,
		Model:           cloneStrPtr(agent.Meta.Model),
		Effort:          cloneStrPtr(agent.Meta.Effort),
		Repo:            cloneStrPtr(agent.Meta.Repo),
		WorkspacePolicy: ws,
		Delivery:        delivery,
		Permissions:     perms,
		MemoryAccess:    MemoryReadWrite,
		Notify:          agent.Meta.Notify,
		PreCheck:        preCheck,
		PostCheck:       postCheck,
		Secrets:         secrets,
		Env:             env,
		Guardrails:      agent.Meta.Guardrails,
		ExtraArgs:       extra,
		HandoffMode:     handoffMode,
		Capabilities:    caps,
		Instructions:    agent.Instructions,
	}
}

func SnapshotFromRoutine(agent AgentDef, routine RoutineDef) ExecutionSnapshot {
	snap := SnapshotFromAgent(agent, nil)
	if routine.Meta.Permissions != nil {
		snap.Permissions = restrictPermissionMode(agent.Meta.Permissions, *routine.Meta.Permissions)
	}
	if routine.Meta.Memory != nil {
		snap.MemoryAccess = routine.Meta.Memory.Effective()
	}
	if routine.Meta.Model != nil {
		snap.Model = cloneStrPtr(routine.Meta.Model)
	}
	if routine.Meta.Effort != nil {
		snap.Effort = cloneStrPtr(routine.Meta.Effort)
	}
	if routine.Meta.Delivery != nil {
		snap.Delivery = *routine.Meta.Delivery
		if *routine.Meta.Delivery == DeliveryReport {
			snap.WorkspacePolicy = WorkspaceReadonly
		}
	}
	if routine.Meta.Notify != nil {
		snap.Notify = *routine.Meta.Notify
	}
	if routine.Meta.PreCheck != nil {
		snap.PreCheck = cloneStrPtr(routine.Meta.PreCheck)
	}
	snap.ReviewOnly = routine.Meta.ReviewOnly
	rid := routine.Meta.Name
	snap.RoutineID = &rid

	switch {
	case agent.Meta.Harness == HarnessScript || strings.TrimSpace(agent.Instructions) == "":
		snap.Instructions = routine.Instructions
	case strings.TrimSpace(routine.Instructions) == "":
		snap.Instructions = agent.Instructions
	default:
		snap.Instructions = fmt.Sprintf(
			"%s\n\n## Routine: %s\n%s",
			strings.TrimSpace(agent.Instructions),
			routine.Meta.Name,
			strings.TrimSpace(routine.Instructions),
		)
	}
	return snap
}

// IntersectedWith clamps snap against current so resuming can never restore revoked privileges.
func (s ExecutionSnapshot) IntersectedWith(current AgentDef) ExecutionSnapshot {
	eff := s
	eff.Permissions = restrictPermissionMode(s.Permissions, current.Meta.Permissions)
	eff.Capabilities = make([]AgentCapability, 0, len(s.Capabilities))
	for _, cap := range s.Capabilities {
		if slices.Contains(current.Meta.Capabilities, cap) {
			eff.Capabilities = append(eff.Capabilities, cap)
		}
	}
	eff.Secrets = make([]SecretKey, 0, len(s.Secrets))
	for _, key := range s.Secrets {
		if slices.Contains(current.Meta.Secrets, key) {
			eff.Secrets = append(eff.Secrets, key)
		}
	}
	return eff
}

func cloneStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// SessionRecord is one persisted session row in SQLite.
type SessionRecord struct {
	OutcomeDetail   string                `json:"outcome_detail,omitempty"`
	Outcome         SessionOutcome        `json:"outcome,omitempty"`
	ID              SessionID             `json:"id"`
	AgentID         AgentID               `json:"agent_id"`
	RoutineID       *RoutineID            `json:"routine_id"`
	ThreadID        *ThreadID             `json:"thread_id,omitempty"`
	Trigger         TriggerKind           `json:"trigger"`
	HandoffMode     *HandoffMode          `json:"handoff_mode"`
	Status          SessionStatus         `json:"status"`
	Snapshot        ExecutionSnapshot     `json:"snapshot"`
	Harness         HarnessKind           `json:"harness"`
	Model           *string               `json:"model"`
	NativeSessionID *string               `json:"native_session_id"`
	Workdir         string                `json:"workdir"`
	LaneBranch      *string               `json:"lane_branch"`
	WorkspaceMode   ResolvedWorkspaceMode `json:"workspace_mode"`
	PGID            *int32                `json:"pgid"`
	Prompt          string                `json:"prompt"`
	Summary         *string               `json:"summary"`
	Error           *string               `json:"error"`
	ExitCode        *int32                `json:"exit_code"`
	InputTokens     int64                 `json:"input_tokens"`
	OutputTokens    int64                 `json:"output_tokens"`
	CostUSD         *float64              `json:"cost_usd"`
	Turns           int64                 `json:"turns"`
	DurationMS      *int64                `json:"duration_ms"`
	PostCheckPassed *bool                 `json:"post_check_passed"`
	PRURL           *string               `json:"pr_url"`
	Rating          *int32                `json:"rating"`
	FeedbackNote    *string               `json:"feedback_note"`
	LogPath         string                `json:"log_path"`
	ReplyChannel    *string               `json:"reply_channel,omitempty"`
	CreatedAt       Timestamp             `json:"created_at"`
	StartedAt       *Timestamp            `json:"started_at"`
	FinishedAt      *Timestamp            `json:"finished_at"`
}

// UsageDelta carries normalized usage counters emitted by a harness parser.
type UsageDelta struct {
	InputTokens  int64    `json:"input_tokens"`
	OutputTokens int64    `json:"output_tokens"`
	CostUSD      *float64 `json:"cost_usd"`
	Turns        int64    `json:"turns"`
}

// SessionEventType identifies the tagged variant of SessionEventKind.
type SessionEventType string

const (
	EventUser           SessionEventType = "user"
	EventResume         SessionEventType = "resume"
	EventAnswer         SessionEventType = "answer"
	EventTrigger        SessionEventType = "trigger"
	EventBriefing       SessionEventType = "briefing"
	EventAssistant      SessionEventType = "assistant"
	EventAssistantDelta SessionEventType = "assistant_delta"
	EventResult         SessionEventType = "result"
	EventTool           SessionEventType = "tool"
	EventToolResult     SessionEventType = "tool_result"
	EventCompaction     SessionEventType = "compaction"
	EventMemory         SessionEventType = "memory"
	EventPreCheck       SessionEventType = "pre_check"
	EventPostCheck      SessionEventType = "post_check"
	EventWorkspace      SessionEventType = "workspace"
	EventWarning        SessionEventType = "warning"
	EventError          SessionEventType = "error"
	EventStdout         SessionEventType = "stdout"
	EventStderr         SessionEventType = "stderr"
)

// SessionEventKind encodes the internally-tagged JSON stored in session_events.event_json.
type SessionEventKind struct {
	Kind            SessionEventType `json:"kind"`
	Text            string           `json:"text,omitempty"`
	Prompt          string           `json:"prompt,omitempty"`
	Output          string           `json:"output,omitempty"`
	Trigger         string           `json:"trigger,omitempty"`
	QuestionID      QuestionID       `json:"question_id,omitempty"`
	Question        string           `json:"question,omitempty"`
	Answer          string           `json:"answer,omitempty"`
	Summary         string           `json:"summary,omitempty"`
	CarriedMessages int              `json:"carried_messages,omitempty"`
	Running         []SessionID      `json:"running,omitempty"`
	MemoryFiles     []string         `json:"memory_files,omitempty"`
	ResetReason     *string          `json:"reset_reason,omitempty"`
	ID              *string          `json:"id,omitempty"`
	Name            string           `json:"name,omitempty"`
	Input           json.RawMessage  `json:"input,omitempty"`
	ToolUseID       *string          `json:"tool_use_id,omitempty"`
	IsError         bool             `json:"is_error,omitempty"`
	Chars           int              `json:"chars,omitempty"`
	PreTokens       *int64           `json:"pre_tokens,omitempty"`
	Path            string           `json:"path,omitempty"`
}

func (k SessionEventKind) IsEphemeralDelta() bool {
	return k.Kind == EventAssistantDelta
}

// MarshalJSON emits the exact Rust serde tagged representation for SQLite v6 and JS dashboard parity.
func (k SessionEventKind) MarshalJSON() ([]byte, error) {
	switch k.Kind {
	case EventUser, EventResume, EventAssistant, EventAssistantDelta, EventResult,
		EventWorkspace, EventWarning, EventError, EventStdout, EventStderr:
		return json.Marshal(struct {
			Kind SessionEventType `json:"kind"`
			Text string           `json:"text"`
		}{k.Kind, k.Text})
	case EventAnswer:
		return json.Marshal(struct {
			Kind       SessionEventType `json:"kind"`
			QuestionID QuestionID       `json:"question_id"`
			Question   string           `json:"question"`
			Answer     string           `json:"answer"`
		}{k.Kind, k.QuestionID, k.Question, k.Answer})
	case EventTrigger:
		return json.Marshal(struct {
			Kind    SessionEventType `json:"kind"`
			Trigger string           `json:"trigger"`
			Prompt  string           `json:"prompt"`
		}{k.Kind, k.Trigger, k.Prompt})
	case EventBriefing:
		running := k.Running
		if running == nil {
			running = []SessionID{}
		}
		memFiles := k.MemoryFiles
		if memFiles == nil {
			memFiles = []string{}
		}
		return json.Marshal(struct {
			Kind            SessionEventType `json:"kind"`
			Summary         string           `json:"summary"`
			CarriedMessages int              `json:"carried_messages"`
			Running         []SessionID      `json:"running"`
			MemoryFiles     []string         `json:"memory_files"`
			ResetReason     *string          `json:"reset_reason"`
		}{k.Kind, k.Summary, k.CarriedMessages, running, memFiles, k.ResetReason})
	case EventTool:
		var inp any
		if len(k.Input) > 0 && string(k.Input) != "null" {
			inp = k.Input
		}
		return json.Marshal(struct {
			Kind  SessionEventType `json:"kind"`
			ID    *string          `json:"id"`
			Name  string           `json:"name"`
			Input any              `json:"input"`
		}{k.Kind, k.ID, k.Name, inp})
	case EventToolResult:
		return json.Marshal(struct {
			Kind      SessionEventType `json:"kind"`
			ToolUseID *string          `json:"tool_use_id"`
			Text      string           `json:"text"`
			IsError   bool             `json:"is_error"`
			Chars     int              `json:"chars"`
		}{k.Kind, k.ToolUseID, k.Text, k.IsError, k.Chars})
	case EventCompaction:
		return json.Marshal(struct {
			Kind      SessionEventType `json:"kind"`
			Trigger   string           `json:"trigger"`
			PreTokens *int64           `json:"pre_tokens"`
		}{k.Kind, k.Trigger, k.PreTokens})
	case EventMemory:
		return json.Marshal(struct {
			Kind SessionEventType `json:"kind"`
			Path string           `json:"path"`
			Text string           `json:"text"`
		}{k.Kind, k.Path, k.Text})
	case EventPreCheck, EventPostCheck:
		return json.Marshal(struct {
			Kind   SessionEventType `json:"kind"`
			Output string           `json:"output"`
		}{k.Kind, k.Output})
	default:
		type rawEvent SessionEventKind
		return json.Marshal(rawEvent(k))
	}
}

// SessionEvent is one persisted timeline row in session_events.
type SessionEvent struct {
	ID        int64            `json:"id"`
	SessionID SessionID        `json:"session_id"`
	Seq       int64            `json:"seq"`
	Event     SessionEventKind `json:"event"`
	CreatedAt Timestamp        `json:"created_at"`
}
