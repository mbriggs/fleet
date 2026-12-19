package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/store"
)

type sessionOpening struct {
	Message      *string
	ResetReason  *string
	ReplyChannel *string
}

type resumeOpts struct {
	fromAnswer   bool
	preApproved  *fleet.ToolApprovalMeta
	replyChannel *string
}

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
	snap, prompt := runInput(agent, nil, promptOverride)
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
	snap, prompt := runInput(agent, routine, promptOverride)
	return d.enqueueSession(ctx, agent, snap, routine.Meta.Overlap, effectiveTrigger, nil, prompt, sessionOpening{}, nil)
}

// Model harnesses read Prompt. Script harnesses execute only the saved
// script and expose the caller's prompt as data in FLEET_PROMPT.
func runInput(agent fleet.AgentDef, routine *fleet.RoutineDef, override *string) (fleet.ExecutionSnapshot, string) {
	var snap fleet.ExecutionSnapshot
	if routine == nil {
		snap = fleet.SnapshotFromAgent(agent, nil)
	} else {
		snap = fleet.SnapshotFromRoutine(agent, *routine)
	}
	if override == nil {
		return snap, snap.Instructions
	}
	if snap.Harness == fleet.HarnessScript {
		return snap, *override
	}
	// A rehearsal replaces the scheduled task, including on a fresh resume.
	// Keep the caller's text out of the standing instructions.
	snap.Instructions = agent.Instructions
	if rules := strings.TrimSpace(agent.Instructions); rules != "" {
		return snap, rules + "\n\n## Task for this run\n" + *override
	}
	return snap, *override
}

func (d *Daemon) triggerOneShot(ctx context.Context, oneShotID fleet.OneShotID, agentID fleet.AgentID, routineID *fleet.RoutineID, promptOverride *string) (fleet.SessionRecord, error) {
	agent, err := d.agents.Get(agentID)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	var routine *fleet.RoutineDef
	overlap := agent.Meta.Overlap
	if routineID != nil {
		routine = agent.Routine(*routineID)
		if routine == nil {
			return fleet.SessionRecord{}, fleet.NotFound("routine", fmt.Sprintf("%s:%s", agentID, *routineID))
		}
		overlap = routine.Meta.Overlap
	}
	snap, prompt := runInput(agent, routine, promptOverride)
	return d.enqueueSession(ctx, agent, snap, overlap, fleet.TriggerOneShot, nil, prompt, sessionOpening{}, &oneShotID)
}

func (d *Daemon) SendMessage(ctx context.Context, caller fleet.Caller, agentID fleet.AgentID, text string, mode *fleet.HandoffMode) (fleet.SessionRecord, error) {
	return d.sendMessageInternal(ctx, caller, agentID, text, mode, nil)
}

// SendTelegramMessage dispatches a Telegram message to a conversational agent (such as ops),
// coalescing rapid follow-ups while busy and persisting durable Telegram reply delivery.
func (d *Daemon) SendTelegramMessage(ctx context.Context, caller fleet.Caller, agentID fleet.AgentID, text string) (fleet.SessionRecord, error) {
	ch := replyChannelTelegram
	return d.sendMessageInternal(ctx, caller, agentID, text, nil, &ch)
}

func (d *Daemon) sendMessageInternal(
	ctx context.Context,
	caller fleet.Caller,
	agentID fleet.AgentID,
	text string,
	mode *fleet.HandoffMode,
	replyChannel *string,
) (fleet.SessionRecord, error) {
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
		return d.enqueueSession(ctx, agent, snap, agent.Meta.Overlap, fleet.TriggerHandoff, &handoffMode, prompt, sessionOpening{
			Message:      &msgCopy,
			ReplyChannel: replyChannel,
		}, nil)
	}

	if agent.Meta.Overlap == fleet.OverlapQueue {
		unlock := d.reg.lockAgentDispatch(agentID)
		defer unlock()

		active, err := d.db.FindExecutingConversationSession(ctx, agentID)
		if err != nil {
			return fleet.SessionRecord{}, err
		}
		if active != nil {
			if _, err := d.db.EnqueuePendingMessage(ctx, agentID, trimmed, replyChannel); err != nil {
				return fleet.SessionRecord{}, err
			}
			return *active, nil
		}
		pending, err := d.db.ClaimPendingMessages(ctx, agentID)
		if err != nil {
			return fleet.SessionRecord{}, err
		}
		if len(pending) > 0 {
			trimmed, replyChannel = coalescePendingMessages(pending, &trimmed, replyChannel)
		}
	}

	return d.dispatchConversationTurn(ctx, agent, trimmed, replyChannel)
}

func (d *Daemon) dispatchConversationTurn(ctx context.Context, agent fleet.AgentDef, text string, replyChannel *string) (fleet.SessionRecord, error) {
	resumed, resetReason, err := d.tryResumeRecentThread(ctx, agent.Meta.Name, text, replyChannel)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	if resumed != nil {
		return *resumed, nil
	}

	snap := fleet.SnapshotFromAgent(agent, nil)
	msgCopy := text
	return d.enqueueSession(ctx, agent, snap, agent.Meta.Overlap, fleet.TriggerMessage, nil, text, sessionOpening{
		Message:      &msgCopy,
		ResetReason:  resetReason,
		ReplyChannel: replyChannel,
	}, nil)
}

