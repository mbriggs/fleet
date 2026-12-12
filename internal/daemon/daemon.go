package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/store"
	"github.com/mbriggs/fleet/internal/workspace"
)

// Outbound is the narrow outbound channel interface (implemented by internal/telegram.Client).
type Outbound interface {
	SendNotification(ctx context.Context, agentID *fleet.AgentID, body string) (*string, error)
	SendQuestion(ctx context.Context, questionID fleet.QuestionID, agentID *fleet.AgentID, body string, options []string) (*string, error)
}

// CreateAgentInput configures Daemon.CreateAgent.
type CreateAgentInput struct {
	Name        fleet.AgentID
	Template    fleet.AgentTemplate
	Harness     *fleet.HarnessKind
	Repo        *string
	Description *string
	Workspace   *fleet.WorkspacePolicy
	Delivery    *fleet.DeliveryPolicy
	PostCheck   *string
}

// CreateRoutineInput configures Daemon.CreateRoutine.
type CreateRoutineInput struct {
	Name         fleet.RoutineID
	Template     fleet.RoutineTemplate
	Schedule     *string
	Description  *string
	Instructions *string
}

// CalibrationMode controls whether CalibrateAgent computes only or applies changes.
type CalibrationMode int

const (
	CalibrationDryRun CalibrationMode = iota
	CalibrationApply
)

type sessionOpening struct {
	Message     *string
	ResetReason *string
}

// Daemon is the single authoritative capability facade owning every domain invariant,
// session actor, and persistence transition. Transports (web, telegram, CLI) call only Daemon.
type Daemon struct {
	paths      fleet.Paths
	configMu   sync.RWMutex
	config     fleet.Config
	db         *store.Database
	agents     *store.AgentStore
	memory     *store.MemoryStore
	workspaces *workspace.Manager
	events     *EventBus
	outbound   Outbound
	reg        *sessionRegistry
	telemetry  *daemonTelemetry

	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc
	wg             sync.WaitGroup
	lockFile       *os.File
}

// Boot acquires the exclusive instance lock on $FLEET_HOME/daemon.lock, opens SQLite v6,
// syncs memory FTS, recovers interrupted sessions + reaps verified orphan PGIDs.
func Boot(ctx context.Context, paths fleet.Paths, cfg fleet.Config, outbound Outbound) (*Daemon, error) {
	if err := store.EnsureOwnerDir(paths.Home); err != nil {
		return nil, err
	}
	for _, dir := range []string{paths.AgentsDir, paths.MemoryDir, paths.RunsDir} {
		if err := store.EnsureOwnerDir(dir); err != nil {
			return nil, err
		}
	}
	lockFile, err := acquireInstanceLock(paths.DaemonLockPath)
	if err != nil {
		return nil, err
	}

	db, err := store.OpenDB(paths.DBPath)
	if err != nil {
		_ = lockFile.Close()
		return nil, err
	}
	agents := store.NewAgentStore(paths.AgentsDir)
	memory := store.NewMemoryStore(paths.MemoryDir, db)

	if _, err := memory.SyncFTS(ctx); err != nil {
		slog.Warn("initial memory FTS sync failed", "error", err)
	}

	interrupted, err := db.RecoverInterruptedSessions(ctx)
	if err != nil {
		_ = db.Close()
		_ = lockFile.Close()
		return nil, err
	}
	for _, row := range interrupted {
		if row.PGID != nil {
			ReapOrphanedPGID(*row.PGID, row.PGIDStartedAt)
		}
		slog.Warn("marked interrupted session from prior daemon lifecycle", "session", row.SessionID)
	}

	startedAt := fleet.Now()
	var initTG fleet.TelegramHealthState
	switch {
	case outbound != nil:
		initTG = fleet.TelegramHealthConnected(nil, 0)
	case cfg.Telegram.Enabled:
		initTG = fleet.TelegramHealthInitFailed("Telegram enabled in config.toml but client failed to initialize (check secrets.toml)")
	default:
		initTG = fleet.TelegramHealthDisabled()
	}

	sCtx, sCancel := context.WithCancel(context.Background())
	d := &Daemon{
		paths:          paths,
		config:         cfg,
		db:             db,
		agents:         agents,
		memory:         memory,
		workspaces:     workspace.NewManager(),
		events:         newEventBus(),
		outbound:       outbound,
		reg:            newSessionRegistry(),
		telemetry:      newDaemonTelemetry(startedAt, len(interrupted), initTG),
		shutdownCtx:    sCtx,
		shutdownCancel: sCancel,
		lockFile:       lockFile,
	}

	if len(interrupted) > 0 {
		ids := make([]string, len(interrupted))
		for i, r := range interrupted {
			ids[i] = r.SessionID.Short()
		}
		msg := fmt.Sprintf("Daemon restarted and recovered %d interrupted session(s): %s", len(interrupted), strings.Join(ids, ", "))
		d.spawnBackground(func() {
			_, _ = d.sendNotificationInternal(d.shutdownCtx, nil, nil, fleet.NotifySourceDaemon, msg)
		})
	}
	return d, nil
}

func (d *Daemon) Paths() fleet.Paths { return d.paths }

func (d *Daemon) Config() fleet.Config {
	d.configMu.RLock()
	defer d.configMu.RUnlock()
	return d.config
}

func (d *Daemon) SubscribeEvents() (<-chan fleet.DomainEvent, func()) {
	return d.events.Subscribe()
}

func (d *Daemon) ShutdownContext() context.Context {
	return d.shutdownCtx
}

func (d *Daemon) emit(ev fleet.DomainEvent) {
	d.events.Publish(ev)
}

func (d *Daemon) spawnBackground(fn func()) {
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		fn()
	}()
}

// Shutdown cancels every active session, waits for all background goroutines, closes SQLite, and releases daemon.lock.
func (d *Daemon) Shutdown() {
	d.shutdownCancel()
	d.reg.cancelAll()
	d.wg.Wait()
	_ = d.db.Close()
	if d.lockFile != nil {
		_ = d.lockFile.Close()
	}
}

// AuthenticateAgentToken resolves a bearer token presented on agent.sock.
func (d *Daemon) AuthenticateAgentToken(token string) (fleet.SessionAuth, bool) {
	return d.reg.authenticateToken(token)
}

// IsActiveSessionPGID reports whether pgid belongs to a currently running supervised session.
func (d *Daemon) IsActiveSessionPGID(pgid int32) bool {
	return d.reg.isActivePGID(pgid)
}

// IssueWebAuthNonce issues a single-use 30s browser auth nonce (operator only).
func (d *Daemon) IssueWebAuthNonce(caller fleet.Caller) (string, error) {
	if err := caller.RequireOperator(); err != nil {
		return "", err
	}
	return d.reg.issueWebAuthNonce()
}

// ConsumeWebAuthNonce consumes a single-use browser auth nonce if valid and unexpired.
func (d *Daemon) ConsumeWebAuthNonce(nonce string) bool {
	return d.reg.consumeWebAuthNonce(nonce)
}

