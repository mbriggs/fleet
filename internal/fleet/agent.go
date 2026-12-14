package fleet

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

const (
	Version                  = "0.2.0"
	AvatarSize               = 160
	AvatarBytes              = AvatarSize * AvatarSize * 4
	MaxAgentFileBytes        = 256 * 1024
	MaxFrontmatterBytes      = 64 * 1024
	MaxTimeoutSecs           = 86_400
	MaxAskParkGraceSecs      = 3_600
	DefaultTimeoutSecs       = 1_800
	DefaultMaxConsecFailures = 3
	DefaultAskParkGraceSecs  = 120
)

// HarnessKind selects the CLI harness used to execute an agent.
type HarnessKind string

const (
	HarnessClaude HarnessKind = "claude"
	HarnessCodex  HarnessKind = "codex"
	HarnessAgy    HarnessKind = "agy"
	HarnessScript HarnessKind = "script"
)

func ParseHarnessKind(raw string) (HarnessKind, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "claude":
		return HarnessClaude, nil
	case "codex":
		return HarnessCodex, nil
	case "agy", "antigravity":
		return HarnessAgy, nil
	case "script", "sh":
		return HarnessScript, nil
	default:
		return "", InvalidInput(fmt.Sprintf("unknown harness '%s'", raw))
	}
}

// HarnessCapabilities declares static features supported by a harness.
type HarnessCapabilities struct {
	SupportsModel           bool
	SupportsEffort          bool
	SupportsBudgetUSD       bool
	SupportsNativeResume    bool
	SupportsStructuredTools bool
}

func (h HarnessKind) Capabilities() HarnessCapabilities {
	switch h {
	case HarnessClaude:
		return HarnessCapabilities{true, true, true, true, true}
	case HarnessCodex:
		return HarnessCapabilities{true, false, false, true, true}
	case HarnessAgy:
		return HarnessCapabilities{true, true, false, true, true}
	case HarnessScript:
		return HarnessCapabilities{false, false, false, false, true}
	default:
		return HarnessCapabilities{}
	}
}

func (h *HarnessKind) UnmarshalText(text []byte) error {
	parsed, err := ParseHarnessKind(string(text))
	if err != nil {
		return err
	}
	*h = parsed
	return nil
}

// WorkspacePolicy controls git workspace isolation for a repo-backed agent.
type WorkspacePolicy string

const (
	WorkspaceAuto     WorkspacePolicy = "auto"
	WorkspaceLane     WorkspacePolicy = "lane"
	WorkspaceMain     WorkspacePolicy = "main"
	WorkspaceReadonly WorkspacePolicy = "readonly"
)

func ParseWorkspacePolicy(raw string) (WorkspacePolicy, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "auto":
		return WorkspaceAuto, nil
	case "lane":
		return WorkspaceLane, nil
	case "main", "shared":
		return WorkspaceMain, nil
	case "readonly", "ro":
		return WorkspaceReadonly, nil
	default:
		return "", InvalidInput(fmt.Sprintf("unknown workspace policy '%s'", raw))
	}
}

func (w *WorkspacePolicy) UnmarshalText(text []byte) error {
	parsed, err := ParseWorkspacePolicy(string(text))
	if err != nil {
		return err
	}
	*w = parsed
	return nil
}

// ResolvedWorkspaceMode is the concrete mode after resolving WorkspaceAuto.
type ResolvedWorkspaceMode string

const (
	ResolvedLane     ResolvedWorkspaceMode = "lane"
	ResolvedMain     ResolvedWorkspaceMode = "main"
	ResolvedReadonly ResolvedWorkspaceMode = "readonly"
)

func ParseResolvedWorkspaceMode(raw string) (ResolvedWorkspaceMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "lane":
		return ResolvedLane, nil
	case "main":
		return ResolvedMain, nil
	case "readonly":
		return ResolvedReadonly, nil
	default:
		return "", InvalidInput(fmt.Sprintf("unknown resolved workspace mode '%s'", raw))
	}
}

// WorktreeSupport indicates whether the target repository provides a bin/worktree script.
type WorktreeSupport uint8

const (
	WorktreeUnavailable WorktreeSupport = iota
	WorktreeAvailable
)