func coalescePendingMessages(pending []fleet.PendingMessage, extraText *string, extraChannel *string) (string, *string) {
	parts := make([]string, 0, len(pending)+1)
	replyChan := extraChannel
	for _, m := range pending {
		if t := strings.TrimSpace(m.Body); t != "" {
			parts = append(parts, t)
		}
		if m.ReplyChannel != nil && *m.ReplyChannel == replyChannelTelegram {
			ch := replyChannelTelegram
			replyChan = &ch
		}
	}
	if extraText != nil {
		if t := strings.TrimSpace(*extraText); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n\n"), replyChan
}

func (d *Daemon) drainPendingMessages(agentID fleet.AgentID, _ fleet.SessionID) {
	if d.shutdownCtx.Err() != nil {
		return
	}
	unlock := d.reg.lockAgentDispatch(agentID)
	defer unlock()

	ctx := d.shutdownCtx
	active, err := d.db.FindExecutingConversationSession(ctx, agentID)
	if err != nil || active != nil {
		return
	}
	pending, err := d.db.ClaimPendingMessages(ctx, agentID)
	if err != nil || len(pending) == 0 {
		return
	}
	agent, err := d.agents.Get(agentID)
	if err != nil {
		slog.Warn("dropping pending messages for missing agent", "agent", agentID, "count", len(pending), "error", err)
		return
	}
	text, replyChan := coalescePendingMessages(pending, nil, nil)
	if text == "" {
		return
	}
	if _, err := d.dispatchConversationTurn(ctx, agent, text, replyChan); err != nil {
		slog.Warn("failed dispatching coalesced messages; re-enqueueing", "agent", agentID, "error", err)
		_, _ = d.db.EnqueuePendingMessage(context.Background(), agentID, text, replyChan)
	}
}

func (d *Daemon) drainOrphanedPendingMessages(ctx context.Context) {
	agents, err := d.db.ListAgentsWithPendingMessages(ctx)
	if err != nil {
		slog.Warn("listing pending messages failed", "error", err)
		return
	}
	for _, aid := range agents {
		d.drainPendingMessages(aid, "")
	}
}

// ReplayQueuedSessions launches any unstarted queued sessions left persisted across a daemon restart.
func (d *Daemon) ReplayQueuedSessions(ctx context.Context) {
	queued, err := d.db.ListUnstartedQueuedSessions(ctx)
	if err != nil {
		slog.Warn("listing unstarted queued sessions failed", "error", err)
		return
	}
	for _, sess := range queued {
		ctrl := NewSessionController(d.shutdownCtx, fleet.StatusQueued)
		if err := d.reg.reserveSlot(sess.ID, ctrl); err != nil {
			continue
		}
		overlap := fleet.OverlapQueue
		if agent, err := d.agents.Get(sess.AgentID); err == nil {
			overlap = agent.Meta.Overlap
			if sess.RoutineID != nil {
				if r := agent.Routine(*sess.RoutineID); r != nil {
					overlap = r.Meta.Overlap
				}
			}
		}
		var opening sessionOpening
		if sess.Trigger == fleet.TriggerMessage || sess.Trigger == fleet.TriggerHandoff {
			msg := sess.Prompt
			opening.Message = &msg
		}
		opening.ReplyChannel = sess.ReplyChannel
		sessCopy := sess
		d.spawnBackground(func() {
			d.runSessionLifecycle(sessCopy, overlap, sessionRunMode{opening: opening}, ctrl)
		})
	}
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
	}, resumeOpts{})
}

func (d *Daemon) resumeSessionInternal(ctx context.Context, sessionID fleet.SessionID, followupPrompt string, openingEvent fleet.SessionEventKind, opts resumeOpts) (fleet.SessionRecord, error) {
	existing, found, err := d.db.GetSession(ctx, sessionID)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	if !found {
		return fleet.SessionRecord{}, fleet.NotFound("session", string(sessionID))
	}
	if !existing.Status.IsResumable() || (opts.fromAnswer && existing.Status != fleet.StatusParked) {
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
	if opts.fromAnswer {
		marked, err = d.db.ResumeAnswered(ctx, existing, openingEvent.QuestionID, initialStatus)
	} else if needsQueue {
		marked, err = d.db.TransitionSession(ctx, existing.ID, fleet.StatusQueued, nil)
	} else {
		marked, err = d.db.MarkSessionRunning(ctx, existing.ID, existing.Workdir, existing.LaneBranch, existing.WorkspaceMode)
	}
	if err != nil {
		d.reg.releaseSlot(existing.ID)
		return fleet.SessionRecord{}, err
	}

	if opts.replyChannel != nil {
		_ = d.db.SetSessionReplyChannel(ctx, existing.ID, opts.replyChannel)
		marked.ReplyChannel = opts.replyChannel
		existing.ReplyChannel = opts.replyChannel
	}
	_, _ = d.db.AppendEvent(ctx, existing.ID, openingEvent)
	d.emit(fleet.DomainEvent{
		Type:      fleet.DomainSessionUpdated,
		SessionID: existing.ID,
		AgentID:   existing.AgentID,
		Status:    marked.Status,
	})

	d.spawnBackground(func() {
		d.runSessionLifecycle(existing, overlap, sessionRunMode{
			isResume:     true,
			resumePrompt: followupPrompt,
			needsQueue:   needsQueue,
			preApproved:  opts.preApproved,
		}, ctrl)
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
	case fleet.WorkspaceAuto, fleet.WorkspaceReadonly:
		initialMode = fleet.ResolvedReadonly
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
		ReplyChannel:  opening.ReplyChannel,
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

func (d *Daemon) tryResumeRecentThread(ctx context.Context, agentID fleet.AgentID, trimmed string, replyChannel *string) (*fleet.SessionRecord, *string, error) {
	cfg := d.Config()
	idleDur := fleet.SafeMinutesDuration(cfg.ConversationIdleMinutes)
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
		}, resumeOpts{replyChannel: replyChannel})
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