// --- Agent management ---

func (d *Daemon) CreateAgent(caller fleet.Caller, in CreateAgentInput) (fleet.AgentDef, error) {
	if err := caller.RequireOperator(); err != nil {
		return fleet.AgentDef{}, err
	}
	cfg := d.Config()
	harnessKind := cfg.DefaultHarness
	if in.Harness != nil {
		harnessKind = *in.Harness
	}
	draft := fleet.BuildTemplateAgent(in.Name, in.Template, harnessKind, in.Repo, in.Description, d.agents.Dir())
	if in.Workspace != nil {
		draft.Meta.Workspace = *in.Workspace
	}
	if in.Delivery != nil {
		draft.Meta.Delivery = *in.Delivery
	}
	if in.PostCheck != nil {
		pc := *in.PostCheck
		draft.Meta.PostCheck = &pc
	}
	created, err := d.agents.Create(draft)
	if err != nil {
		return fleet.AgentDef{}, err
	}
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	return created, nil
}

func (d *Daemon) AgentAvatar(caller fleet.Caller, id fleet.AgentID) ([]byte, error) {
	if err := caller.RequireOperator(); err != nil {
		return nil, err
	}
	return d.agents.Avatar(id)
}

func (d *Daemon) SetAgentAvatar(caller fleet.Caller, id fleet.AgentID, rgba []byte) error {
	if err := caller.RequireOperator(); err != nil {
		return err
	}
	if err := d.agents.SetAvatar(id, rgba); err != nil {
		return err
	}
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	return nil
}

func (d *Daemon) GetAgentSource(caller fleet.Caller, id fleet.AgentID) (path, content string, err error) {
	if err := caller.RequireOperator(); err != nil {
		return "", "", err
	}
	content, err = d.agents.ReadSource(id)
	if err != nil {
		return "", "", err
	}
	return d.agents.PathFor(id), content, nil
}

func (d *Daemon) UpdateAgentSource(caller fleet.Caller, id fleet.AgentID, content string) (fleet.AgentDef, error) {
	if err := caller.RequireOperator(); err != nil {
		return fleet.AgentDef{}, err
	}
	updated, err := d.agents.SaveSource(id, content)
	if err != nil {
		return fleet.AgentDef{}, err
	}
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	return updated, nil
}

func (d *Daemon) DeleteAgent(ctx context.Context, caller fleet.Caller, id fleet.AgentID) error {
	if err := caller.RequireOperator(); err != nil {
		return err
	}
	if err := d.agents.Delete(id); err != nil {
		return err
	}
	_ = d.db.DeleteRuntime(ctx, id, nil)
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	return nil
}

func (d *Daemon) SetPaused(ctx context.Context, caller fleet.Caller, agentID fleet.AgentID, routineID *fleet.RoutineID, action fleet.PauseAction) (fleet.RuntimeState, error) {
	if err := caller.Validate(); err != nil {
		return fleet.RuntimeState{}, err
	}
	if routineID != nil {
		if err := caller.AuthorizeAgentScope(agentID); err != nil {
			return fleet.RuntimeState{}, err
		}
		if _, err := d.agents.GetRoutine(agentID, *routineID); err != nil {
			return fleet.RuntimeState{}, err
		}
	} else {
		if err := caller.RequireScheduleManagement(); err != nil {
			return fleet.RuntimeState{}, err
		}
		if auth, ok := caller.AgentAuth(); ok && auth.AgentID != agentID {
			if err := caller.RequireDispatch(); err != nil {
				return fleet.RuntimeState{}, err
			}
		}
		if _, err := d.agents.Get(agentID); err != nil {
			return fleet.RuntimeState{}, err
		}
	}

	// Only an operator may clear a tripped circuit breaker.
	if caller.IsAgent() && action == fleet.ActionUnpause {
		current, err := d.db.GetRuntime(ctx, agentID, routineID)
		if err != nil {
			return fleet.RuntimeState{}, err
		}
		if current.ScheduleState.IsCircuitTripped() {
			target := fmt.Sprintf("agent '%s'", agentID)
			if routineID != nil {
				target = fmt.Sprintf("routine '%s:%s'", agentID, *routineID)
			}
			return fleet.RuntimeState{}, fleet.Forbidden("only an operator may unpause circuit-tripped " + target)
		}
	}

	state, err := d.db.SetPaused(ctx, agentID, routineID, action)
	if err != nil {
		return fleet.RuntimeState{}, err
	}
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	return state, nil
}

func (d *Daemon) CalibrateAgent(ctx context.Context, caller fleet.Caller, id fleet.AgentID, mode CalibrationMode) (fleet.CalibrationSuggestion, error) {
	if err := caller.RequireOperator(); err != nil {
		return fleet.CalibrationSuggestion{}, err
	}
	agent, err := d.agents.Get(id)
	if err != nil {
		return fleet.CalibrationSuggestion{}, err
	}
	sessions, err := d.db.ListSessions(ctx, &id, 25)
	if err != nil {
		return fleet.CalibrationSuggestion{}, err
	}
	suggestion, err := fleet.SuggestGuardrails(id, sessions, agent.Meta.Guardrails.AskParkGraceSecs)
	if err != nil {
		return fleet.CalibrationSuggestion{}, err
	}
	if mode == CalibrationApply {
		agent.Meta.Guardrails = suggestion.Suggested
		if _, err := d.agents.Save(agent); err != nil {
			return fleet.CalibrationSuggestion{}, err
		}
		d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	}
	return suggestion, nil
}

// FindTelegramOps returns the agent bound to ChannelTelegramDefault (if any).
func (d *Daemon) FindTelegramOps(caller fleet.Caller) (*fleet.AgentDef, error) {
	if err := caller.Validate(); err != nil {
		return nil, err
	}
	return d.findTelegramOpsInternal()
}

func (d *Daemon) findTelegramOpsInternal() (*fleet.AgentDef, error) {
	all, err := d.agents.List()
	if err != nil {
		return nil, err
	}
	for i := range all {
		if all[i].Meta.Channel != nil && *all[i].Meta.Channel == fleet.ChannelTelegramDefault {
			a := all[i]
			return &a, nil
		}
	}
	return nil, nil
}

// --- Routine management ---

func (d *Daemon) CreateRoutine(caller fleet.Caller, agentID fleet.AgentID, in CreateRoutineInput) (fleet.RoutineDef, error) {
	if err := caller.AuthorizeAgentScope(agentID); err != nil {
		return fleet.RoutineDef{}, err
	}
	parent, err := d.agents.Get(agentID)
	if err != nil {
		return fleet.RoutineDef{}, err
	}
	draft := fleet.BuildTemplateRoutine(in.Name, in.Template, in.Schedule, in.Description, d.agents.RoutinesDirFor(agentID))
	if in.Instructions != nil {
		draft.Instructions = *in.Instructions
	}
	if err := fleet.ValidateRoutineMutation(caller, parent.Meta, draft, nil); err != nil {
		return fleet.RoutineDef{}, err
	}
	created, err := d.agents.CreateRoutine(agentID, draft)
	if err != nil {
		return fleet.RoutineDef{}, err
	}
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	return created, nil
}