// ResolveWorkspaceMode resolves WorkspaceAuto deterministically.
func ResolveWorkspaceMode(policy WorkspacePolicy, delivery DeliveryPolicy, worktree WorktreeSupport) ResolvedWorkspaceMode {
	switch policy {
	case WorkspaceLane:
		return ResolvedLane
	case WorkspaceMain:
		return ResolvedMain
	case WorkspaceReadonly:
		return ResolvedReadonly
	default:
		if delivery == DeliveryReport || (delivery == DeliveryPR && worktree == WorktreeUnavailable) {
			return ResolvedReadonly
		}
		if worktree == WorktreeAvailable {
			return ResolvedLane
		}
		return ResolvedMain
	}
}

// DeliveryPolicy describes how an agent lands changes.
type DeliveryPolicy string

const (
	DeliveryPR     DeliveryPolicy = "pr"
	DeliveryMain   DeliveryPolicy = "main"
	DeliveryReport DeliveryPolicy = "report"
)

func ParseDeliveryPolicy(raw string) (DeliveryPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "pr":
		return DeliveryPR, nil
	case "main":
		return DeliveryMain, nil
	case "report":
		return DeliveryReport, nil
	default:
		return "", InvalidInput(fmt.Sprintf("unknown delivery policy '%s'", raw))
	}
}

func (d *DeliveryPolicy) UnmarshalText(text []byte) error {
	parsed, err := ParseDeliveryPolicy(string(text))
	if err != nil {
		return err
	}
	*d = parsed
	return nil
}

// HandoffMode is the execution style for an interactive repo handoff.
type HandoffMode string

const (
	HandoffSend   HandoffMode = "send"
	HandoffAsk    HandoffMode = "ask"
	HandoffDesign HandoffMode = "design"
)

func ParseHandoffMode(raw string) (HandoffMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "send", "run":
		return HandoffSend, nil
	case "ask", "question", "q":
		return HandoffAsk, nil
	case "design", "plan":
		return HandoffDesign, nil
	default:
		return "", InvalidInput(fmt.Sprintf("unknown handoff mode '%s'", raw))
	}
}

func (m *HandoffMode) UnmarshalText(text []byte) error {
	parsed, err := ParseHandoffMode(string(text))
	if err != nil {
		return err
	}
	*m = parsed
	return nil
}

// PermissionMode is the permission tier passed to harness adapters.
type PermissionMode string

const (
	PermissionReadOnly       PermissionMode = "read-only"
	PermissionWorkspaceWrite PermissionMode = "workspace-write"
	PermissionFullAccess     PermissionMode = "full-access"
)

func ParsePermissionMode(raw string) (PermissionMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "read-only":
		return PermissionReadOnly, nil
	case "workspace-write":
		return PermissionWorkspaceWrite, nil
	case "full-access":
		return PermissionFullAccess, nil
	default:
		return "", InvalidInput(fmt.Sprintf("unknown permission mode '%s'", raw))
	}
}

func (p *PermissionMode) UnmarshalText(text []byte) error {
	parsed, err := ParsePermissionMode(string(text))
	if err != nil {
		return err
	}
	*p = parsed
	return nil
}

func permissionRank(mode PermissionMode) int {
	switch mode {
	case PermissionReadOnly:
		return 0
	case PermissionWorkspaceWrite:
		return 1
	case PermissionFullAccess:
		return 2
	default:
		return 0
	}
}

func restrictPermissionMode(a, b PermissionMode) PermissionMode {
	if permissionRank(a) <= permissionRank(b) {
		return a
	}
	return b
}

// MemoryAccess controls whether a routine session can read, append, or replace memory files.
type MemoryAccess string

const (
	MemoryReadWrite  MemoryAccess = "read-write"
	MemoryAppendOnly MemoryAccess = "append-only"
	MemoryReadOnly   MemoryAccess = "read-only"
)

func ParseMemoryAccess(raw string) (MemoryAccess, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "read-write", "rw":
		return MemoryReadWrite, nil
	case "append-only", "append":
		return MemoryAppendOnly, nil
	case "read-only", "ro":
		return MemoryReadOnly, nil
	default:
		return "", InvalidInput(fmt.Sprintf("unknown memory access policy '%s'", raw))
	}
}

func (m *MemoryAccess) UnmarshalText(text []byte) error {
	parsed, err := ParseMemoryAccess(string(text))
	if err != nil {
		return err
	}
	*m = parsed
	return nil
}

// Effective normalizes an unset zero value to MemoryReadWrite.
func (m MemoryAccess) Effective() MemoryAccess {
	if m == "" {
		return MemoryReadWrite
	}
	return m
}

// OverlapPolicy controls concurrent runs for scheduled/manual routines.
type OverlapPolicy string

