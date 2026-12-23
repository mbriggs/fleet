package api

import (
	"encoding/json"

	"github.com/mbriggs/fleet/internal/daemon"
	"github.com/mbriggs/fleet/internal/fleet"
)

// ErrorResponse is the standard JSON error payload returned on non-2xx responses.
type ErrorResponse struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

type HealthResponse struct {
	Version             string                    `json:"version"`
	DashboardURL        string                    `json:"dashboard_url"`
	AgentsCount         int                       `json:"agents_count"`
	RunningSessions     int                       `json:"running_sessions"`
	ParkedSessions      int                       `json:"parked_sessions"`
	PendingQuestions    int                       `json:"pending_questions"`
	StartedAt           *fleet.Timestamp          `json:"started_at"`
	UptimeSecs          uint64                    `json:"uptime_secs"`
	InterruptedOnBoot   int                       `json:"interrupted_on_boot"`
	TrippedCircuits     int                       `json:"tripped_circuits"`
	FailedNotifications int                       `json:"failed_notifications"`
	Telegram            fleet.TelegramHealthState `json:"telegram"`
	Scheduler           fleet.SchedulerHealth     `json:"scheduler"`
	OpsWatchdog         *fleet.OpsWatchdogState   `json:"ops_watchdog"`
	OpsChecks           []fleet.OpsCheck          `json:"ops_checks"`
	// MacOSNotifications says that Fleet itself shows alerts on this Mac, so an app needn't.
	MacOSNotifications bool `json:"macos_notifications"`
}

type AuthNonceResponse struct {
	Nonce string `json:"nonce"`
}

type DoctorCheckItem struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

type DoctorResponse struct {
	Path   string            `json:"path"`
	Checks []DoctorCheckItem `json:"checks"`
}

type RoutineSummaryDTO struct {
	Name                fleet.RoutineID       `json:"name"`
	Description         string                `json:"description"`
	Schedule            *string               `json:"schedule"`
	Model               *string               `json:"model"`
	Delivery            *fleet.DeliveryPolicy `json:"delivery"`
	NextRunAt           *fleet.Timestamp      `json:"next_run_at"`
	Paused              bool                  `json:"paused"`
	CircuitTripped      bool                  `json:"circuit_tripped"`
	ConsecutiveFailures uint32                `json:"consecutive_failures"`
}

type AgentSummaryDTO struct {
	AvatarVersion       *string              `json:"avatar_version,omitempty"`
	Name                fleet.AgentID        `json:"name"`
	Kind                fleet.AgentKind      `json:"kind"`
	Description         string               `json:"description"`
	Harness             fleet.HarnessKind    `json:"harness"`
	Model               *string              `json:"model"`
	NextRunAt           *fleet.Timestamp     `json:"next_run_at"`
	Paused              bool                 `json:"paused"`
	CircuitTripped      bool                 `json:"circuit_tripped"`
	ConsecutiveFailures uint32               `json:"consecutive_failures"`
	RepoPath            *string              `json:"repo_path"`
	Delivery            fleet.DeliveryPolicy `json:"delivery"`
	HandoffDefault      *fleet.HandoffMode   `json:"handoff_default"`
	Routines            []RoutineSummaryDTO  `json:"routines"`
	Running             int                  `json:"running"`
	Waiting             int                  `json:"waiting"`
	LastOutcome         fleet.SessionOutcome `json:"last_outcome,omitempty"`
	LastStatus          *fleet.SessionStatus `json:"last_status"`
	LastActivityAt      *fleet.Timestamp     `json:"last_activity_at"`
	LastLine            *fleet.LastLine      `json:"last_line"`
	NotesPath           fleet.RelMemoryPath  `json:"notes_path"`
}

type AgentDetailDTO struct {
	Agent       AgentSummaryDTO              `json:"agent"`
	Guardrails  fleet.Guardrails             `json:"guardrails"`
	Calibration *fleet.CalibrationSuggestion `json:"calibration"`
	OneShots    []fleet.OneShotSchedule      `json:"one_shots"`
	Sessions    []SessionSummaryDTO          `json:"sessions"`
}