func (d *Daemon) GetRoutineSource(caller fleet.Caller, agentID fleet.AgentID, routineID fleet.RoutineID) (path, content string, err error) {
	if err := caller.AuthorizeAgentScope(agentID); err != nil {
		return "", "", err
	}
	_, content, err = d.agents.ReadRoutineSource(agentID, routineID)
	if err != nil {
		return "", "", err
	}
	return d.agents.RoutinePathFor(agentID, routineID), content, nil
}

func (d *Daemon) UpdateRoutineSource(caller fleet.Caller, agentID fleet.AgentID, routineID fleet.RoutineID, content string) (fleet.RoutineDef, error) {
	if err := caller.AuthorizeAgentScope(agentID); err != nil {
		return fleet.RoutineDef{}, err
	}
	parent, err := d.agents.Get(agentID)
	if err != nil {
		return fleet.RoutineDef{}, err
	}
	existing := parent.Routine(routineID)
	path := d.agents.RoutinePathFor(agentID, routineID)
	parsed, err := fleet.ParseRoutineMarkdown(content, path)
	if err != nil {
		return fleet.RoutineDef{}, err
	}
	if parsed.Meta.Name != routineID {
		return fleet.RoutineDef{}, fleet.InvalidInput(fmt.Sprintf("frontmatter name '%s' must match routine '%s'", parsed.Meta.Name, routineID))
	}
	if err := fleet.ValidateRoutineMutation(caller, parent.Meta, parsed, existing); err != nil {
		return fleet.RoutineDef{}, err
	}
	updated, err := d.agents.SaveRoutineSource(agentID, routineID, content)
	if err != nil {
		return fleet.RoutineDef{}, err
	}
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	return updated, nil
}

func (d *Daemon) DeleteRoutine(ctx context.Context, caller fleet.Caller, agentID fleet.AgentID, routineID fleet.RoutineID) error {
	if err := caller.AuthorizeAgentScope(agentID); err != nil {
		return err
	}
	if err := d.agents.DeleteRoutine(agentID, routineID); err != nil {
		return err
	}
	_ = d.db.DeleteRuntime(ctx, agentID, &routineID)
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	return nil
}

// --- Triggering, messaging & resuming sessions ---

func (d *Daemon) TriggerAgent(ctx context.Context, caller fleet.Caller, agentID fleet.AgentID, trigger fleet.TriggerKind, promptOverride *string) (fleet.SessionRecord, error) {
	if err := caller.RequireDispatch(); err != nil {
		return fleet.SessionRecord{}, err
	}
	agent, err := d.agents.Get(agentID)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	effectiveTrigger := trigger
	if caller.IsAgent() {
		rt, err := d.db.GetRuntime(ctx, agentID, nil)
		if err != nil {
			return fleet.SessionRecord{}, err
		}
		if !rt.ScheduleState.AllowsScheduledRun() {
			return fleet.SessionRecord{}, fleet.Forbidden(fmt.Sprintf("cannot dispatch paused or circuit-tripped agent '%s'", agentID))
		}
		effectiveTrigger = fleet.TriggerManual
	}
	prompt := agent.Instructions
	if promptOverride != nil {
		prompt = *promptOverride
	}
	snap := fleet.SnapshotFromAgent(agent, nil)
	return d.enqueueSession(ctx, agent, snap, agent.Meta.Overlap, effectiveTrigger, nil, prompt, sessionOpening{}, nil)
}

func (d *Daemon) TriggerRoutine(ctx context.Context, caller fleet.Caller, agentID fleet.AgentID, routineID fleet.RoutineID, trigger fleet.TriggerKind, promptOverride *string) (fleet.SessionRecord, error) {
	if err := caller.AuthorizeAgentScope(agentID); err != nil {
		return fleet.SessionRecord{}, err
	}
	agent, err := d.agents.Get(agentID)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	routine := agent.Routine(routineID)
	if routine == nil {
		return fleet.SessionRecord{}, fleet.NotFound("routine", fmt.Sprintf("%s:%s", agentID, routineID))
	}
	effectiveTrigger := trigger
	if caller.IsAgent() {
		rt, err := d.db.GetRuntime(ctx, agentID, &routineID)
		if err != nil {
			return fleet.SessionRecord{}, err
		}
		if rt.ScheduleState.IsCircuitTripped() {
			return fleet.SessionRecord{}, fleet.Forbidden(fmt.Sprintf("cannot trigger circuit-tripped routine '%s:%s'", agentID, routineID))
		}
		effectiveTrigger = fleet.TriggerManual
	}
	prompt := routine.Instructions
	if promptOverride != nil {
		prompt = *promptOverride
	}
	snap := fleet.SnapshotFromRoutine(agent, *routine)
	return d.enqueueSession(ctx, agent, snap, routine.Meta.Overlap, effectiveTrigger, nil, prompt, sessionOpening{}, nil)
}

func (d *Daemon) triggerOneShot(ctx context.Context, oneShotID fleet.OneShotID, agentID fleet.AgentID, routineID *fleet.RoutineID, promptOverride *string) (fleet.SessionRecord, error) {
	agent, err := d.agents.Get(agentID)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	var snap fleet.ExecutionSnapshot
	var overlap fleet.OverlapPolicy
	var prompt string
	if routineID != nil {
		routine := agent.Routine(*routineID)
		if routine == nil {
			return fleet.SessionRecord{}, fleet.NotFound("routine", fmt.Sprintf("%s:%s", agentID, *routineID))
		}
		snap = fleet.SnapshotFromRoutine(agent, *routine)
		overlap = routine.Meta.Overlap
		prompt = routine.Instructions
	} else {
		snap = fleet.SnapshotFromAgent(agent, nil)
		overlap = agent.Meta.Overlap
		prompt = agent.Instructions
	}
	if promptOverride != nil {
		prompt = *promptOverride
	}
	return d.enqueueSession(ctx, agent, snap, overlap, fleet.TriggerOneShot, nil, prompt, sessionOpening{}, &oneShotID)
}