const (
	OverlapSkip           OverlapPolicy = "skip"
	OverlapQueue          OverlapPolicy = "queue"
	OverlapAllow          OverlapPolicy = "allow"
	OverlapCancelPrevious OverlapPolicy = "cancel-previous"
)

func ParseOverlapPolicy(raw string) (OverlapPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "skip":
		return OverlapSkip, nil
	case "queue":
		return OverlapQueue, nil
	case "allow":
		return OverlapAllow, nil
	case "cancel-previous":
		return OverlapCancelPrevious, nil
	default:
		return "", InvalidInput(fmt.Sprintf("unknown overlap policy '%s'", raw))
	}
}

func (o *OverlapPolicy) UnmarshalText(text []byte) error {
	parsed, err := ParseOverlapPolicy(string(text))
	if err != nil {
		return err
	}
	*o = parsed
	return nil
}

// MissedSchedulePolicy controls cron behavior after daemon downtime.
type MissedSchedulePolicy string

const (
	MissedCoalesce MissedSchedulePolicy = "coalesce"
	MissedSkip     MissedSchedulePolicy = "skip"
)

func ParseMissedSchedulePolicy(raw string) (MissedSchedulePolicy, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "coalesce":
		return MissedCoalesce, nil
	case "skip":
		return MissedSkip, nil
	default:
		return "", InvalidInput(fmt.Sprintf("unknown missed_schedule policy '%s'", raw))
	}
}

func (m *MissedSchedulePolicy) UnmarshalText(text []byte) error {
	parsed, err := ParseMissedSchedulePolicy(string(text))
	if err != nil {
		return err
	}
	*m = parsed
	return nil
}

// NotifyPolicy controls automatic completion notifications.
type NotifyPolicy string

const (
	NotifyQuiet  NotifyPolicy = "quiet"
	NotifyAlways NotifyPolicy = "always"
	NotifyNever  NotifyPolicy = "never"
)

func ParseNotifyPolicy(raw string) (NotifyPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "quiet":
		return NotifyQuiet, nil
	case "always":
		return NotifyAlways, nil
	case "never":
		return NotifyNever, nil
	default:
		return "", InvalidInput(fmt.Sprintf("unknown notify policy '%s'", raw))
	}
}

func (n *NotifyPolicy) UnmarshalText(text []byte) error {
	parsed, err := ParseNotifyPolicy(string(text))
	if err != nil {
		return err
	}
	*n = parsed
	return nil
}

// ChannelBinding binds an agent to an external messaging channel.
type ChannelBinding string

const (
	ChannelTelegramDefault ChannelBinding = "telegram_default"
)

func (c *ChannelBinding) UnmarshalText(text []byte) error {
	s := strings.ToLower(strings.TrimSpace(string(text)))
	if s == string(ChannelTelegramDefault) {
		*c = ChannelTelegramDefault
		return nil
	}
	return InvalidInput(fmt.Sprintf("unknown channel binding '%s'", s))
}

// AgentCapability is a scoped capability granted to an agent's session token.
type AgentCapability string

const (
	CapDispatchAgents    AgentCapability = "dispatch_agents"
	CapManageSchedules   AgentCapability = "manage_schedules"
	CapWriteSharedMemory AgentCapability = "write_shared_memory"
)

func (c *AgentCapability) UnmarshalText(text []byte) error {
	switch strings.ToLower(strings.TrimSpace(string(text))) {
	case string(CapDispatchAgents):
		*c = CapDispatchAgents
		return nil
	case string(CapManageSchedules):
		*c = CapManageSchedules
		return nil
	case string(CapWriteSharedMemory):
		*c = CapWriteSharedMemory
		return nil
	default:
		return InvalidInput(fmt.Sprintf("unknown capability '%s'", string(text)))
	}
}

// AgentKind classifies an agent as top-level ops coordinator or workspace agent.
type AgentKind string

const (
	AgentKindOps       AgentKind = "ops"
	AgentKindWorkspace AgentKind = "workspace"
)

// Guardrails defines operational budgets and timeouts for an agent.
type Guardrails struct {
	TimeoutSecs            uint64   `yaml:"timeout_secs" json:"timeout_secs"`
	MaxBudgetUSD           *float64 `yaml:"max_budget_usd,omitempty" json:"max_budget_usd"`
	MaxTurns               *uint32  `yaml:"max_turns,omitempty" json:"max_turns"`
	MaxConsecutiveFailures uint32   `yaml:"max_consecutive_failures" json:"max_consecutive_failures"`
	AskParkGraceSecs       uint64   `yaml:"ask_park_grace_secs" json:"ask_park_grace_secs"`
}