type SessionSummaryDTO struct {
	OutcomeDetail   string                      `json:"outcome_detail,omitempty"`
	Outcome         fleet.SessionOutcome        `json:"outcome,omitempty"`
	ID              fleet.SessionID             `json:"id"`
	AgentID         fleet.AgentID               `json:"agent_id"`
	RoutineID       *fleet.RoutineID            `json:"routine_id"`
	ThreadID        *fleet.ThreadID             `json:"thread_id,omitempty"`
	Trigger         fleet.TriggerKind           `json:"trigger"`
	HandoffMode     *fleet.HandoffMode          `json:"handoff_mode"`
	Status          fleet.SessionStatus         `json:"status"`
	Harness         fleet.HarnessKind           `json:"harness"`
	Model           *string                     `json:"model"`
	NativeSessionID *string                     `json:"native_session_id"`
	Workdir         string                      `json:"workdir"`
	LaneBranch      *string                     `json:"lane_branch"`
	WorkspaceMode   fleet.ResolvedWorkspaceMode `json:"workspace_mode"`
	Summary         *string                     `json:"summary"`
	Error           *string                     `json:"error"`
	ExitCode        *int32                      `json:"exit_code"`
	InputTokens     int64                       `json:"input_tokens"`
	OutputTokens    int64                       `json:"output_tokens"`
	CostUSD         *float64                    `json:"cost_usd"`
	Turns           int64                       `json:"turns"`
	DurationMS      *int64                      `json:"duration_ms"`
	PostCheckPassed *bool                       `json:"post_check_passed"`
	PRURL           *string                     `json:"pr_url"`
	Rating          *int32                      `json:"rating"`
	FeedbackNote    *string                     `json:"feedback_note"`
	CreatedAt       fleet.Timestamp             `json:"created_at"`
	StartedAt       *fleet.Timestamp            `json:"started_at"`
	FinishedAt      *fleet.Timestamp            `json:"finished_at"`
}

type SessionEventDTO struct {
	ID          int64           `json:"id"`
	Seq         int64           `json:"seq"`
	Kind        string          `json:"kind"`
	Text        *string         `json:"text"`
	PayloadJSON *string         `json:"payload_json"`
	CreatedAt   fleet.Timestamp `json:"created_at"`
}

// QuestionDTO intentionally omits external_id so Telegram message IDs never leak onto the wire.
type QuestionDTO struct {
	ID         fleet.QuestionID     `json:"id"`
	SessionID  *fleet.SessionID     `json:"session_id"`
	AgentID    *fleet.AgentID       `json:"agent_id"`
	Status     fleet.QuestionStatus `json:"status"`
	Body       string               `json:"body"`
	Options    []string             `json:"options"`
	Answer     *string              `json:"answer"`
	CreatedAt  fleet.Timestamp      `json:"created_at"`
	AnsweredAt *fleet.Timestamp     `json:"answered_at"`
}

// NotificationDTO intentionally omits external_id so Telegram message IDs never leak onto the wire.
type NotificationDTO struct {
	ID             fleet.NotificationID     `json:"id"`
	SessionID      *fleet.SessionID         `json:"session_id"`
	AgentID        *fleet.AgentID           `json:"agent_id"`
	Source         fleet.NotificationSource `json:"source"`
	DeliveryStatus fleet.DeliveryStatus     `json:"delivery_status"`
	DeliveryError  *string                  `json:"delivery_error"`
	Body           string                   `json:"body"`
	CreatedAt      fleet.Timestamp          `json:"created_at"`
}

type ConversationSessionDTO struct {
	Session       SessionSummaryDTO `json:"session"`
	Events        []SessionEventDTO `json:"events"`
	Questions     []QuestionDTO     `json:"questions"`
	Notifications []NotificationDTO `json:"notifications"`
}

type SessionDetailResponse struct {
	Session   SessionSummaryDTO      `json:"session"`
	Events    []SessionEventDTO      `json:"events"`
	Artifacts []fleet.ArtifactRecord `json:"artifacts"`
}

type RawLogResponse struct {
	Raw       string `json:"raw"`
	LogPath   string `json:"log_path"`
	Truncated bool   `json:"truncated"`
}

// DefinitionDTO is a definition file taken apart, so a client can edit it without reading YAML.
type DefinitionDTO[Meta fleet.AgentMeta | fleet.RoutineMeta] struct {
	Settings             Meta           `json:"settings"`
	Instructions         string         `json:"instructions"`
	InstructionsRevision fleet.Revision `json:"instructions_revision"`
}