func (d *Daemon) SendMessage(ctx context.Context, caller fleet.Caller, agentID fleet.AgentID, text string, mode *fleet.HandoffMode) (fleet.SessionRecord, error) {
	if err := caller.RequireDispatch(); err != nil {
		return fleet.SessionRecord{}, err
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return fleet.SessionRecord{}, fleet.InvalidInput("message cannot be empty")
	}
	agent, err := d.agents.Get(agentID)
	if err != nil {
		return fleet.SessionRecord{}, err
	}

	if agent.Meta.Repo != nil || mode != nil {
		handoffMode := fleet.HandoffSend
		if mode != nil {
			handoffMode = *mode
		} else if agent.Meta.HandoffDefault != nil {
			handoffMode = *agent.Meta.HandoffDefault
		}
		prompt := formatHandoffPrompt(handoffMode, trimmed)
		snap := fleet.SnapshotFromAgent(agent, &handoffMode)
		msgCopy := trimmed
		return d.enqueueSession(ctx, agent, snap, agent.Meta.Overlap, fleet.TriggerHandoff, &handoffMode, prompt, sessionOpening{Message: &msgCopy}, nil)
	}

	resumed, resetReason, err := d.tryResumeRecentThread(ctx, agentID, trimmed)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	if resumed != nil {
		return *resumed, nil
	}

	snap := fleet.SnapshotFromAgent(agent, nil)
	msgCopy := trimmed
	return d.enqueueSession(ctx, agent, snap, agent.Meta.Overlap, fleet.TriggerMessage, nil, trimmed, sessionOpening{
		Message:     &msgCopy,
		ResetReason: resetReason,
	}, nil)
}

func (d *Daemon) ResumeSession(ctx context.Context, caller fleet.Caller, idOrPrefix, prompt string) (fleet.SessionRecord, error) {
	if err := caller.RequireOperator(); err != nil {
		return fleet.SessionRecord{}, err
	}
	existing, err := d.db.ResolveSession(ctx, idOrPrefix)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	return d.resumeSessionInternal(ctx, existing.ID, prompt, fleet.SessionEventKind{
		Kind: fleet.EventResume,
		Text: prompt,
	})
}

func (d *Daemon) resumeSessionInternal(ctx context.Context, sessionID fleet.SessionID, followupPrompt string, openingEvent fleet.SessionEventKind) (fleet.SessionRecord, error) {
	existing, found, err := d.db.GetSession(ctx, sessionID)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	if !found {
		return fleet.SessionRecord{}, fleet.NotFound("session", string(sessionID))
	}
	if !existing.Status.IsResumable() {
		return fleet.SessionRecord{}, fleet.Conflict(fmt.Sprintf("session '%s' is '%s' and cannot be resumed", existing.ID, existing.Status))
	}
	if existing.WorkspaceMode != fleet.ResolvedLane {
		if _, err := os.Stat(existing.Workdir); err != nil {
			return fleet.SessionRecord{}, fleet.WorkspaceErr(fmt.Sprintf("session workdir '%s' no longer exists; cannot resume", existing.Workdir))
		}
	}

	overlap := fleet.OverlapAllow
	if agent, err := d.agents.Get(existing.AgentID); err == nil {
		overlap = agent.Meta.Overlap
		if existing.RoutineID != nil {
			if r := agent.Routine(*existing.RoutineID); r != nil {
				overlap = r.Meta.Overlap
			}
		}
	}

	isHumanMessage := existing.Trigger == fleet.TriggerMessage || existing.Trigger == fleet.TriggerHandoff
	needsQueue := overlap == fleet.OverlapQueue && !isHumanMessage
	initialStatus := fleet.StatusRunning
	if needsQueue {
		initialStatus = fleet.StatusQueued
	}

	// Atomically reserve the concurrency slot BEFORE mutating SQLite.
	ctrl := NewSessionController(d.shutdownCtx, initialStatus)
	if err := d.reg.reserveSlot(existing.ID, ctrl); err != nil {
		return fleet.SessionRecord{}, err
	}

	var marked fleet.SessionRecord
	if needsQueue {
		marked, err = d.db.TransitionSession(ctx, existing.ID, fleet.StatusQueued, nil)
	} else {
		marked, err = d.db.MarkSessionRunning(ctx, existing.ID, existing.Workdir, existing.LaneBranch, existing.WorkspaceMode)
	}
	if err != nil {
		d.reg.releaseSlot(existing.ID)
		return fleet.SessionRecord{}, err
	}

	_, _ = d.db.AppendEvent(ctx, existing.ID, openingEvent)
	d.emit(fleet.DomainEvent{
		Type:      fleet.DomainSessionUpdated,
		SessionID: existing.ID,
		AgentID:   existing.AgentID,
		Status:    marked.Status,
	})

	d.spawnBackground(func() {
		d.runSessionLifecycle(existing, overlap, sessionRunMode{isResume: true, resumePrompt: followupPrompt, needsQueue: needsQueue}, ctrl)
	})
	return marked, nil
}

func (d *Daemon) enqueueSession(
	ctx context.Context,
	agent fleet.AgentDef,
	snapshot fleet.ExecutionSnapshot,
	overlap fleet.OverlapPolicy,
	trigger fleet.TriggerKind,
	handoffMode *fleet.HandoffMode,
	prompt string,
	opening sessionOpening,
	oneShotID *fleet.OneShotID,
) (fleet.SessionRecord, error) {
	isHumanMessage := trigger == fleet.TriggerMessage || trigger == fleet.TriggerHandoff
	atomicSkipIfExecuting := !isHumanMessage &&
		overlap == fleet.OverlapSkip &&
		(trigger == fleet.TriggerSchedule || trigger == fleet.TriggerOneShot)

	if !isHumanMessage && overlap == fleet.OverlapCancelPrevious {
		active, err := d.db.ListExecutingSessionsForRoutine(ctx, agent.Meta.Name, snapshot.RoutineID)
		if err != nil {
			return fleet.SessionRecord{}, err
		}
		for _, prev := range active {
			_, _ = d.cancelSessionInternal(ctx, prev.ID)
			_, _ = d.WaitForSession(ctx, prev.ID)
		}
	}

	sessionID := fleet.NewSessionID()
	ctrl := NewSessionController(d.shutdownCtx, fleet.StatusQueued)
	// Atomically reserve the global 16-session cap BEFORE inserting into SQLite.
	if err := d.reg.reserveSlot(sessionID, ctrl); err != nil {
		return fleet.SessionRecord{}, err
	}

	logPath := filepath.Join(d.paths.RunsDir, string(sessionID), "raw.log")
	initialWorkdir := d.paths.Home
	if snapshot.Repo != nil {
		expanded, err := fleet.ExpandTilde(*snapshot.Repo)
		if err != nil {
			d.reg.releaseSlot(sessionID)
			return fleet.SessionRecord{}, err
		}
		initialWorkdir = expanded
	}
	initialMode := fleet.ResolvedReadonly
	switch snapshot.WorkspacePolicy {
	case fleet.WorkspaceLane:
		initialMode = fleet.ResolvedLane
	case fleet.WorkspaceMain:
		initialMode = fleet.ResolvedMain
	}

	newSess := store.NewSession{
		ID:            sessionID,
		AgentID:       agent.Meta.Name,
		Trigger:       trigger,
		HandoffMode:   handoffMode,
		Snapshot:      snapshot,
		Workdir:       initialWorkdir,
		WorkspaceMode: initialMode,
		Prompt:        prompt,
		LogPath:       logPath,
		OneShotID:     oneShotID,
	}

	var rec fleet.SessionRecord
	var err error
	if atomicSkipIfExecuting {
		rec, err = d.db.InsertSessionIfIdle(ctx, newSess)
	} else {
		rec, err = d.db.InsertSession(ctx, newSess)
	}
	if err != nil {
		d.reg.releaseSlot(sessionID)
		return fleet.SessionRecord{}, err
	}

	var openEv fleet.SessionEventKind
	if opening.Message != nil {
		openEv = fleet.SessionEventKind{Kind: fleet.EventUser, Text: *opening.Message}
	} else {
		openEv = fleet.SessionEventKind{Kind: fleet.EventTrigger, Trigger: string(trigger), Prompt: prompt}
	}
	_, _ = d.db.AppendEvent(ctx, sessionID, openEv)
	d.emit(fleet.DomainEvent{
		Type:      fleet.DomainSessionUpdated,
		SessionID: rec.ID,
		AgentID:   rec.AgentID,
		Status:    rec.Status,
	})

	d.spawnBackground(func() {
		d.runSessionLifecycle(rec, overlap, sessionRunMode{opening: opening}, ctrl)
	})
	return rec, nil
}