func DefaultGuardrails() Guardrails {
	return Guardrails{
		TimeoutSecs:            DefaultTimeoutSecs,
		MaxConsecutiveFailures: DefaultMaxConsecFailures,
		AskParkGraceSecs:       DefaultAskParkGraceSecs,
	}
}

func (g Guardrails) Validate() error {
	if g.MaxBudgetUSD != nil && (math.IsNaN(*g.MaxBudgetUSD) || math.IsInf(*g.MaxBudgetUSD, 0) || *g.MaxBudgetUSD <= 0) {
		return InvalidInput("guardrails.max_budget_usd must be a positive finite number")
	}
	if g.TimeoutSecs == 0 || g.TimeoutSecs > MaxTimeoutSecs {
		return InvalidInput(fmt.Sprintf("guardrails.timeout_secs must be between 1 and %d", MaxTimeoutSecs))
	}
	if g.AskParkGraceSecs > MaxAskParkGraceSecs {
		return InvalidInput(fmt.Sprintf("guardrails.ask_park_grace_secs must be at most %d", MaxAskParkGraceSecs))
	}
	return nil
}

// AgentMeta is the YAML frontmatter of agents/<name>/agent.md.
type AgentMeta struct {
	Name           AgentID           `yaml:"name" json:"name"`
	Description    string            `yaml:"description" json:"description"`
	Harness        HarnessKind       `yaml:"harness" json:"harness"`
	Model          *string           `yaml:"model,omitempty" json:"model"`
	Effort         *string           `yaml:"effort,omitempty" json:"effort"`
	Repo           *string           `yaml:"repo,omitempty" json:"repo"`
	Workspace      WorkspacePolicy   `yaml:"workspace" json:"workspace"`
	Delivery       DeliveryPolicy    `yaml:"delivery" json:"delivery"`
	Permissions    PermissionMode    `yaml:"permissions" json:"permissions"`
	HandoffDefault *HandoffMode      `yaml:"handoff_default,omitempty" json:"handoff_default"`
	Channel        *ChannelBinding   `yaml:"channel,omitempty" json:"channel"`
	Capabilities   []AgentCapability `yaml:"capabilities" json:"capabilities"`
	Overlap        OverlapPolicy     `yaml:"overlap" json:"overlap"`
	Notify         NotifyPolicy      `yaml:"notify" json:"notify"`
	PreCheck       *string           `yaml:"pre_check,omitempty" json:"pre_check"`
	PostCheck      *string           `yaml:"post_check,omitempty" json:"post_check"`
	Secrets        []SecretKey       `yaml:"secrets" json:"secrets"`
	Env            map[string]string `yaml:"env" json:"env"`
	Guardrails     Guardrails        `yaml:"guardrails" json:"guardrails"`
	ExtraArgs      []string          `yaml:"extra_args" json:"extra_args"`
}

func DefaultAgentMeta() AgentMeta {
	return AgentMeta{
		Harness:      HarnessClaude,
		Workspace:    WorkspaceAuto,
		Delivery:     DeliveryReport,
		Permissions:  PermissionWorkspaceWrite,
		Capabilities: []AgentCapability{},
		Overlap:      OverlapSkip,
		Notify:       NotifyQuiet,
		Secrets:      []SecretKey{},
		Env:          map[string]string{},
		Guardrails:   DefaultGuardrails(),
		ExtraArgs:    []string{},
	}
}

func (m AgentMeta) Kind() AgentKind {
	if m.Channel != nil && *m.Channel == ChannelTelegramDefault {
		return AgentKindOps
	}
	for _, cap := range m.Capabilities {
		if cap == CapDispatchAgents {
			return AgentKindOps
		}
	}
	return AgentKindWorkspace
}

func (m AgentMeta) Validate() error {
	if _, err := ParseAgentID(string(m.Name)); err != nil {
		return err
	}
	if err := m.Guardrails.Validate(); err != nil {
		return err
	}
	if err := validateOptToken("model", m.Model); err != nil {
		return err
	}
	if err := validateOptToken("effort", m.Effort); err != nil {
		return err
	}
	if m.Repo != nil {
		for _, r := range *m.Repo {
			if r == 0 || unicode.IsControl(r) {
				return InvalidInput("repo path cannot contain control characters")
			}
		}
	}
	for k, v := range m.Env {
		if err := validateEnvEntry(k, v); err != nil {
			return err
		}
	}
	return nil
}