func toDefinitionDTO[Meta fleet.AgentMeta | fleet.RoutineMeta](settings Meta, instructions string) *DefinitionDTO[Meta] {
	return &DefinitionDTO[Meta]{Settings: settings, Instructions: instructions, InstructionsRevision: fleet.RevisionOf(instructions)}
}

func ToAgentSource(path, content string) AgentSourceResponse {
	out := AgentSourceResponse{Path: path, Content: content, Revision: fleet.RevisionOf(content)}
	if def, err := fleet.ParseAgentMarkdown(content, path); err == nil {
		out.Definition = toDefinitionDTO(def.Meta, def.Instructions)
	}
	return out
}

func ToRoutineSource(path, content string) RoutineSourceResponse {
	out := RoutineSourceResponse{Path: path, Content: content, Revision: fleet.RevisionOf(content)}
	if def, err := fleet.ParseRoutineMarkdown(content, path); err == nil {
		out.Definition = toDefinitionDTO(def.Meta, def.Instructions)
	}
	return out
}

type AgentSourceResponse struct {
	Path     string         `json:"path"`
	Content  string         `json:"content"`
	Revision fleet.Revision `json:"revision"`
	// Absent when the file can't be read as a definition.
	Definition *DefinitionDTO[fleet.AgentMeta] `json:"definition,omitempty"`
}

type RoutineSourceResponse struct {
	Path     string         `json:"path"`
	Content  string         `json:"content"`
	Revision fleet.Revision `json:"revision"`
	// Absent when the file can't be read as a definition.
	Definition *DefinitionDTO[fleet.RoutineMeta] `json:"definition,omitempty"`
}

// --- Request & mutation response bodies ---

type CreateRoutineRequest struct {
	Name         fleet.RoutineID       `json:"name"`
	Template     fleet.RoutineTemplate `json:"template,omitempty"`
	Schedule     *string               `json:"schedule,omitempty"`
	Description  *string               `json:"description,omitempty"`
	Instructions *string               `json:"instructions,omitempty"`
}

type UpdateRoutineSourceRequest struct {
	Content string `json:"content"`
	// Refuses the save when the file no longer has this revision. Empty means it must not exist.
	ExpectedRevision *fleet.Revision `json:"expected_revision,omitempty"`
}

type CreateAgentRequest struct {
	Name        fleet.AgentID          `json:"name"`
	Template    fleet.AgentTemplate    `json:"template,omitempty"`
	Harness     *fleet.HarnessKind     `json:"harness,omitempty"`
	Repo        *string                `json:"repo,omitempty"`
	Description *string                `json:"description,omitempty"`
	Workspace   *fleet.WorkspacePolicy `json:"workspace,omitempty"`
	Delivery    *fleet.DeliveryPolicy  `json:"delivery,omitempty"`
	PostCheck   *string                `json:"post_check,omitempty"`
}

type UpdateAgentSourceRequest struct {
	Content string `json:"content"`
	// Refuses the save when the file no longer has this revision. Empty means it must not exist.
	ExpectedRevision *fleet.Revision `json:"expected_revision,omitempty"`
}

type TriggerAgentRequest struct {
	Trigger        *fleet.TriggerKind `json:"trigger,omitempty"`
	PromptOverride *string            `json:"prompt_override,omitempty"`
	Wait           bool               `json:"wait,omitempty"`
}

type SendMessageRequest struct {
	Text string             `json:"text"`
	Mode *fleet.HandoffMode `json:"mode,omitempty"`
	Wait bool               `json:"wait,omitempty"`
}

type SendMessageResponse struct {
	SessionID fleet.SessionID   `json:"session_id"`
	Session   SessionSummaryDTO `json:"session"`
}

type ResumeSessionRequest struct {
	Prompt string `json:"prompt"`
	Wait   bool   `json:"wait,omitempty"`
}

type RateSessionRequest struct {
	Rating int32   `json:"rating"`
	Note   *string `json:"note,omitempty"`
}

type AskRequest struct {
	Body     string   `json:"body"`
	Options  []string `json:"options,omitempty"`
	WaitSecs *uint64  `json:"wait_secs,omitempty"`
}

type NotifyRequest struct {
	Body    string         `json:"body"`
	AgentID *fleet.AgentID `json:"agent_id,omitempty"`
}

type AnswerQuestionRequest struct {
	Answer string `json:"answer"`
}

type AnswerQuestionResponse struct {
	Question         QuestionDTO      `json:"question"`
	ResumedSessionID *fleet.SessionID `json:"resumed_session_id"`
}