// WaitForSession blocks until sessionID reaches Parked or a terminal state (or ctx is cancelled).
func (d *Daemon) WaitForSession(ctx context.Context, sessionID fleet.SessionID) (fleet.SessionRecord, error) {
	if ctrl := d.reg.getController(sessionID); ctrl != nil {
		select {
		case <-ctrl.Done():
		case <-ctx.Done():
			return fleet.SessionRecord{}, fleet.Cancelled("context cancelled while waiting for session")
		}
	}
	rec, found, err := d.db.GetSession(ctx, sessionID)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	if !found {
		return fleet.SessionRecord{}, fleet.NotFound("session", string(sessionID))
	}
	return rec, nil
}

func (d *Daemon) CancelSession(ctx context.Context, caller fleet.Caller, idOrPrefix string) (fleet.SessionRecord, error) {
	if err := caller.RequireOperator(); err != nil {
		return fleet.SessionRecord{}, err
	}
	session, err := d.db.ResolveSession(ctx, idOrPrefix)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	return d.cancelSessionInternal(ctx, session.ID)
}

func (d *Daemon) cancelSessionInternal(ctx context.Context, sessionID fleet.SessionID) (fleet.SessionRecord, error) {
	if ctrl := d.reg.getController(sessionID); ctrl != nil {
		ctrl.RequestCancel()
		rec, found, err := d.db.GetSession(ctx, sessionID)
		if err != nil {
			return fleet.SessionRecord{}, err
		}
		if !found {
			return fleet.SessionRecord{}, fleet.NotFound("session", string(sessionID))
		}
		return rec, nil
	}

	current, found, err := d.db.GetSession(ctx, sessionID)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	if !found {
		return fleet.SessionRecord{}, fleet.NotFound("session", string(sessionID))
	}
	if current.Status.IsTerminal() {
		return current, nil
	}
	reason := "cancelled by user"
	updated, err := d.db.TransitionSession(ctx, sessionID, fleet.StatusCancelled, &reason)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	d.emit(fleet.DomainEvent{
		Type:      fleet.DomainSessionUpdated,
		SessionID: updated.ID,
		AgentID:   updated.AgentID,
		Status:    updated.Status,
	})
	return updated, nil
}

func (d *Daemon) RateSession(ctx context.Context, caller fleet.Caller, idOrPrefix string, rating int32, note *string) (fleet.SessionRecord, error) {
	if err := caller.RequireOperator(); err != nil {
		return fleet.SessionRecord{}, err
	}
	session, err := d.db.ResolveSession(ctx, idOrPrefix)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	return d.db.RateSession(ctx, session.ID, rating, note)
}

// --- Human-in-the-loop questions & notifications ---

func (d *Daemon) Ask(ctx context.Context, caller fleet.Caller, body string, options []string, waitSecsOverride *uint64) (fleet.AskOutcome, error) {
	if err := caller.Validate(); err != nil {
		return fleet.AskOutcome{}, err
	}
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return fleet.AskOutcome{}, fleet.InvalidInput("question body cannot be empty")
	}
	if len(trimmed) > maxMessageBytes {
		return fleet.AskOutcome{}, fleet.InvalidInput(fmt.Sprintf("question body exceeds maximum length of %d bytes", maxMessageBytes))
	}
	if len(options) > maxQuestionOptions {
		return fleet.AskOutcome{}, fleet.InvalidInput(fmt.Sprintf("question options exceed limits (max %d options, %d chars each)", maxQuestionOptions, maxQuestionOptionChars))
	}
	for _, opt := range options {
		if utf8.RuneCountInString(opt) > maxQuestionOptionChars {
			return fleet.AskOutcome{}, fleet.InvalidInput(fmt.Sprintf("question options exceed limits (max %d options, %d chars each)", maxQuestionOptions, maxQuestionOptionChars))
		}
	}

	var sessionID *fleet.SessionID
	var agentID *fleet.AgentID
	if auth, ok := caller.AgentAuth(); ok {
		if d.reg.isParkingForQuestion(auth.SessionID) {
			return fleet.AskOutcome{}, fleet.Conflict("session is already parking for a pending question")
		}
		if err := d.reg.checkQuota(auth.SessionID, quotaAsk); err != nil {
			return fleet.AskOutcome{}, err
		}
		sid := auth.SessionID
		aid := auth.AgentID
		sessionID = &sid
		agentID = &aid
	}

	questionID := fleet.NewQuestionID()
	rec, err := d.db.CreateQuestion(ctx, store.NewQuestion{
		ID:        questionID,
		SessionID: sessionID,
		AgentID:   agentID,
		Body:      trimmed,
		Options:   options,
	})
	if err != nil {
		return fleet.AskOutcome{}, err
	}

	waitCh := d.reg.registerInlineWaiter(questionID)
	d.emit(fleet.DomainEvent{Type: fleet.DomainQuestionCreated, Question: &rec})
	d.deliverQuestionOutbound(ctx, questionID, agentID, trimmed, options)

	waitSecs := d.Config().AskInlineWaitSecs
	if waitSecsOverride != nil {
		waitSecs = *waitSecsOverride
	}
	waitSecs = min(waitSecs, maxAskWaitSecs)

	if waitSecs > 0 {
		timer := time.NewTimer(time.Duration(waitSecs) * time.Second)
		select {
		case ans := <-waitCh:
			timer.Stop()
			return fleet.AskAnswered(questionID, ans), nil
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			// Client disconnected (or shutdown); still fall through to park if agent session.
		}
	}

	graceSecs := uint64(fleet.DefaultAskParkGraceSecs)
	if sessionID != nil {
		if sess, found, err := d.db.GetSession(ctx, *sessionID); err == nil && found {
			graceSecs = sess.Snapshot.Guardrails.AskParkGraceSecs
		}
	}

	answeredInRace, parkCtrl := d.reg.transitionAskToParking(questionID, sessionID)
	if answeredInRace {
		if q, found, err := d.db.GetQuestion(ctx, questionID); err == nil && found && q.Answer != nil {
			return fleet.AskAnswered(questionID, *q.Answer), nil
		}
	}

	// Commit SQLite Running -> Parking BEFORE applying ParkForHuman to controller and returning PARKED.
	if sessionID != nil && parkCtrl != nil {
		if _, err := d.db.TransitionSession(ctx, *sessionID, fleet.StatusParking, nil); err == nil {
			parkCtrl.SetStatus(fleet.StatusParking)
			if agentID != nil {
				d.emit(fleet.DomainEvent{
					Type:      fleet.DomainSessionUpdated,
					SessionID: *sessionID,
					AgentID:   *agentID,
					Status:    fleet.StatusParking,
				})
			}
		}
		parkCtrl.RequestPark(graceSecs)
	}

	return fleet.AskParked(questionID), nil
}