func validateOptToken(field string, val *string) error {
	if val == nil {
		return nil
	}
	t := strings.TrimSpace(*val)
	if t == "" || strings.HasPrefix(t, "-") || len(t) > 128 {
		return InvalidInput(fmt.Sprintf("invalid %s value '%s'", field, *val))
	}
	for _, r := range t {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return InvalidInput(fmt.Sprintf("invalid %s value '%s'", field, *val))
		}
	}
	return nil
}

func validateEnvEntry(key, value string) error {
	if key == "" {
		return InvalidInput("env variable key cannot be empty")
	}
	first := key[0]
	if len(key) > 128 || (!isASCIIAlpha(first) && first != '_') {
		return InvalidInput(fmt.Sprintf("invalid env variable key '%s'", key))
	}
	for i := 1; i < len(key); i++ {
		if !isASCIIAlnum(key[i]) && key[i] != '_' {
			return InvalidInput(fmt.Sprintf("invalid env variable key '%s'", key))
		}
	}
	if IsDangerousEnvKey(key) {
		return InvalidInput(fmt.Sprintf("env variable key '%s' is reserved and cannot be set in agent definitions", key))
	}
	if strings.ContainsRune(value, '\x00') {
		return InvalidInput(fmt.Sprintf("env variable '%s' value cannot contain NUL bytes", key))
	}
	return nil
}

// AgentDef is a parsed agents/<name>/agent.md definition with its routines.
type AgentDef struct {
	Meta          AgentMeta    `json:"meta"`
	Instructions  string       `json:"instructions"`
	SourcePath    string       `json:"source_path"`
	AvatarVersion *string      `json:"-"`
	Routines      []RoutineDef `json:"routines"`
}

func (a *AgentDef) Routine(id RoutineID) *RoutineDef {
	for i := range a.Routines {
		if a.Routines[i].Meta.Name == id {
			return &a.Routines[i]
		}
	}
	return nil
}

// ScheduleStateKind is the explicit state-machine variant for schedule_runtime.
type ScheduleStateKind string

// PauseAction is an operator pause or unpause action on schedule_runtime.
type PauseAction string

const (
	ActionPause   PauseAction = "pause"
	ActionUnpause PauseAction = "unpause"
)

const (
	ScheduleActive         ScheduleStateKind = "active"
	SchedulePaused         ScheduleStateKind = "paused_by_operator"
	ScheduleCircuitTripped ScheduleStateKind = "circuit_tripped"
)

// ScheduleState is the persisted schedule / circuit-breaker state machine.
type ScheduleState struct {
	State               ScheduleStateKind `json:"state"`
	ConsecutiveFailures uint32            `json:"consecutive_failures"`
	LastError           *string           `json:"last_error,omitempty"`
}

func ActiveScheduleState(failures uint32) ScheduleState {
	return ScheduleState{State: ScheduleActive, ConsecutiveFailures: failures}
}

func PausedScheduleState(failures uint32) ScheduleState {
	return ScheduleState{State: SchedulePaused, ConsecutiveFailures: failures}
}

func TrippedScheduleState(failures uint32, lastErr *string) ScheduleState {
	return ScheduleState{State: ScheduleCircuitTripped, ConsecutiveFailures: failures, LastError: lastErr}
}

func (s ScheduleState) IsPaused() bool           { return s.State == SchedulePaused }
func (s ScheduleState) IsCircuitTripped() bool   { return s.State == ScheduleCircuitTripped }
func (s ScheduleState) AllowsScheduledRun() bool { return s.State == "" || s.State == ScheduleActive }

func (s ScheduleState) MarshalJSON() ([]byte, error) {
	st := s.State
	if st == "" {
		st = ScheduleActive
	}
	switch st {
	case ScheduleCircuitTripped:
		return json.Marshal(struct {
			State               ScheduleStateKind `json:"state"`
			ConsecutiveFailures uint32            `json:"consecutive_failures"`
			LastError           *string           `json:"last_error"`
		}{st, s.ConsecutiveFailures, s.LastError})
	default:
		return json.Marshal(struct {
			State               ScheduleStateKind `json:"state"`
			ConsecutiveFailures uint32            `json:"consecutive_failures"`
		}{st, s.ConsecutiveFailures})
	}
}

// RuntimeState is one row in schedule_runtime (RoutineID == nil is the agent master switch).
type RuntimeState struct {
	AgentID         AgentID       `json:"agent_id"`
	RoutineID       *RoutineID    `json:"routine_id"`
	ScheduleState   ScheduleState `json:"schedule_state"`
	LastScheduledAt *Timestamp    `json:"last_scheduled_at"`
	UpdatedAt       Timestamp     `json:"updated_at"`
}