type RecordMetricRequest struct {
	AgentID *fleet.AgentID  `json:"agent_id,omitempty"`
	Name    string          `json:"name"`
	Value   float64         `json:"value"`
	Unit    *string         `json:"unit,omitempty"`
	Tags    json.RawMessage `json:"tags,omitempty"`
}

type AddArtifactRequest struct {
	Kind     string  `json:"kind"`
	Label    string  `json:"label"`
	Location string  `json:"location"`
	Thread   *string `json:"thread,omitempty"`
}

type WriteSummaryRequest struct {
	Body string `json:"body"`
	// Update puts the text in the latest summary instead of starting today's.
	Update bool `json:"update,omitempty"`
}

type AddScheduleRequest struct {
	AgentID        fleet.AgentID    `json:"agent_id"`
	RoutineID      *fleet.RoutineID `json:"routine_id,omitempty"`
	RunAt          fleet.Timestamp  `json:"run_at"`
	PromptOverride *string          `json:"prompt_override,omitempty"`
}

type CancelScheduleResponse struct {
	ID        fleet.OneShotID `json:"id"`
	Cancelled bool            `json:"cancelled"`
}

type MemoryFileResponse struct {
	Path     fleet.RelMemoryPath `json:"path"`
	Content  string              `json:"content"`
	Revision fleet.Revision      `json:"revision"`
}

type WriteMemoryRequest struct {
	Path    fleet.RelMemoryPath `json:"path"`
	Content string              `json:"content"`
	// Refuses the save when the file no longer has this revision. Empty means it must not exist.
	ExpectedRevision *fleet.Revision `json:"expected_revision,omitempty"`
}

type AppendMemoryRequest struct {
	Target fleet.MemoryTarget `json:"target"`
	Note   string             `json:"note"`
}

type AppendMemoryResponse struct {
	Path fleet.RelMemoryPath `json:"path"`
}

// --- Projections ---

func ToRoutineSummaryDTO(r daemon.RoutineSummary) RoutineSummaryDTO {
	return RoutineSummaryDTO{
		Name:                r.Routine.Meta.Name,
		Description:         r.Routine.Meta.Description,
		Schedule:            r.Routine.Meta.Schedule,
		Model:               r.Routine.Meta.Model,
		Delivery:            r.Routine.Meta.Delivery,
		NextRunAt:           r.NextRunAt,
		Paused:              r.Runtime.ScheduleState.IsPaused(),
		CircuitTripped:      r.Runtime.ScheduleState.IsCircuitTripped(),
		ConsecutiveFailures: r.Runtime.ScheduleState.ConsecutiveFailures,
	}
}

func ToAgentSummaryDTO(s daemon.AgentSummary) AgentSummaryDTO {
	routines := make([]RoutineSummaryDTO, len(s.Routines))
	for i, r := range s.Routines {
		routines[i] = ToRoutineSummaryDTO(r)
	}
	return AgentSummaryDTO{
		AvatarVersion:       s.Agent.AvatarVersion,
		Name:                s.Agent.Meta.Name,
		Kind:                s.Kind,
		Description:         s.Agent.Meta.Description,
		Harness:             s.Agent.Meta.Harness,
		Model:               s.Agent.Meta.Model,
		NextRunAt:           s.NextRunAt,
		Paused:              s.Runtime.ScheduleState.IsPaused(),
		CircuitTripped:      s.Runtime.ScheduleState.IsCircuitTripped(),
		ConsecutiveFailures: s.Runtime.ScheduleState.ConsecutiveFailures,
		RepoPath:            s.Agent.Meta.Repo,
		Delivery:            s.Agent.Meta.Delivery,
		HandoffDefault:      s.Agent.Meta.HandoffDefault,
		Routines:            routines,
		Running:             s.Running,
		Waiting:             s.Waiting,
		LastStatus:          s.LastStatus,
		LastOutcome:         s.LastOutcome,
		LastActivityAt:      s.LastActivityAt,
		LastLine:            s.LastLine,
		NotesPath:           s.NotesPath,
	}
}