func (d *Daemon) AnswerQuestion(ctx context.Context, caller fleet.Caller, questionID fleet.QuestionID, answer string) (fleet.QuestionRecord, *fleet.SessionRecord, error) {
	if err := caller.RequireOperator(); err != nil {
		return fleet.QuestionRecord{}, nil, err
	}
	trimmed := strings.TrimSpace(answer)
	if trimmed == "" {
		return fleet.QuestionRecord{}, nil, fleet.InvalidInput("answer cannot be empty")
	}

	updated, err := d.db.AnswerQuestion(ctx, questionID, trimmed)
	if err != nil {
		return fleet.QuestionRecord{}, nil, err
	}
	d.emit(fleet.DomainEvent{
		Type:       fleet.DomainQuestionAnswered,
		QuestionID: updated.ID,
		Answer:     trimmed,
	})

	if d.reg.deliverAnswer(updated.ID, updated.SessionID, updated.Body, trimmed) {
		return updated, nil, nil
	}
	if updated.SessionID == nil {
		return updated, nil, nil
	}

	session, found, err := d.db.GetSession(ctx, *updated.SessionID)
	if err != nil || !found {
		return updated, nil, err
	}
	if session.Status == fleet.StatusParked {
		prompt := formatAnswerResumePrompt(updated.Body, trimmed)
		resumed, err := d.resumeSessionInternal(ctx, session.ID, prompt, fleet.SessionEventKind{
			Kind:       fleet.EventAnswer,
			QuestionID: updated.ID,
			Question:   updated.Body,
			Answer:     trimmed,
		})
		if err != nil {
			return updated, nil, err
		}
		return updated, &resumed, nil
	}
	return updated, nil, nil
}

func (d *Daemon) Notify(ctx context.Context, caller fleet.Caller, agentOverride *fleet.AgentID, body string) (fleet.NotificationID, error) {
	if err := caller.Validate(); err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return "", fleet.InvalidInput("notification body cannot be empty")
	}
	if len(trimmed) > maxMessageBytes {
		return "", fleet.InvalidInput(fmt.Sprintf("notification body exceeds maximum length of %d bytes", maxMessageBytes))
	}

	var sessionID *fleet.SessionID
	agentID := agentOverride
	if auth, ok := caller.AgentAuth(); ok {
		if err := d.reg.checkQuota(auth.SessionID, quotaNotify); err != nil {
			return "", err
		}
		sid := auth.SessionID
		aid := auth.AgentID
		sessionID = &sid
		agentID = &aid
	}
	return d.sendNotificationInternal(ctx, sessionID, agentID, fleet.NotifySourceAgent, trimmed)
}

func (d *Daemon) sendNotificationInternal(
	ctx context.Context,
	sessionID *fleet.SessionID,
	agentID *fleet.AgentID,
	source fleet.NotificationSource,
	body string,
) (fleet.NotificationID, error) {
	id := fleet.NewNotificationID()
	var externalID *string
	deliveryStatus := fleet.DeliveryLocalOnly
	var deliveryErr *string

	if d.outbound != nil {
		ext, err := d.outbound.SendNotification(ctx, agentID, body)
		if err == nil {
			externalID = ext
			deliveryStatus = fleet.DeliveryDelivered
			d.ReportTelegramDeliveryOK()
		} else {
			errStr := err.Error()
			slog.Warn("outbound notification delivery failed", "error", errStr)
			deliveryStatus = fleet.DeliveryFailed
			deliveryErr = &errStr
			d.ReportTelegramDeliveryFailure(errStr)
		}
	} else if d.Config().Telegram.Enabled {
		errStr := "Telegram enabled in config.toml but client is unavailable (check secrets.toml)"
		slog.Warn("outbound notification delivery failed", "error", errStr)
		deliveryStatus = fleet.DeliveryFailed
		deliveryErr = &errStr
		d.ReportTelegramDeliveryFailure(errStr)
	}

	forceMacOS := shouldForceMacOSFallback(source, deliveryStatus)
	if d.Config().MacOSNotifications || forceMacOS {
		title := "fleet"
		if agentID != nil {
			title = fmt.Sprintf("fleet · %s", *agentID)
		}
		SendMacOSNotification(ctx, title, body)
	}

	notif, err := d.db.CreateNotification(ctx, store.NewNotification{
		ID:             id,
		SessionID:      sessionID,
		AgentID:        agentID,
		Source:         source,
		DeliveryStatus: deliveryStatus,
		DeliveryError:  deliveryErr,
		Body:           body,
		ExternalID:     externalID,
	})
	if err != nil {
		return "", err
	}
	d.emit(fleet.DomainEvent{Type: fleet.DomainNotificationCreated, Notification: &notif})
	return id, nil
}

func (d *Daemon) deliverQuestionOutbound(ctx context.Context, qid fleet.QuestionID, agentID *fleet.AgentID, body string, options []string) {
	if d.outbound != nil {
		ext, err := d.outbound.SendQuestion(ctx, qid, agentID, body, options)
		if err == nil {
			d.ReportTelegramDeliveryOK()
			if ext != nil {
				_ = d.db.SetQuestionExternalID(ctx, qid, *ext)
			}
		} else {
			errStr := err.Error()
			slog.Warn("outbound question delivery failed", "error", errStr)
			d.ReportTelegramDeliveryFailure(errStr)
		}
	} else if d.Config().Telegram.Enabled {
		d.ReportTelegramDeliveryFailure("Telegram enabled in config.toml but client is unavailable (check secrets.toml)")
	}
	if d.Config().MacOSNotifications {
		title := "fleet question"
		if agentID != nil {
			title = fmt.Sprintf("fleet · %s", *agentID)
		}
		SendMacOSNotification(ctx, title, body)
	}
}

// --- Memory, metrics, artifacts, schedules ---

func (d *Daemon) ListMemory(caller fleet.Caller) ([]fleet.MemoryFileSummary, error) {
	if err := caller.Validate(); err != nil {
		return nil, err
	}
	return d.memory.List(), nil
}