// CalibrationSuggestion holds computed guardrail recommendations from completed sessions.
type CalibrationSuggestion struct {
	AgentID                AgentID    `json:"agent_id"`
	SampleSessions         int        `json:"sample_sessions"`
	MaxObservedDurationSec uint64     `json:"max_observed_duration_secs"`
	MaxObservedTurns       uint32     `json:"max_observed_turns"`
	MaxObservedCostUSD     *float64   `json:"max_observed_cost_usd"`
	Suggested              Guardrails `json:"suggested"`
}

// AgentTemplate selects a built-in template for `fleet agent init`.
type AgentTemplate string

const (
	TemplateWorkspace AgentTemplate = "workspace"
	TemplateHome      AgentTemplate = "home"
	TemplateOps       AgentTemplate = "ops"
)

func ParseAgentTemplate(raw string) (AgentTemplate, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "workspace":
		return TemplateWorkspace, nil
	case "home":
		return TemplateHome, nil
	case "ops":
		return TemplateOps, nil
	default:
		return "", InvalidInput(fmt.Sprintf("unknown agent template '%s'", raw))
	}
}

// ParseFrontmatter splits YAML frontmatter delimited by "---" and decodes into out.
func ParseFrontmatter(raw, sourcePath, kindLabel string, out any) (string, error) {
	if len(raw) > MaxAgentFileBytes {
		return "", ConfigErr(fmt.Sprintf("%s: %s file exceeds maximum size of %d bytes", sourcePath, kindLabel, MaxAgentFileBytes))
	}
	trimmed := strings.TrimPrefix(raw, "\ufeff")
	var rest string
	switch {
	case strings.HasPrefix(trimmed, "---\n"):
		rest = trimmed[4:]
	case strings.HasPrefix(trimmed, "---\r\n"):
		rest = trimmed[5:]
	default:
		return "", ConfigErr(fmt.Sprintf("%s: missing YAML frontmatter starting with '---'", sourcePath))
	}
	fm, body, err := splitFrontmatter(rest, sourcePath)
	if err != nil {
		return "", err
	}
	if len(fm) > MaxFrontmatterBytes {
		return "", ConfigErr(fmt.Sprintf("%s: YAML frontmatter exceeds maximum size of %d bytes", sourcePath, MaxFrontmatterBytes))
	}
	if err := rejectYAMLAliases(fm, sourcePath); err != nil {
		return "", err
	}
	if err := yaml.Unmarshal([]byte(fm), out); err != nil {
		return "", ConfigErr(fmt.Sprintf("%s: invalid YAML frontmatter: %v", sourcePath, err))
	}
	return strings.TrimSpace(body), nil
}

func splitFrontmatter(rest, sourcePath string) (string, string, error) {
	offset := 0
	for offset < len(rest) {
		nl := strings.IndexByte(rest[offset:], '\n')
		var line string
		var next int
		if nl < 0 {
			line = rest[offset:]
			next = len(rest)
		} else {
			line = rest[offset : offset+nl+1]
			next = offset + nl + 1
		}
		stripped := strings.TrimRight(line, "\r\n")
		if stripped == "---" {
			return rest[:offset], rest[next:], nil
		}
		offset = next
	}
	return "", "", ConfigErr(fmt.Sprintf("%s: unterminated YAML frontmatter (missing closing '---')", sourcePath))
}

func rejectYAMLAliases(frontmatter, sourcePath string) error {
	var doc yaml.Node
	if yaml.Unmarshal([]byte(frontmatter), &doc) == nil {
		if hasYAMLAlias(&doc) {
			return ConfigErr(fmt.Sprintf("%s: YAML anchors and aliases are not allowed in agent frontmatter", sourcePath))
		}
	}
	return nil
}

func hasYAMLAlias(n *yaml.Node) bool {
	if n == nil {
		return false
	}
	if n.Kind == yaml.AliasNode || n.Anchor != "" {
		return true
	}
	for _, child := range n.Content {
		if hasYAMLAlias(child) {
			return true
		}
	}
	return false
}