func ToSessionSummaryDTO(s fleet.SessionRecord) SessionSummaryDTO {
	return SessionSummaryDTO{
		ID:              s.ID,
		AgentID:         s.AgentID,
		RoutineID:       s.RoutineID,
		ThreadID:        s.ThreadID,
		Trigger:         s.Trigger,
		HandoffMode:     s.HandoffMode,
		Status:          s.Status,
		Harness:         s.Harness,
		Model:           s.Model,
		NativeSessionID: s.NativeSessionID,
		Workdir:         s.Workdir,
		LaneBranch:      s.LaneBranch,
		WorkspaceMode:   s.WorkspaceMode,
		Summary:         s.Summary,
		Error:           s.Error,
		ExitCode:        s.ExitCode,
		InputTokens:     s.InputTokens,
		OutputTokens:    s.OutputTokens,
		CostUSD:         s.CostUSD,
		Turns:           s.Turns,
		DurationMS:      s.DurationMS,
		PostCheckPassed: s.PostCheckPassed,
		PRURL:           s.PRURL,
		Outcome:         s.Outcome,
		OutcomeDetail:   s.OutcomeDetail,
		Rating:          s.Rating,
		FeedbackNote:    s.FeedbackNote,
		CreatedAt:       s.CreatedAt,
		StartedAt:       s.StartedAt,
		FinishedAt:      s.FinishedAt,
	}
}

func ToQuestionDTO(q fleet.QuestionRecord) QuestionDTO {
	opts := q.Options
	if opts == nil {
		opts = []string{}
	}
	return QuestionDTO{
		ID:         q.ID,
		SessionID:  q.SessionID,
		AgentID:    q.AgentID,
		Status:     q.Status,
		Body:       q.Body,
		Options:    opts,
		Answer:     q.Answer,
		CreatedAt:  q.CreatedAt,
		AnsweredAt: q.AnsweredAt,
	}
}

func ToNotificationDTO(n fleet.NotificationRecord) NotificationDTO {
	return NotificationDTO{
		ID:             n.ID,
		SessionID:      n.SessionID,
		AgentID:        n.AgentID,
		Source:         n.Source,
		DeliveryStatus: n.DeliveryStatus,
		DeliveryError:  n.DeliveryError,
		Body:           n.Body,
		CreatedAt:      n.CreatedAt,
	}
}

func ToSessionEventDTO(ev fleet.SessionEvent) SessionEventDTO {
	kind, text, payload := projectEventKind(ev.Event)
	return SessionEventDTO{
		ID:          ev.ID,
		Seq:         ev.Seq,
		Kind:        kind,
		Text:        text,
		PayloadJSON: payload,
		CreatedAt:   ev.CreatedAt,
	}
}

func projectEventKind(k fleet.SessionEventKind) (kind string, text *string, payloadJSON *string) {
	str := func(s string) *string { return &s }
	jsonPtr := func(v any) *string {
		b, err := json.Marshal(v)
		if err != nil {
			return nil
		}
		s := string(b)
		return &s
	}

	switch k.Kind {
	case fleet.EventUser, fleet.EventResume, fleet.EventAssistant, fleet.EventAssistantDelta,
		fleet.EventResult, fleet.EventWorkspace, fleet.EventWarning, fleet.EventError,
		fleet.EventStdout, fleet.EventStderr:
		return string(k.Kind), str(k.Text), nil
	case fleet.EventPreCheck, fleet.EventPostCheck:
		return string(k.Kind), str(k.Output), nil
	case fleet.EventAnswer:
		return "answer", str(k.Answer), jsonPtr(map[string]any{
			"question_id": k.QuestionID,
			"question":    k.Question,
		})
	case fleet.EventTrigger:
		return "trigger", str(k.Prompt), jsonPtr(map[string]any{
			"trigger": k.Trigger,
		})
	case fleet.EventBriefing:
		running := k.Running
		if running == nil {
			running = []fleet.SessionID{}
		}
		memFiles := k.MemoryFiles
		if memFiles == nil {
			memFiles = []string{}
		}
		return "briefing", str(k.Summary), jsonPtr(map[string]any{
			"carried_messages": k.CarriedMessages,
			"running":          running,
			"memory_files":     memFiles,
			"reset_reason":     k.ResetReason,
		})
	case fleet.EventTool:
		var inp any
		if len(k.Input) > 0 && string(k.Input) != "null" {
			inp = k.Input
		}
		return "tool", str(k.Name), jsonPtr(map[string]any{
			"id":    k.ID,
			"name":  k.Name,
			"input": inp,
		})
	case fleet.EventToolResult:
		return "tool_result", str(k.Text), jsonPtr(map[string]any{
			"tool_use_id": k.ToolUseID,
			"is_error":    k.IsError,
			"chars":       k.Chars,
		})
	case fleet.EventCompaction:
		return "compaction", str("Context compacted"), jsonPtr(map[string]any{
			"trigger":    k.Trigger,
			"pre_tokens": k.PreTokens,
		})
	case fleet.EventMemory:
		return "memory", str(k.Text), jsonPtr(map[string]any{
			"path": k.Path,
		})
	default:
		return string(k.Kind), str(k.Text), nil
	}
}