func (d *Daemon) ListMemoryCharts(caller fleet.Caller) ([]fleet.MemoryMetricChart, error) {
	if err := caller.Validate(); err != nil {
		return nil, err
	}
	return d.memory.ListCharts(), nil
}

func (d *Daemon) ReadMemory(caller fleet.Caller, rel fleet.RelMemoryPath) (string, error) {
	if err := caller.Validate(); err != nil {
		return "", err
	}
	return d.memory.Read(rel)
}

func (d *Daemon) WriteMemory(ctx context.Context, caller fleet.Caller, rel fleet.RelMemoryPath, content string) error {
	if err := caller.AuthorizeMemoryWrite(rel, time.Now().UTC()); err != nil {
		return err
	}
	if err := d.memory.Write(ctx, rel, content); err != nil {
		return err
	}
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeMemory})
	return nil
}

func (d *Daemon) AppendMemory(ctx context.Context, caller fleet.Caller, target fleet.MemoryTarget, note string) (fleet.RelMemoryPath, error) {
	if err := caller.Validate(); err != nil {
		return "", err
	}
	var callerAgent *fleet.AgentID
	if auth, ok := caller.AgentAuth(); ok {
		a := auth.AgentID
		callerAgent = &a
	}
	rel, err := store.ResolveMemoryTarget(target, callerAgent)
	if err != nil {
		return "", err
	}
	if err := caller.AuthorizeMemoryWrite(rel, time.Now().UTC()); err != nil {
		return "", err
	}
	if err := d.memory.Append(ctx, rel, note); err != nil {
		return "", err
	}
	if auth, ok := caller.AgentAuth(); ok {
		_, _ = d.db.AppendEvent(ctx, auth.SessionID, fleet.SessionEventKind{
			Kind: fleet.EventMemory,
			Path: string(rel),
			Text: strings.TrimSpace(note),
		})
	}
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeMemory})
	return rel, nil
}

func (d *Daemon) SearchMemory(ctx context.Context, caller fleet.Caller, query string, limit int) ([]fleet.MemorySearchHit, error) {
	if err := caller.Validate(); err != nil {
		return nil, err
	}
	return d.memory.Search(ctx, query, limit)
}

func (d *Daemon) RecordMetric(ctx context.Context, caller fleet.Caller, agentOverride *fleet.AgentID, name string, value float64, unit *string, tags json.RawMessage) (fleet.MetricPoint, error) {
	if err := caller.Validate(); err != nil {
		return fleet.MetricPoint{}, err
	}
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || len(trimmed) > 128 {
		return fleet.MetricPoint{}, fleet.InvalidInput("metric name must be 1..=128 chars and value must be finite")
	}
	if unit != nil && len(*unit) > 32 {
		return fleet.MetricPoint{}, fleet.InvalidInput("metric unit exceeds 32 bytes")
	}
	if len(tags) > 4096 {
		return fleet.MetricPoint{}, fleet.InvalidInput("metric tags exceed 4096 bytes")
	}

	var agentID fleet.AgentID
	var sessionID *fleet.SessionID
	if auth, ok := caller.AgentAuth(); ok {
		if err := d.reg.checkQuota(auth.SessionID, quotaMetric); err != nil {
			return fleet.MetricPoint{}, err
		}
		agentID = auth.AgentID
		sid := auth.SessionID
		sessionID = &sid
	} else {
		if agentOverride == nil {
			return fleet.MetricPoint{}, fleet.InvalidInput("agent_id is required for operator metrics")
		}
		agentID = *agentOverride
	}

	pt, err := d.db.RecordMetric(ctx, agentID, sessionID, trimmed, value, unit, tags)
	if err != nil {
		return fleet.MetricPoint{}, err
	}
	d.emit(fleet.DomainEvent{Type: fleet.DomainMetricRecorded, Metric: &pt})
	return pt, nil
}

func (d *Daemon) ListMetrics(ctx context.Context, caller fleet.Caller, agentID *fleet.AgentID, metricName *string, limit int) ([]fleet.MetricPoint, error) {
	if err := caller.Validate(); err != nil {
		return nil, err
	}
	effectiveAgent := agentID
	if auth, ok := caller.AgentAuth(); ok && !auth.Has(fleet.CapDispatchAgents) {
		a := auth.AgentID
		effectiveAgent = &a
	}
	return d.db.ListMetrics(ctx, effectiveAgent, metricName, limit)
}

func (d *Daemon) AddArtifact(ctx context.Context, caller fleet.Caller, kind, label, location string) (fleet.ArtifactRecord, error) {
	if err := caller.Validate(); err != nil {
		return fleet.ArtifactRecord{}, err
	}
	auth, ok := caller.AgentAuth()
	if !ok {
		return fleet.ArtifactRecord{}, fleet.InvalidInput("artifact add requires an active agent session")
	}
	k := strings.TrimSpace(kind)
	l := strings.TrimSpace(label)
	if k == "" || len(k) > 64 {
		return fleet.ArtifactRecord{}, fleet.InvalidInput("artifact kind must be 1..=64 chars")
	}
	if l == "" || len(l) > 256 {
		return fleet.ArtifactRecord{}, fleet.InvalidInput("artifact label must be 1..=256 chars")
	}
	cleanLoc, err := fleet.ValidateArtifactLocation(location)
	if err != nil {
		return fleet.ArtifactRecord{}, err
	}
	if err := d.reg.checkQuota(auth.SessionID, quotaArtifact); err != nil {
		return fleet.ArtifactRecord{}, err
	}
	return d.db.AddArtifact(ctx, auth.SessionID, auth.AgentID, k, l, cleanLoc)
}

func (d *Daemon) ListArtifacts(ctx context.Context, caller fleet.Caller, idOrPrefix string) ([]fleet.ArtifactRecord, error) {
	if err := caller.Validate(); err != nil {
		return nil, err
	}
	session, err := d.db.ResolveSession(ctx, idOrPrefix)
	if err != nil {
		return nil, err
	}
	if err := caller.AuthorizeAgentScope(session.AgentID); err != nil {
		return nil, err
	}
	return d.db.ListArtifacts(ctx, session.ID)
}

func (d *Daemon) AddOneShot(ctx context.Context, caller fleet.Caller, agentID fleet.AgentID, routineID *fleet.RoutineID, runAt fleet.Timestamp, promptOverride *string) (fleet.OneShotSchedule, error) {
	if err := caller.AuthorizeAgentScope(agentID); err != nil {
		return fleet.OneShotSchedule{}, err
	}
	agent, err := d.agents.Get(agentID)
	if err != nil {
		return fleet.OneShotSchedule{}, err
	}
	if routineID != nil && agent.Routine(*routineID) == nil {
		return fleet.OneShotSchedule{}, fleet.NotFound("routine", fmt.Sprintf("%s:%s", agentID, *routineID))
	}
	sched, err := d.db.AddOneShot(ctx, fleet.NewOneShotID(), agentID, routineID, promptOverride, runAt)
	if err != nil {
		return fleet.OneShotSchedule{}, err
	}
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	return sched, nil
}