// RenderFrontmatter encodes YAML frontmatter + Markdown body deterministically.
func RenderFrontmatter(meta any, instructions, kindLabel string) (string, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(meta); err != nil {
		return "", ConfigErr(fmt.Sprintf("serializing %s frontmatter: %v", kindLabel, err))
	}
	if err := enc.Close(); err != nil {
		return "", ConfigErr(fmt.Sprintf("serializing %s frontmatter: %v", kindLabel, err))
	}
	yamlText := buf.String()
	var out strings.Builder
	out.Grow(len(yamlText) + len(instructions) + 16)
	out.WriteString("---\n")
	out.WriteString(yamlText)
	if !strings.HasSuffix(yamlText, "\n") {
		out.WriteByte('\n')
	}
	out.WriteString("---\n\n")
	out.WriteString(strings.TrimSpace(instructions))
	out.WriteByte('\n')
	return out.String(), nil
}

// ParseAgentMarkdown parses an agents/<name>/agent.md file and enforces canonical path naming.
func ParseAgentMarkdown(raw, sourcePath string) (AgentDef, error) {
	meta := DefaultAgentMeta()
	instructions, err := ParseFrontmatter(raw, sourcePath, "agent", &meta)
	if err != nil {
		return AgentDef{}, err
	}
	if meta.Capabilities == nil {
		meta.Capabilities = []AgentCapability{}
	}
	if meta.Secrets == nil {
		meta.Secrets = []SecretKey{}
	}
	if meta.Env == nil {
		meta.Env = map[string]string{}
	}
	if meta.ExtraArgs == nil {
		meta.ExtraArgs = []string{}
	}
	if err := meta.Validate(); err != nil {
		return AgentDef{}, err
	}
	if filepath.Base(sourcePath) != "agent.md" {
		return AgentDef{}, ConfigErr(fmt.Sprintf("%s: agent definition must be named 'agent.md'", sourcePath))
	}
	parentName := filepath.Base(filepath.Dir(sourcePath))
	if parentName != string(meta.Name) {
		return AgentDef{}, ConfigErr(fmt.Sprintf("%s: agent directory '%s' does not match frontmatter name '%s'", sourcePath, parentName, meta.Name))
	}
	if meta.Harness == HarnessScript && instructions == "" {
		return AgentDef{}, ConfigErr(fmt.Sprintf("%s: script harness requires non-empty instructions", sourcePath))
	}
	return AgentDef{
		Meta:         meta,
		Instructions: instructions,
		SourcePath:   sourcePath,
		Routines:     []RoutineDef{},
	}, nil
}

// RenderAgentMarkdown renders an AgentDef back into YAML frontmatter + Markdown body.
func RenderAgentMarkdown(agent AgentDef) (string, error) {
	if err := agent.Meta.Validate(); err != nil {
		return "", err
	}
	return RenderFrontmatter(agent.Meta, agent.Instructions, "agent")
}

// BuildTemplateAgent constructs a draft AgentDef from a built-in template.
func BuildTemplateAgent(name AgentID, tpl AgentTemplate, harness HarnessKind, repo, description *string, agentsDir string) AgentDef {
	meta := DefaultAgentMeta()
	meta.Name = name
	if description != nil {
		meta.Description = *description
	}
	meta.Harness = harness
	meta.Repo = repo
	meta.Overlap = OverlapAllow

	var instructions string
	switch tpl {
	case TemplateHome:
		if meta.Description == "" {
			meta.Description = "Personal catch-all workspace for notes, research, and cross-project tasks"
		}
		meta.Workspace = WorkspaceMain
		meta.Delivery = DeliveryMain
		mode := HandoffSend
		meta.HandoffDefault = &mode
		meta.Overlap = OverlapAllow
		meta.Notify = NotifyAlways
		instructions = "You are the `home` workspace agent for notes, research, and general tasks that do not\n" +
			"belong to a single project repository.\n\n" +
			"- Organize notes and research clearly inside this workspace.\n" +
			"- Keep durable personal context in `fleet memory append --agent`.\n" +
			"- Manage recurring home routines with `fleet routine ...`."
	case TemplateOps:
		if meta.Description == "" {
			meta.Description = "Fleet operations coordinator (dashboard & Telegram)"
		}
		meta.Workspace = WorkspaceReadonly
		meta.Delivery = DeliveryReport
		meta.Overlap = OverlapQueue
		ch := ChannelTelegramDefault
		meta.Channel = &ch
		meta.Capabilities = []AgentCapability{CapDispatchAgents, CapManageSchedules, CapWriteSharedMemory}
		instructions = "You are `ops`, the top-level coordinator for the operator's fleet.\n\n" +
			"Every workspace has its own logical agent (with its own routines and memory) plus an\n" +
			"optional catch-all `home` workspace for notes and research.\n" +
			"Be concise, helpful, and proactive:\n" +
			"- Remember durable cross-fleet preferences with `fleet memory append --long-term`.\n" +
			"- Dispatch work to workspace agents with `fleet send <agent> \"<message>\"`.\n" +
			"- Inspect or manage routines across any agent with `fleet routine ...`."
	default:
		if meta.Description == "" {
			meta.Description = "Workspace dispatch agent for interactive work and routines"
		}
		meta.Delivery = DeliveryPR
		mode := HandoffSend
		meta.HandoffDefault = &mode
		meta.Overlap = OverlapAllow
		meta.Notify = NotifyAlways
		instructions = "You are the dispatch agent for this workspace.\n\n" +
			"You handle interactive requests (`send`, `ask`, `design`) and share memory with all\n" +
			"routines running under this workspace.\n" +
			"- Honor the requested handoff mode (`send`, `ask`, or `design`).\n" +
			"- Keep durable workspace facts in `fleet memory append --agent`.\n" +
			"- Manage recurring routines with `fleet routine list|init|show|edit|delete` and `fleet run|pause|unpause`.\n" +
			"- Report clearly when finished."
	}

	return AgentDef{
		Meta:         meta,
		Instructions: instructions,
		SourcePath:   filepath.Join(agentsDir, string(name), "agent.md"),
		Routines:     []RoutineDef{},
	}
}