type ReportDTO = fleet.Report
type WorkItemDTO = fleet.WorkItem
type ResolveWorkRequest struct {
	Revision int64         `json:"revision,omitempty"`
	Agent    fleet.AgentID `json:"agent"`
	fleet.Report
}

type ThreadSummaryDTO = fleet.ThreadSummary
type ThreadPostDTO = fleet.ThreadPost

type ThreadDetailDTO struct {
	Thread           fleet.ThreadSummary    `json:"thread"`
	Posts            []fleet.ThreadPost     `json:"posts"`
	Sessions         []SessionSummaryDTO    `json:"sessions"`
	Artifacts        []fleet.ArtifactRecord `json:"artifacts"`
	PendingQuestions []QuestionDTO          `json:"pending_questions"`
	Settled          []QuestionDTO          `json:"settled_questions"`
	Origin           *ThreadOriginDTO       `json:"origin"`
}

// ThreadOriginDTO is the run that opened a thread, and what it was told to do.
type ThreadOriginDTO struct {
	SessionID fleet.SessionID   `json:"session_id"`
	AgentID   fleet.AgentID     `json:"agent_id"`
	RoutineID *fleet.RoutineID  `json:"routine_id"`
	Trigger   fleet.TriggerKind `json:"trigger"`
	Prompt    string            `json:"prompt"`
	CreatedAt fleet.Timestamp   `json:"created_at"`
}

type StartThreadRequest struct {
	AgentID fleet.AgentID      `json:"agent_id"`
	Key     *string            `json:"key,omitempty"`
	Title   string             `json:"title,omitempty"`
	Body    string             `json:"body"`
	Mode    *fleet.HandoffMode `json:"mode,omitempty"`
}

type StartThreadResponse struct {
	Thread  fleet.ThreadRecord `json:"thread"`
	Session SessionSummaryDTO  `json:"session"`
}

type ReplyThreadRequest struct {
	Body string             `json:"body"`
	Mode *fleet.HandoffMode `json:"mode,omitempty"`
}

type ReplyThreadResponse struct {
	Post    fleet.ThreadPost  `json:"post"`
	Session SessionSummaryDTO `json:"session"`
}

type ResolveThreadRequest struct {
	Disposition fleet.ThreadDisposition `json:"disposition"`
	Reason      string                  `json:"reason"`
	Revision    int64                   `json:"revision,omitempty"`
}

type ResolveThreadResponse struct {
	Thread fleet.ThreadRecord `json:"thread"`
	Post   fleet.ThreadPost   `json:"post"`
}

func ToThreadDetailDTO(d daemon.ThreadDetail) ThreadDetailDTO {
	sessions := make([]SessionSummaryDTO, len(d.Sessions))
	for i, s := range d.Sessions {
		sessions[i] = ToSessionSummaryDTO(s)
	}
	questions := make([]QuestionDTO, len(d.PendingQuestions))
	for i, q := range d.PendingQuestions {
		questions[i] = ToQuestionDTO(q)
	}
	settled := make([]QuestionDTO, len(d.Settled))
	for i, q := range d.Settled {
		settled[i] = ToQuestionDTO(q)
	}
	var origin *ThreadOriginDTO
	if o := d.Origin; o != nil {
		origin = &ThreadOriginDTO{SessionID: o.ID, AgentID: o.AgentID, RoutineID: o.RoutineID, Trigger: o.Trigger, Prompt: o.Prompt, CreatedAt: o.CreatedAt}
	}
	posts := d.Posts
	if posts == nil {
		posts = []fleet.ThreadPost{}
	}
	arts := d.Artifacts
	if arts == nil {
		arts = []fleet.ArtifactRecord{}
	}
	return ThreadDetailDTO{
		Thread:           d.Thread,
		Posts:            posts,
		Sessions:         sessions,
		Artifacts:        arts,
		PendingQuestions: questions,
		Settled:          settled,
		Origin:           origin,
	}
}