func (d *Daemon) ListOneShots(ctx context.Context, caller fleet.Caller, status *fleet.OneShotStatus) ([]fleet.OneShotSchedule, error) {
	if err := caller.Validate(); err != nil {
		return nil, err
	}
	all, err := d.db.ListOneShots(ctx, status)
	if err != nil {
		return nil, err
	}
	if auth, ok := caller.AgentAuth(); ok && !auth.Has(fleet.CapDispatchAgents) {
		filtered := make([]fleet.OneShotSchedule, 0, len(all))
		for _, os := range all {
			if os.AgentID == auth.AgentID {
				filtered = append(filtered, os)
			}
		}
		return filtered, nil
	}
	return all, nil
}

func (d *Daemon) CancelOneShot(ctx context.Context, caller fleet.Caller, id fleet.OneShotID) (bool, error) {
	if err := caller.Validate(); err != nil {
		return false, err
	}
	if caller.IsAgent() {
		st := fleet.OneShotPending
		pending, err := d.db.ListOneShots(ctx, &st)
		if err != nil {
			return false, err
		}
		var found *fleet.OneShotSchedule
		for i := range pending {
			if pending[i].ID == id {
				found = &pending[i]
				break
			}
		}
		if found == nil {
			return false, nil
		}
		if err := caller.AuthorizeAgentScope(found.AgentID); err != nil {
			return false, err
		}
	}
	cancelled, err := d.db.CancelOneShot(ctx, id)
	if err != nil {
		return false, err
	}
	if cancelled {
		d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	}
	return cancelled, nil
}

func (d *Daemon) ListQuestions(ctx context.Context, caller fleet.Caller, status *fleet.QuestionStatus, limit int) ([]fleet.QuestionRecord, error) {
	if err := caller.Validate(); err != nil {
		return nil, err
	}
	all, err := d.db.ListQuestions(ctx, status, limit)
	if err != nil {
		return nil, err
	}
	if auth, ok := caller.AgentAuth(); ok && !auth.Has(fleet.CapDispatchAgents) {
		filtered := make([]fleet.QuestionRecord, 0, len(all))
		for _, q := range all {
			if q.AgentID != nil && *q.AgentID == auth.AgentID {
				filtered = append(filtered, q)
			}
		}
		return filtered, nil
	}
	return all, nil
}

func (d *Daemon) GetQuestion(ctx context.Context, caller fleet.Caller, id fleet.QuestionID) (*fleet.QuestionRecord, error) {
	if err := caller.Validate(); err != nil {
		return nil, err
	}
	q, found, err := d.db.GetQuestion(ctx, id)
	if err != nil || !found {
		return nil, err
	}
	if auth, ok := caller.AgentAuth(); ok && !auth.Has(fleet.CapDispatchAgents) {
		if q.AgentID == nil || *q.AgentID != auth.AgentID {
			return nil, fleet.Forbidden(fmt.Sprintf("agent '%s' cannot access question '%s'", auth.AgentID, id))
		}
	}
	return &q, nil
}

func (d *Daemon) FindQuestionByExternalID(ctx context.Context, caller fleet.Caller, externalID string) (*fleet.QuestionRecord, error) {
	if err := caller.RequireOperator(); err != nil {
		return nil, err
	}
	q, found, err := d.db.FindQuestionByExternalID(ctx, externalID)
	if err != nil || !found {
		return nil, err
	}
	return &q, nil
}

func (d *Daemon) GetTelegramOffset(ctx context.Context) (int64, error) {
	return d.db.GetTelegramOffset(ctx)
}

func (d *Daemon) SetTelegramOffset(ctx context.Context, offset int64) error {
	return d.db.SetTelegramOffset(ctx, offset)
}

// --- Helpers ---

func (d *Daemon) tryResumeRecentThread(ctx context.Context, agentID fleet.AgentID, trimmed string) (*fleet.SessionRecord, *string, error) {
	cfg := d.Config()
	idleDur := time.Duration(cfg.ConversationIdleMinutes) * time.Minute
	recent, err := d.db.ListSessions(ctx, &agentID, 10)
	if err != nil {
		return nil, nil, err
	}
	var prev *fleet.SessionRecord
	for i := range recent {
		if recent[i].RoutineID == nil {
			prev = &recent[i]
			break
		}
	}
	if prev == nil {
		return nil, nil, nil
	}
	isRecent := prev.FinishedAt != nil && time.Since(prev.FinishedAt.Time) <= idleDur
	_, statErr := os.Stat(prev.Workdir)
	workdirExists := statErr == nil

	if prev.Status.IsResumable() && !prev.Status.IsFailure() && prev.NativeSessionID != nil && isRecent && workdirExists {
		resumed, err := d.resumeSessionInternal(ctx, prev.ID, trimmed, fleet.SessionEventKind{
			Kind: fleet.EventUser,
			Text: trimmed,
		})
		if err == nil {
			return &resumed, nil, nil
		}
		if fleet.IsKind(err, fleet.ErrConflict) || fleet.IsKind(err, fleet.ErrWorkspace) {
			return nil, nil, nil
		}
		return nil, nil, err
	}

	if prev.FinishedAt != nil && !isRecent {
		reason := fmt.Sprintf("Previous session was idle for over %dm; started a fresh thread with memory.", cfg.ConversationIdleMinutes)
		return nil, &reason, nil
	}
	if !workdirExists && prev.NativeSessionID != nil {
		reason := "Previous workspace was cleaned up; started a fresh thread with memory."
		return nil, &reason, nil
	}
	return nil, nil, nil
}

func shouldForceMacOSFallback(source fleet.NotificationSource, deliveryStatus fleet.DeliveryStatus) bool {
	return deliveryStatus == fleet.DeliveryFailed &&
		(source == fleet.NotifySourceDaemon || source == fleet.NotifySourceWatchdog)
}

func formatAnswerResumePrompt(question, answer string) string {
	return fmt.Sprintf("The user answered your question.\n\nQuestion: %s\nAnswer: %s\n\nContinue the task using this answer.", question, answer)
}

func formatHandoffPrompt(mode fleet.HandoffMode, brief string) string {
	switch mode {
	case fleet.HandoffAsk:
		return "Handoff mode: ASK (read-only research & Q&A).\n" +
			"Investigate without modifying files, answer concisely, and cite exact files/lines.\n\n" +
			brief
	case fleet.HandoffDesign:
		return "Handoff mode: DESIGN (interactive alignment then implementation).\n" +
			"Before writing code, resolve any open product or architectural decisions one at a time via `fleet ask`.\n" +
			"Once aligned, implement and finish with a concise status report.\n\n" +
			brief
	default:
		return "Handoff mode: SEND (autonomous execution).\n" +
			"Complete the task below end-to-end and finish with a concise plain-English status report.\n\n" +
			brief
	}
}