// SuggestGuardrails computes generous guardrail recommendations from observed completed sessions.
func SuggestGuardrails(agentID AgentID, sessions []SessionRecord, baseGraceSecs uint64) (CalibrationSuggestion, error) {
	obs := observeCompletedSessions(sessions)
	if obs.count == 0 {
		return CalibrationSuggestion{}, InvalidInput(fmt.Sprintf("agent '%s' has no completed sessions to calibrate from", agentID))
	}

	return CalibrationSuggestion{
		AgentID:                agentID,
		SampleSessions:         obs.count,
		MaxObservedDurationSec: obs.maxDurSecs,
		MaxObservedTurns:       obs.maxTurns,
		MaxObservedCostUSD:     obs.maxCost,
		Suggested: Guardrails{
			TimeoutSecs:            clampGuardrailTimeout(obs.maxDurSecs),
			MaxBudgetUSD:           suggestBudgetCeiling(obs.maxCost),
			MaxTurns:               suggestTurnsCeiling(obs.maxTurns),
			MaxConsecutiveFailures: DefaultMaxConsecFailures,
			AskParkGraceSecs:       baseGraceSecs,
		},
	}, nil
}

type observedGuardrailStats struct {
	count      int
	maxDurSecs uint64
	maxTurns   uint32
	maxCost    *float64
}

func observeCompletedSessions(sessions []SessionRecord) observedGuardrailStats {
	var stats observedGuardrailStats
	hasDur := false
	for _, s := range sessions {
		if s.Status != StatusCompleted {
			continue
		}
		stats.count++
		if s.DurationMS != nil && *s.DurationMS >= 0 {
			secs := (uint64(*s.DurationMS) + 999) / 1000
			if !hasDur || secs > stats.maxDurSecs {
				stats.maxDurSecs = secs
				hasDur = true
			}
		}
		if s.Turns > 0 {
			t := uint32(min(s.Turns, math.MaxUint32))
			stats.maxTurns = max(stats.maxTurns, t)
		}
		if isPositiveFiniteFloat(s.CostUSD) {
			if stats.maxCost == nil || *s.CostUSD > *stats.maxCost {
				v := *s.CostUSD
				stats.maxCost = &v
			}
		}
	}
	if stats.count > 0 && !hasDur {
		stats.maxDurSecs = 60
	}
	return stats
}

func isPositiveFiniteFloat(v *float64) bool {
	return v != nil && !math.IsNaN(*v) && !math.IsInf(*v, 0) && *v > 0
}

func clampGuardrailTimeout(maxDurSecs uint64) uint64 {
	return min(max(maxDurSecs*3, 180), 7200)
}

func suggestBudgetCeiling(maxCost *float64) *float64 {
	if maxCost == nil {
		return nil
	}
	b := math.Ceil((*maxCost*2.5)*100.0) / 100.0
	if !isPositiveFiniteFloat(&b) {
		return nil
	}
	return &b
}

func suggestTurnsCeiling(maxTurns uint32) *uint32 {
	if maxTurns == 0 {
		return nil
	}
	t := max(maxTurns*2, 10)
	return &t
}
