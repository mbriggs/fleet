package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/harness"
	"github.com/mbriggs/fleet/internal/store"
	"github.com/mbriggs/fleet/internal/workspace"
)

const (
	approvalTimeout        = 300 * time.Second
	maxConcurrentApprovals = 8
	preCheckTimeout        = 120 * time.Second
	postCheckTimeout       = 300 * time.Second
	eventFlushInterval     = 50 * time.Millisecond
	eventFlushBatchSize    = 32
)

type sessionRunMode struct {
	isResume     bool
	resumePrompt string
	needsQueue   bool
	opening      sessionOpening
}

type parsedAggregate struct {
	SessionID  *string
	Summary    *string
	UsageDelta fleet.UsageDelta
}

func (d *Daemon) runSessionLifecycle(session fleet.SessionRecord, overlap fleet.OverlapPolicy, mode sessionRunMode, ctrl *SessionController) {
	// Use a non-cancelled DB context for lifecycle persistence so graceful daemon shutdown
	// still commits StatusCancelled cleanly before Shutdown() closes SQLite.
	dbCtx := context.Background()
	isHumanMessage := session.Trigger == fleet.TriggerMessage || session.Trigger == fleet.TriggerHandoff

	var releaseQueue func()
	if overlap == fleet.OverlapQueue && !isHumanMessage {
		rel, ok := d.reg.acquireQueueSlot(ctrl.Context(), session.AgentID, session.RoutineID)
		if !ok {
			reason := "cancelled while queued"
			if mode.isResume {
				reason = "cancelled while queued for resume"
			}
			_, _ = d.db.TransitionSession(dbCtx, session.ID, fleet.StatusCancelled, &reason)
			d.emit(fleet.DomainEvent{
				Type:      fleet.DomainSessionUpdated,
				SessionID: session.ID,
				AgentID:   session.AgentID,
				Status:    fleet.StatusCancelled,
			})
			_ = d.reg.cleanupSession(session.ID, fleet.StatusCancelled)
			return
		}
		releaseQueue = rel
		defer releaseQueue()
	}

	var finalStatus fleet.SessionStatus
	var pipeErr error
	if mode.isResume {
		finalStatus, pipeErr = d.runPipelineResume(session, mode.resumePrompt, mode.needsQueue, ctrl)
	} else {
		finalStatus, pipeErr = d.runPipelineNew(session, mode.opening, ctrl)
	}

	if pipeErr != nil {
		finalStatus = d.handlePipelineError(dbCtx, session.ID, session.AgentID, session.Snapshot, pipeErr)
	}

	qa := d.reg.cleanupSession(session.ID, finalStatus)
	d.maybeResumeQueuedAnswer(session.ID, finalStatus, qa)
}

func (d *Daemon) handlePipelineError(ctx context.Context, sid fleet.SessionID, aid fleet.AgentID, snap fleet.ExecutionSnapshot, err error) fleet.SessionStatus {
	errStr := err.Error()
	status := fleet.StatusFailed
	if fleet.IsKind(err, fleet.ErrCancelled) {
		status = fleet.StatusCancelled
	} else {
		slog.Error("session failed", "session", sid, "agent", aid, "error", errStr)
	}
	_, _ = d.db.TransitionSession(ctx, sid, status, &errStr)
	_, _ = d.db.AppendEvent(ctx, sid, fleet.SessionEventKind{Kind: fleet.EventError, Text: errStr})
	d.emit(fleet.DomainEvent{
		Type:      fleet.DomainSessionUpdated,
		SessionID: sid,
		AgentID:   aid,
		Status:    status,
	})
	d.applyCircuitOutcome(ctx, sid, aid, snap, status, &errStr)
	d.dispatchCompletionNotification(ctx, sid, aid, snap.Notify, status, nil, &errStr)
	return status
}

func (d *Daemon) maybeResumeQueuedAnswer(sid fleet.SessionID, finalStatus fleet.SessionStatus, qa *queuedAnswer) {
	if d.shutdownCtx.Err() != nil || finalStatus != fleet.StatusParked || qa == nil {
		return
	}
	prompt := formatAnswerResumePrompt(qa.QuestionBody, qa.Answer)
	if _, err := d.resumeSessionInternal(d.shutdownCtx, sid, prompt, fleet.SessionEventKind{
		Kind:       fleet.EventAnswer,
		QuestionID: qa.QuestionID,
		Question:   qa.QuestionBody,
		Answer:     qa.Answer,
	}); err != nil {
		slog.Error("failed to auto-resume parked session with queued answer", "session", sid, "error", err)
	}
}

func (d *Daemon) makePGIDCallback(sid fleet.SessionID) PGIDCallback {
	return func(pgid int32, startedAt *int64) {
		d.reg.setPGID(sid, pgid)
		// Synchronously persist PGID before awaiting child exit so crash recovery never misses it.
		p := pgid
		_ = d.db.UpdateSessionPGID(context.Background(), sid, &p, startedAt)
	}
}

func (d *Daemon) runPreCheck(session fleet.SessionRecord, preCmd string, repoPath *string, token string, cfg fleet.Config, ctrl *SessionController) (bool, error) {
	dbCtx := context.Background()
	checkDir := d.paths.Home
	if repoPath != nil {
		checkDir = *repoPath
	}
	checkEnv, err := d.buildSessionEnv(ctrl.Context(), session.ID, session.AgentID, token, session.Snapshot, nil, cfg)
	if err != nil {
		return false, err
	}
	stripAgentCredentials(checkEnv)

	outcome, err := RunShellCheck(preCmd, checkDir, checkEnv, preCheckTimeout, ctrl, d.makePGIDCallback(session.ID))
	d.reg.clearPGID(session.ID)
	_ = d.db.UpdateSessionPGID(dbCtx, session.ID, nil, nil)
	if err != nil {
		return false, err
	}

	_, _ = d.db.AppendEvent(dbCtx, session.ID, fleet.SessionEventKind{
		Kind:   fleet.EventPreCheck,
		Output: outcome.Output,
	})
	if outcome.TimedOut {
		return false, fleet.InternalErr("pre_check timed out after 120s", nil)
	}
	if outcome.ExitCode != 0 {
		code := outcome.ExitCode
		summary := fmt.Sprintf("pre_check exited with %d; skipped", code)
		if outcome.Output != "" {
			summary = fmt.Sprintf("pre_check exited with %d: %s", code, outcome.Output)
		}
		if _, err := d.db.FinishSession(dbCtx, session.ID, store.FinishSessionUpdate{
			Status:   fleet.StatusSkipped,
			Summary:  &summary,
			ExitCode: &code,
		}); err != nil {
			return false, err
		}
		d.emit(fleet.DomainEvent{
			Type:      fleet.DomainSessionUpdated,
			SessionID: session.ID,
			AgentID:   session.AgentID,
			Status:    fleet.StatusSkipped,
		})
		return false, nil
	}
	return true, nil
}

func (d *Daemon) runPipelineNew(session fleet.SessionRecord, opening sessionOpening, ctrl *SessionController) (fleet.SessionStatus, error) {
	dbCtx := context.Background()
	cfg := d.Config()
	snap := session.Snapshot
	repoPath, err := resolveRepoPath(snap.Repo)
	if err != nil {
		return "", err
	}
	token := d.reg.issueSessionToken(fleet.SessionAuth{
		SessionID:    session.ID,
		AgentID:      session.AgentID,
		Capabilities: snap.Capabilities,
	})

	if _, err := d.db.TransitionSession(dbCtx, session.ID, fleet.StatusPreparing, nil); err != nil {
		return "", err
	}
	ctrl.SetStatus(fleet.StatusPreparing)

	if snap.PreCheck != nil {
		ok, err := d.runPreCheck(session, *snap.PreCheck, repoPath, token, cfg, ctrl)
		if err != nil {
			return "", err
		}
		if !ok {
			return fleet.StatusSkipped, nil
		}
	}

	branchName := fmt.Sprintf("fleet-%s-%s", session.AgentID, session.ID.Short())
	laneWait := time.Duration(min(snap.Guardrails.TimeoutSecs, 600)) * time.Second
	lease, err := d.workspaces.Acquire(ctrl.Context(), workspace.AcquireRequest{
		Repo:            repoPath,
		FallbackWorkdir: d.paths.Home,
		Policy:          snap.WorkspacePolicy,
		Delivery:        snap.Delivery,
		BranchName:      branchName,
		DaemonPath:      cfg.DaemonPath,
		LaneWaitTimeout: laneWait,
	})
	if err != nil {
		return "", err
	}
	defer lease.Release()

	if _, err := d.db.MarkSessionRunning(dbCtx, session.ID, lease.Workdir, lease.LaneBranch, lease.EffectiveMode); err != nil {
		return "", err
	}
	ctrl.SetStatus(fleet.StatusRunning)
	d.emit(fleet.DomainEvent{
		Type:      fleet.DomainSessionUpdated,
		SessionID: session.ID,
		AgentID:   session.AgentID,
		Status:    fleet.StatusRunning,
	})

	runtimeCtx := d.assembleRuntimeContext(dbCtx, session, lease, opening)
	spec := harness.RunSpec{
		Instructions:   snap.Instructions,
		Prompt:         session.Prompt,
		Workdir:        lease.Workdir,
		Model:          snap.Model,
		Effort:         snap.Effort,
		Permissions:    snap.Permissions,
		MaxBudgetUSD:   snap.Guardrails.MaxBudgetUSD,
		ExtraArgs:      snap.ExtraArgs,
		RuntimeContext: &runtimeCtx,
		Message:        opening.Message,
	}

	return d.runHarnessAndFinalize(session.ID, session.AgentID, snap, lease, token, cfg, spec, harness.PriorUsage{}, session.LogPath, ctrl)
}

func (d *Daemon) runPipelineResume(existing fleet.SessionRecord, followupPrompt string, wasQueued bool, ctrl *SessionController) (fleet.SessionStatus, error) {
	dbCtx := context.Background()
	cfg := d.Config()
	effectiveSnap := existing.Snapshot
	if current, err := d.agents.Get(existing.AgentID); err == nil {
		effectiveSnap = existing.Snapshot.IntersectedWith(current)
	}
	repoPath, err := resolveRepoPath(effectiveSnap.Repo)
	if err != nil {
		return "", err
	}
	token := d.reg.issueSessionToken(fleet.SessionAuth{
		SessionID:    existing.ID,
		AgentID:      existing.AgentID,
		Capabilities: effectiveSnap.Capabilities,
	})

	fallbackBranch := fmt.Sprintf("fleet-%s-%s", existing.AgentID, existing.ID.Short())
	laneWait := time.Duration(min(effectiveSnap.Guardrails.TimeoutSecs, 600)) * time.Second
	lease, err := d.workspaces.Resume(ctrl.Context(), workspace.ResumeRequest{
		Workdir:         existing.Workdir,
		PrimaryRepo:     repoPath,
		LaneBranch:      existing.LaneBranch,
		FallbackBranch:  fallbackBranch,
		Mode:            existing.WorkspaceMode,
		DaemonPath:      cfg.DaemonPath,
		LaneWaitTimeout: laneWait,
	})
	if err != nil {
		return "", err
	}
	defer lease.Release()

	if wasQueued {
		if _, err := d.db.MarkSessionRunning(dbCtx, existing.ID, lease.Workdir, lease.LaneBranch, lease.EffectiveMode); err != nil {
			return "", err
		}
		ctrl.SetStatus(fleet.StatusRunning)
		d.emit(fleet.DomainEvent{
			Type:      fleet.DomainSessionUpdated,
			SessionID: existing.ID,
			AgentID:   existing.AgentID,
			Status:    fleet.StatusRunning,
		})
	}

	if lease.WorkdirRecreated {
		_ = d.db.UpdateSessionWorkspace(dbCtx, existing.ID, lease.Workdir, lease.LaneBranch)
		branchLabel := fallbackBranch
		if lease.LaneBranch != nil {
			branchLabel = *lease.LaneBranch
		}
		_, _ = d.db.AppendEvent(dbCtx, existing.ID, fleet.SessionEventKind{
			Kind: fleet.EventWorkspace,
			Text: fmt.Sprintf("re-provisioned clean worktree lane '%s' at %s", branchLabel, lease.Workdir),
		})
	}

	var nativeID *string
	if !lease.WorkdirRecreated {
		nativeID = existing.NativeSessionID
	}

	var resumeSessionID *string
	var effectivePrompt string
	var runtimeCtx *string
	if nativeID != nil {
		resumeSessionID = nativeID
		effectivePrompt = followupPrompt
	} else {
		prev := "(no prior summary recorded)"
		if existing.Summary != nil {
			prev = *existing.Summary
		}
		baseCtx := buildBaseRuntimeContext(existing.AgentID, effectiveSnap, lease)
		if trimmedInstr := strings.TrimSpace(effectiveSnap.Instructions); trimmedInstr != "" {
			baseCtx += "\n\n## Your standing instructions\n" + trimmedInstr
		}
		runtimeCtx = &baseCtx
		effectivePrompt = fmt.Sprintf(
			"Continuing prior session %s of agent '%s'.\n\nPrevious summary:\n%s\n\nFollow-up instruction:\n%s",
			existing.ID.Short(), existing.AgentID, prev, followupPrompt,
		)
	}

	model := existing.Model
	if model == nil {
		model = effectiveSnap.Model
	}
	msgCopy := followupPrompt
	spec := harness.RunSpec{
		Instructions:    effectiveSnap.Instructions,
		Prompt:          effectivePrompt,
		Workdir:         lease.Workdir,
		Model:           model,
		Effort:          effectiveSnap.Effort,
		Permissions:     effectiveSnap.Permissions,
		MaxBudgetUSD:    effectiveSnap.Guardrails.MaxBudgetUSD,
		ExtraArgs:       effectiveSnap.ExtraArgs,
		ResumeSessionID: resumeSessionID,
		RuntimeContext:  runtimeCtx,
		Message:         &msgCopy,
	}

	priorCost := 0.0
	if existing.CostUSD != nil {
		priorCost = *existing.CostUSD
	}
	prior := harness.PriorUsage{
		InputTokens:  existing.InputTokens,
		OutputTokens: existing.OutputTokens,
		CostUSD:      priorCost,
		Turns:        existing.Turns,
	}

	return d.runHarnessAndFinalize(existing.ID, existing.AgentID, effectiveSnap, lease, token, cfg, spec, prior, existing.LogPath, ctrl)
}

func (d *Daemon) runHarnessAndFinalize(
	sessionID fleet.SessionID,
	agentID fleet.AgentID,
	snap fleet.ExecutionSnapshot,
	lease *workspace.Lease,
	token string,
	cfg fleet.Config,
	spec harness.RunSpec,
	prior harness.PriorUsage,
	logPath string,
	ctrl *SessionController,
) (fleet.SessionStatus, error) {
	ctx := context.Background()
	adapter := harness.For(snap.Harness)
	cmdSpec := adapter.BuildHeadless(spec)
	env, err := d.buildSessionEnv(ctrl.Context(), sessionID, agentID, token, snap, lease, cfg)
	if err != nil {
		return "", err
	}
	maps.Copy(env, cmdSpec.Env)

	procSpec := ProcessSpec{
		Program:          cmdSpec.Program,
		Args:             cmdSpec.Args,
		Workdir:          lease.Workdir,
		Env:              env,
		StdinPayload:     cmdSpec.StdinPayload,
		InteractiveStdin: cmdSpec.InteractiveStdin,
		Timeout:          time.Duration(snap.Guardrails.TimeoutSecs) * time.Second,
	}

	var stdinCh chan string
	if cmdSpec.InteractiveStdin {
		stdinCh = make(chan string, 32)
	}
	lineCh := make(chan OutputLine, outputChannelCap)

	var maxTurns *int64
	if snap.Guardrails.MaxTurns != nil {
		t := int64(*snap.Guardrails.MaxTurns)
		maxTurns = &t
	}
	aggCh := make(chan parsedAggregate, 1)
	go func() {
		aggCh <- d.runOutputParser(sessionID, agentID, snap.Harness, maxTurns, snap.Guardrails.MaxBudgetUSD, prior, ctrl, lineCh, stdinCh)
	}()

	outcome, err := RunSupervised(procSpec, logPath, lineCh, ctrl, stdinCh, d.makePGIDCallback(sessionID))
	close(lineCh)
	agg := <-aggCh
	d.reg.clearPGID(sessionID)
	if err != nil {
		return "", err
	}

	status, exitCode, errMsg := classifyStopReason(outcome.StopReason, agg, snap)

	var postCheckPassed *bool
	if status == fleet.StatusCompleted && snap.PostCheck != nil {
		_, _ = d.db.TransitionSession(ctx, sessionID, fleet.StatusFinalizing, nil)
		ctrl.SetStatus(fleet.StatusFinalizing)
		postEnv := maps.Clone(env)
		stripAgentCredentials(postEnv)

		postOut, postErr := RunShellCheck(*snap.PostCheck, lease.Workdir, postEnv, postCheckTimeout, ctrl, d.makePGIDCallback(sessionID))
		d.reg.clearPGID(sessionID)
		_ = d.db.UpdateSessionPGID(ctx, sessionID, nil, nil)
		if postErr != nil {
			if fleet.IsKind(postErr, fleet.ErrCancelled) {
				status = fleet.StatusCancelled
				s := postErr.Error()
				errMsg = &s
			} else {
				return "", postErr
			}
		} else {
			_, _ = d.db.AppendEvent(ctx, sessionID, fleet.SessionEventKind{
				Kind:   fleet.EventPostCheck,
				Output: postOut.Output,
			})
			ok := !postOut.TimedOut && postOut.ExitCode == 0
			postCheckPassed = &ok
			if !ok {
				status = fleet.StatusFailed
				var msg string
				if postOut.TimedOut {
					msg = "post_check timed out after 300s"
				} else {
					msg = fmt.Sprintf("post_check failed (exit %d): %s", postOut.ExitCode, postOut.Output)
				}
				errMsg = &msg
			}
		}
	}

	if status == fleet.StatusCompleted && lease.EffectiveMode == fleet.ResolvedLane && lease.PrimaryRepo != nil && lease.LaneBranch != nil {
		tornDown, tdErr := d.workspaces.TeardownLaneIfUnchanged(ctx, *lease.PrimaryRepo, lease.Workdir, *lease.LaneBranch, cfg.DaemonPath)
		if tdErr != nil {
			slog.Warn("lane teardown failed", "session", sessionID, "branch", *lease.LaneBranch, "error", tdErr)
		} else if tornDown {
			_, _ = d.db.AppendEvent(ctx, sessionID, fleet.SessionEventKind{
				Kind: fleet.EventWorkspace,
				Text: fmt.Sprintf("tore down clean unchanged lane '%s'", *lease.LaneBranch),
			})
		}
	}

	if _, err := d.db.FinishSession(ctx, sessionID, store.FinishSessionUpdate{
		Status:          status,
		NativeSessionID: agg.SessionID,
		Summary:         agg.Summary,
		Error:           errMsg,
		ExitCode:        exitCode,
		UsageDelta:      agg.UsageDelta,
		DurationMS:      outcome.DurationMS,
		PostCheckPassed: postCheckPassed,
	}); err != nil {
		return "", err
	}

	d.emit(fleet.DomainEvent{
		Type:      fleet.DomainSessionUpdated,
		SessionID: sessionID,
		AgentID:   agentID,
		Status:    status,
	})
	d.applyCircuitOutcome(ctx, sessionID, agentID, snap, status, errMsg)
	d.dispatchCompletionNotification(ctx, sessionID, agentID, snap.Notify, status, agg.Summary, errMsg)
	return status, nil
}

func (d *Daemon) runOutputParser(
	sessionID fleet.SessionID,
	agentID fleet.AgentID,
	harnessKind fleet.HarnessKind,
	maxTurns *int64,
	maxBudgetUSD *float64,
	prior harness.PriorUsage,
	ctrl *SessionController,
	lineCh <-chan OutputLine,
	stdinCh chan string,
) parsedAggregate {
	ctx := context.Background()
	adapter := harness.For(harnessKind)
	parser := adapter.NewParser(prior)

	var agg parsedAggregate
	var runTurns int64
	var runCost float64
	turnCompleted := false

	approvalCtx, cancelApprovals := context.WithCancel(ctrl.Context())
	defer cancelApprovals()
	var approvalWG sync.WaitGroup
	approvalDoneCh := make(chan struct{}, maxConcurrentApprovals)
	activeApprovals := 0

	var stdinClosed bool
	closeStdin := func() {
		if stdinCh != nil && !stdinClosed {
			stdinClosed = true
			close(stdinCh)
		}
	}
	sendStdin := func(wire string) {
		if stdinCh == nil || stdinClosed {
			return
		}
		select {
		case stdinCh <- wire:
		case <-approvalCtx.Done():
		}
	}

	var pendingEvents []fleet.SessionEventKind
	flush := func() {
		if len(pendingEvents) == 0 {
			return
		}
		batch := pendingEvents
		pendingEvents = nil
		_, _ = d.db.AppendEventsBatch(ctx, sessionID, batch)
		for i := range batch {
			evCopy := batch[i]
			d.emit(fleet.DomainEvent{
				Type:      fleet.DomainSessionOutput,
				SessionID: sessionID,
				AgentID:   agentID,
				Event:     &evCopy,
			})
		}
	}

	ticker := time.NewTicker(eventFlushInterval)
	defer ticker.Stop()

	for {
		select {
		case item, ok := <-lineCh:
			if !ok {
				goto drained
			}
			if item.IsStderr {
				ev := fleet.SessionEventKind{Kind: fleet.EventStderr, Text: item.Text}
				pendingEvents = append(pendingEvents, ev)
			} else {
				parsed := parser.ParseLine(item.Text)
				if parsed.SessionID != nil {
					sid := *parsed.SessionID
					agg.SessionID = &sid
					_ = d.db.UpdateSessionNativeID(ctx, sessionID, sid)
				}
				agg.UsageDelta.InputTokens += parsed.UsageDelta.InputTokens
				agg.UsageDelta.OutputTokens += parsed.UsageDelta.OutputTokens
				agg.UsageDelta.Turns += parsed.UsageDelta.Turns
				runTurns += parsed.UsageDelta.Turns
				if parsed.UsageDelta.CostUSD != nil {
					cur := 0.0
					if agg.UsageDelta.CostUSD != nil {
						cur = *agg.UsageDelta.CostUSD
					}
					next := cur + *parsed.UsageDelta.CostUSD
					agg.UsageDelta.CostUSD = &next
					runCost += *parsed.UsageDelta.CostUSD
				}

				if maxTurns != nil && runTurns > *maxTurns {
					ctrl.RequestGuardrail(fmt.Sprintf("session exceeded max_turns guardrail (%d > %d)", runTurns, *maxTurns))
				}
				if maxBudgetUSD != nil && runCost > *maxBudgetUSD {
					ctrl.RequestGuardrail(fmt.Sprintf("session exceeded max_budget_usd guardrail ($%.3f > $%.2f)", runCost, *maxBudgetUSD))
				}
				if parsed.FinalSummary != nil {
					s := *parsed.FinalSummary
					agg.Summary = &s
				}
				for i := range parsed.Events {
					ev := parsed.Events[i]
					if ev.IsEphemeralDelta() {
						evCopy := ev
						d.emit(fleet.DomainEvent{Type: fleet.DomainSessionOutput, SessionID: sessionID, AgentID: agentID, Event: &evCopy})
					} else {
						pendingEvents = append(pendingEvents, ev)
					}
				}

				for _, req := range parsed.ApprovalRequests {
					if reason, blocked := checkApprovalPolicy(d.paths.Home, req); blocked {
						warnEv := fleet.SessionEventKind{
							Kind: fleet.EventWarning,
							Text: fmt.Sprintf("Auto-denied tool approval (%s): %s", req.Summary, reason),
						}
						pendingEvents = append(pendingEvents, warnEv)
						if wire, ok := adapter.FormatApprovalResponse(req, harness.ApprovalDecision{Allow: false, Reason: reason}); ok {
							sendStdin(wire)
						}
					} else if stdinCh != nil && !stdinClosed {
						if activeApprovals >= maxConcurrentApprovals {
							if wire, ok := adapter.FormatApprovalResponse(req, harness.ApprovalDecision{
								Allow:  false,
								Reason: "too many concurrent pending tool approvals",
							}); ok {
								sendStdin(wire)
							}
						} else {
							activeApprovals++
							approvalWG.Add(1)
							r := req
							go func() {
								defer approvalWG.Done()
								defer func() {
									select {
									case approvalDoneCh <- struct{}{}:
									default:
									}
								}()
								d.forwardToolApproval(approvalCtx, sessionID, agentID, harnessKind, r, stdinCh)
							}()
						}
					}
				}

				if parsed.TurnCompleted {
					turnCompleted = true
					if activeApprovals == 0 {
						closeStdin()
					}
				}
			}
			if len(pendingEvents) >= eventFlushBatchSize {
				flush()
			}
		case <-approvalDoneCh:
			if activeApprovals > 0 {
				activeApprovals--
			}
			if turnCompleted && activeApprovals == 0 {
				closeStdin()
			}
		case <-ticker.C:
			flush()
		}
	}

drained:
	cancelApprovals()
	// Wait briefly for in-flight approval goroutines so inlineWaiters & SQLite questions are always cleaned up.
	waitDone := make(chan struct{})
	go func() {
		approvalWG.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(1 * time.Second):
	}
	closeStdin()
	flush()

	if agg.Summary == nil {
		agg.Summary = parser.FallbackSummary()
	}
	return agg
}

func (d *Daemon) forwardToolApproval(
	ctx context.Context,
	sessionID fleet.SessionID,
	agentID fleet.AgentID,
	harnessKind fleet.HarnessKind,
	req harness.ApprovalRequest,
	stdinCh chan<- string,
) {
	qid := fleet.NewQuestionID()
	body := "Approve tool call?\n" + req.Summary
	options := []string{"Allow", "Deny"}
	sidCopy := sessionID
	aidCopy := agentID

	rec, err := d.db.CreateQuestion(d.shutdownCtx, store.NewQuestion{
		ID:        qid,
		SessionID: &sidCopy,
		AgentID:   &aidCopy,
		Body:      body,
		Options:   options,
	})
	if err != nil {
		slog.Error("failed to create approval gate question", "session", sessionID, "error", err)
		if wire, ok := harness.For(harnessKind).FormatApprovalResponse(req, harness.ApprovalDecision{
			Allow:  false,
			Reason: "failed to create operator approval gate",
		}); ok {
			select {
			case stdinCh <- wire:
			case <-ctx.Done():
			}
		}
		return
	}

	waitCh := d.reg.registerInlineWaiter(qid)
	d.emit(fleet.DomainEvent{Type: fleet.DomainQuestionCreated, Question: &rec})
	d.deliverQuestionOutbound(d.shutdownCtx, qid, &aidCopy, body, options)

	timer := time.NewTimer(approvalTimeout)
	defer timer.Stop()

	var decision harness.ApprovalDecision
	var answered bool
	select {
	case ans := <-waitCh:
		decision = classifyApprovalAnswer(ans)
		answered = true
	case <-timer.C:
		decision = harness.ApprovalDecision{
			Allow:  false,
			Reason: fmt.Sprintf("operator approval timed out after %ds", int(approvalTimeout.Seconds())),
		}
	case <-ctx.Done():
		decision = harness.ApprovalDecision{
			Allow:  false,
			Reason: "session cancelled",
		}
	case <-d.shutdownCtx.Done():
		decision = harness.ApprovalDecision{
			Allow:  false,
			Reason: "daemon shutting down",
		}
	}

	if !answered {
		// Always remove inline waiter and expire pending question on abort/timeout/shutdown.
		d.reg.removeInlineWaiter(qid)
		_, _ = d.db.ExpireQuestion(context.Background(), qid)
	}

	answerLabel := "Allow"
	if !decision.Allow {
		answerLabel = fmt.Sprintf("Deny (%s)", decision.Reason)
	}
	ev := fleet.SessionEventKind{
		Kind:       fleet.EventAnswer,
		QuestionID: qid,
		Question:   body,
		Answer:     answerLabel,
	}
	_, _ = d.db.AppendEvent(context.Background(), sessionID, ev)
	d.emit(fleet.DomainEvent{Type: fleet.DomainSessionOutput, SessionID: sessionID, AgentID: agentID, Event: &ev})

	if ctx.Err() == nil {
		if wire, ok := harness.For(harnessKind).FormatApprovalResponse(req, decision); ok {
			select {
			case stdinCh <- wire:
			case <-ctx.Done():
			}
		}
	}
}

func (d *Daemon) applyCircuitOutcome(ctx context.Context, sid fleet.SessionID, aid fleet.AgentID, snap fleet.ExecutionSnapshot, status fleet.SessionStatus, errMsg *string) {
	res, err := d.db.RecordCircuitOutcome(ctx, aid, snap.RoutineID, status, snap.Guardrails.MaxConsecutiveFailures, errMsg)
	if err != nil || !res.NewlyTripped {
		return
	}
	target := string(aid)
	kind := "Agent"
	if snap.RoutineID != nil {
		target = fmt.Sprintf("%s:%s", aid, *snap.RoutineID)
		kind = "Routine"
	}
	latestErr := "unknown"
	if errMsg != nil {
		latestErr = *errMsg
	}
	msg := fmt.Sprintf(
		"Circuit breaker tripped for '%s' after %d consecutive failures (latest: %s). %s auto-paused until unpaused.",
		target, res.Runtime.ScheduleState.ConsecutiveFailures, latestErr, kind,
	)
	sidCopy := sid
	aidCopy := aid
	_, _ = d.sendNotificationInternal(ctx, &sidCopy, &aidCopy, fleet.NotifySourceDaemon, msg)
}

func (d *Daemon) dispatchCompletionNotification(
	ctx context.Context,
	sid fleet.SessionID,
	aid fleet.AgentID,
	policy fleet.NotifyPolicy,
	status fleet.SessionStatus,
	summary *string,
	errMsg *string,
) {
	sidCopy := sid
	aidCopy := aid
	switch {
	case policy == fleet.NotifyAlways && status != fleet.StatusParked:
		body := ""
		if summary != nil {
			body = *summary
		}
		text := strings.TrimSpace(fmt.Sprintf("Finished with status `%s`.\n%s", status, body))
		_, _ = d.sendNotificationInternal(ctx, &sidCopy, &aidCopy, fleet.NotifySourceDaemon, text)
	case policy == fleet.NotifyQuiet && status.IsFailure():
		detail := "unknown failure"
		if errMsg != nil {
			detail = *errMsg
		}
		text := fmt.Sprintf("Session failed (%s): %s", status, detail)
		_, _ = d.sendNotificationInternal(ctx, &sidCopy, &aidCopy, fleet.NotifySourceDaemon, text)
	}
}

func (d *Daemon) assembleRuntimeContext(ctx context.Context, session fleet.SessionRecord, lease *workspace.Lease, opening sessionOpening) string {
	var b strings.Builder
	b.WriteString(buildBaseRuntimeContext(session.AgentID, session.Snapshot, lease))

	if trimmed := strings.TrimSpace(session.Snapshot.Instructions); trimmed != "" {
		switch session.Trigger {
		case fleet.TriggerMessage:
			b.WriteString("\n\n## Your standing instructions\nThese define your role. The user has sent you a message; answer it, and only run the full routine below if they ask for it.\n\n")
			b.WriteString(trimmed)
		case fleet.TriggerHandoff:
			b.WriteString("\n\n## Your standing instructions\nFollow these repository and agent instructions while completing the handoff below.\n\n")
			b.WriteString(trimmed)
		}
	}

	notesPath := fleet.MemoryPathForAgent(session.AgentID)
	agentNotes := ""
	if content, ok, err := d.memory.ReadOptional(notesPath); err == nil && ok {
		agentNotes = content
	}
	sharedMemory, _ := d.memory.LoadSharedContext()
	routines, fleetAgents := d.loadBriefingTopology(ctx, session.AgentID)

	aid := session.AgentID
	recent, _ := d.db.ListSessions(ctx, &aid, 40)
	eventsMap := d.loadBriefingEvents(ctx, session.ID, recent)

	bundled := make([]fleet.SessionWithEvents, len(recent))
	for i := range recent {
		bundled[i] = fleet.SessionWithEvents{
			Session: recent[i],
			Events:  eventsMap[recent[i].ID],
		}
	}

	briefing := fleet.BuildBriefing(fleet.BriefingInput{
		AgentID:          session.AgentID,
		CurrentSessionID: session.ID,
		AgentNotesPath:   string(notesPath),
		AgentNotes:       agentNotes,
		SharedMemory:     sharedMemory,
		Routines:         routines,
		FleetAgents:      fleetAgents,
		RecentSessions:   bundled,
	})
	if briefing.Text != "" {
		b.WriteString("\n\n")
		b.WriteString(briefing.Text)
	}

	ev := fleet.SessionEventKind{
		Kind:            fleet.EventBriefing,
		Summary:         briefing.Summary(),
		CarriedMessages: briefing.CarriedMessages,
		Running:         briefing.Running,
		MemoryFiles:     briefing.MemoryFiles,
		ResetReason:     opening.ResetReason,
	}
	_, _ = d.db.AppendEvent(ctx, session.ID, ev)
	d.emit(fleet.DomainEvent{Type: fleet.DomainSessionOutput, SessionID: session.ID, AgentID: session.AgentID, Event: &ev})

	return b.String()
}

func (d *Daemon) loadBriefingEvents(ctx context.Context, currentID fleet.SessionID, recent []fleet.SessionRecord) map[fleet.SessionID][]fleet.SessionEvent {
	out := map[fleet.SessionID][]fleet.SessionEvent{}
	var runningIDs, historyIDs []fleet.SessionID
	for _, s := range recent {
		if s.ID == currentID {
			continue
		}
		if s.Status.IsExecuting() {
			runningIDs = append(runningIDs, s.ID)
		} else {
			historyIDs = append(historyIDs, s.ID)
		}
	}
	if len(runningIDs) > 0 {
		if batch, err := d.db.ListEventsBatch(ctx, runningIDs, 200); err == nil {
			maps.Copy(out, batch)
		}
	}
	collected := 0
	for i := 0; i < len(historyIDs) && collected < fleet.BriefingMessages; i += 4 {
		end := min(i+4, len(historyIDs))
		chunk := historyIDs[i:end]
		batch, err := d.db.ListEventsBatch(ctx, chunk, 400)
		if err != nil {
			break
		}
		for _, sid := range chunk {
			if evs, ok := batch[sid]; ok {
				collected += len(fleet.ConversationLines(evs))
			}
		}
		maps.Copy(out, batch)
	}
	return out
}

func (d *Daemon) loadBriefingTopology(ctx context.Context, agentID fleet.AgentID) ([]fleet.RoutineBriefingItem, []fleet.FleetAgentBriefingItem) {
	agent, err := d.agents.Get(agentID)
	if err != nil {
		return nil, nil
	}
	rtMap, _ := d.db.ListRoutineRuntimesForAgent(ctx, agentID)
	routines := make([]fleet.RoutineBriefingItem, 0, len(agent.Routines))
	for _, r := range agent.Routines {
		rt, hasRT := rtMap[r.Meta.Name]
		routines = append(routines, fleet.RoutineBriefingItem{
			Name:           r.Meta.Name,
			Description:    r.Meta.Description,
			Schedule:       r.Meta.Schedule,
			Paused:         hasRT && rt.ScheduleState.IsPaused(),
			CircuitTripped: hasRT && rt.ScheduleState.IsCircuitTripped(),
		})
	}

	var fleetAgents []fleet.FleetAgentBriefingItem
	if agent.Meta.Kind() == fleet.AgentKindOps {
		summaries, _ := d.listAgentSummariesInternal(ctx)
		for _, s := range summaries {
			if s.Agent.Meta.Name == agentID {
				continue
			}
			tripped := 0
			if s.Runtime.ScheduleState.IsCircuitTripped() {
				tripped++
			}
			rNames := make([]fleet.RoutineID, len(s.Routines))
			for i, r := range s.Routines {
				rNames[i] = r.Routine.Meta.Name
				if r.Runtime.ScheduleState.IsCircuitTripped() {
					tripped++
				}
			}
			fleetAgents = append(fleetAgents, fleet.FleetAgentBriefingItem{
				Name:             s.Agent.Meta.Name,
				Kind:             s.Kind,
				Repo:             s.Agent.Meta.Repo,
				Routines:         rNames,
				RunningSessions:  s.Running,
				Paused:           s.Runtime.ScheduleState.IsPaused(),
				TrippedRoutines:  tripped,
				PendingQuestions: s.Waiting,
				LastStatus:       s.LastStatus,
			})
		}
	}
	return routines, fleetAgents
}

func buildBaseRuntimeContext(agentID fleet.AgentID, snap fleet.ExecutionSnapshot, lease *workspace.Lease) string {
	var deliveryHint string
	switch snap.Delivery {
	case fleet.DeliveryPR:
		deliveryHint = "Delivery policy: PR (work in this branch/lane; open a PR, do not push main)."
	case fleet.DeliveryMain:
		deliveryHint = "Delivery policy: main (commit and push to main via hallpass)."
	default:
		deliveryHint = "Delivery policy: report (read-only; do not mutate git branches)."
	}
	laneHint := fmt.Sprintf("Workspace mode: %s.", lease.EffectiveMode)
	if lease.LaneBranch != nil {
		laneHint = fmt.Sprintf("Workspace: isolated worktree lane on branch '%s'.", *lease.LaneBranch)
	}
	routineLine := ""
	if snap.RoutineID != nil {
		routineLine = fmt.Sprintf("Active routine: `%s`.\n", *snap.RoutineID)
	}
	return fmt.Sprintf(
		"You are running inside `fleet` as the `%s` agent.\n"+
			"%s%s\n"+
			"%s\n"+
			"Your own notes live in `memory/agents/%s.md`.\n"+
			"Always store durable facts, cursors, and decisions via `fleet memory append \"<note>\" [--agent|--long-term|--daily]` rather than harness-native memory.\n\n"+
			"Available `fleet` CLI commands (automatically scoped to this session):\n"+
			"- `fleet ask \"<question>\" [--option A --option B]` — ask the human when judgment is required; if it prints PARKED (exit 75), end your turn immediately.\n"+
			"- `fleet notify \"<message>\"` — send an async update on actionable findings.\n"+
			"- `fleet memory show|append|search ...` — read, append, or search Markdown memory.\n"+
			"- `fleet routine list|init|show|edit|delete ...` — manage routine definitions.\n"+
			"- `fleet run|pause|unpause <agent>[:<routine>]` — trigger, pause, or resume routines.\n"+
			"- `fleet metric record <name> <value> [--unit <unit>]` — record time-series metrics.\n"+
			"- `fleet artifact add <kind> <label> <url-or-path>` — attach PR URLs or reports.",
		agentID, routineLine, laneHint, deliveryHint, agentID,
	)
}

func (d *Daemon) buildSessionEnv(
	ctx context.Context,
	sessionID fleet.SessionID,
	agentID fleet.AgentID,
	runToken string,
	snap fleet.ExecutionSnapshot,
	lease *workspace.Lease,
	cfg fleet.Config,
) (map[string]string, error) {
	env := map[string]string{}
	if lease != nil {
		for k, v := range lease.Env {
			if !fleet.IsDangerousEnvKey(k) {
				env[k] = v
			}
		}
	}
	for k, v := range snap.Env {
		if !fleet.IsDangerousEnvKey(k) {
			env[k] = v
		}
	}

	if len(snap.Secrets) > 0 {
		secStore, err := store.LoadSecrets(d.paths.SecretsFile)
		if err != nil {
			return nil, err
		}
		resolved, err := secStore.ResolveMany(ctx, snap.Secrets, cfg.DaemonPath)
		if err != nil {
			return nil, err
		}
		for _, key := range snap.Secrets {
			if val, ok := resolved[string(key)]; ok {
				env[string(key)] = val
			} else {
				slog.Warn("declared secret missing from secrets.toml", "agent", agentID, "secret", key)
			}
		}
	}

	// Scrub operator IPC/home overrides that could come from worktree.env or snap.Env.
	for _, k := range []string{"FLEET_ADMIN_SOCKET", "FLEET_SOCKET", "FLEET_HOME", "FLEET_AGENTS_DIR", "FLEET_JOBS_DIR", "FLEET_PORT"} {
		delete(env, k)
	}

	applyBaseOSEnv(env)
	rawPath := os.Getenv("PATH")
	if cfg.DaemonPath != nil && strings.TrimSpace(*cfg.DaemonPath) != "" {
		rawPath = *cfg.DaemonPath
	}
	safePath := store.SanitizeSearchPath(rawPath)
	if safePath == "" {
		safePath = "/usr/bin:/bin"
	}
	env["PATH"] = safePath

	// Authoritative fleet runtime env pointing strictly to agent.sock.
	env["FLEET_AGENT_SOCKET"] = d.paths.AgentSocket
	env["FLEET_RUN_ID"] = string(sessionID)
	env["FLEET_AGENT_ID"] = string(agentID)
	if snap.RoutineID != nil {
		env["FLEET_ROUTINE_ID"] = string(*snap.RoutineID)
	}
	env["FLEET_RUN_TOKEN"] = runToken
	return env, nil
}

func applyBaseOSEnv(env map[string]string) {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		env["HOME"] = home
	}
	if u := currentOSUsername(); u != "" {
		env["USER"] = u
		env["LOGNAME"] = u
	}
	for _, key := range []string{"XDG_CONFIG_HOME", "TMPDIR", "LANG"} {
		if val := os.Getenv(key); val != "" {
			env[key] = val
		}
	}
}

func stripAgentCredentials(env map[string]string) {
	delete(env, "FLEET_RUN_TOKEN")
	delete(env, "FLEET_AGENT_SOCKET")
}

func classifyApprovalAnswer(answer string) harness.ApprovalDecision {
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "allow", "yes", "y", "approve", "ok":
		return harness.ApprovalDecision{Allow: true}
	default:
		return harness.ApprovalDecision{
			Allow:  false,
			Reason: fmt.Sprintf("Denied by operator (%s)", strings.TrimSpace(answer)),
		}
	}
}

// checkApprovalPolicy auto-denies any tool call referencing protected Fleet operator resources.
func checkApprovalPolicy(fleetHome string, req harness.ApprovalRequest) (string, bool) {
	canonicalHome := ""
	if resolved, err := filepath.EvalSymlinks(fleetHome); err == nil {
		canonicalHome = resolved
	}
	candidates := []string{req.Summary}
	if len(req.ToolInput) > 0 {
		var val any
		if err := json.Unmarshal(req.ToolInput, &val); err == nil {
			collectJSONStrings(val, &candidates)
		}
	}
	for _, text := range candidates {
		if reason, blocked := matchesProtectedFleetTarget(text, fleetHome, canonicalHome); blocked {
			return reason, true
		}
	}
	return "", false
}

func collectJSONStrings(v any, out *[]string) {
	switch x := v.(type) {
	case string:
		*out = append(*out, x)
	case []any:
		for _, item := range x {
			collectJSONStrings(item, out)
		}
	case map[string]any:
		for _, val := range x {
			collectJSONStrings(val, out)
		}
	}
}

func matchesProtectedFleetTarget(text, rawHome, canonicalHome string) (string, bool) {
	for _, marker := range []string{
		"FLEET_ADMIN_SOCKET",
		"admin.sock",
		"web.token",
		"web.cookie",
		"secrets.toml",
		"daemon.lock",
		"fleet.db",
	} {
		if strings.Contains(text, marker) {
			return fmt.Sprintf("tool input references protected Fleet operator resource '%s'", marker), true
		}
	}
	for _, home := range []string{rawHome, canonicalHome} {
		homeTrimmed := strings.TrimRight(home, "/")
		if homeTrimmed == "" {
			continue
		}
		for _, sub := range []string{"/agents", "/config.toml", "/secrets.toml", "/fleet.db", "/admin.sock"} {
			full := homeTrimmed + sub
			if strings.Contains(text, full) {
				return fmt.Sprintf("tool input targets protected Fleet operator path '%s'", full), true
			}
		}
	}
	return "", false
}

func checkPostDrainGuardrails(agg parsedAggregate, snap fleet.ExecutionSnapshot) *string {
	if snap.Guardrails.MaxTurns != nil && agg.UsageDelta.Turns > int64(*snap.Guardrails.MaxTurns) {
		msg := fmt.Sprintf("session exceeded max_turns guardrail (%d > %d)", agg.UsageDelta.Turns, *snap.Guardrails.MaxTurns)
		return &msg
	}
	runCost := 0.0
	if agg.UsageDelta.CostUSD != nil {
		runCost = *agg.UsageDelta.CostUSD
	}
	if snap.Guardrails.MaxBudgetUSD != nil && runCost > *snap.Guardrails.MaxBudgetUSD {
		msg := fmt.Sprintf("session exceeded max_budget_usd guardrail ($%.3f > $%.2f)", runCost, *snap.Guardrails.MaxBudgetUSD)
		return &msg
	}
	return nil
}

func classifyStopReason(reason StopReason, agg parsedAggregate, snap fleet.ExecutionSnapshot) (fleet.SessionStatus, *int32, *string) {
	switch reason.Kind {
	case StopExited:
		code := reason.ExitCode
		if code == 0 {
			if msg := checkPostDrainGuardrails(agg, snap); msg != nil {
				return fleet.StatusFailed, &code, msg
			}
			return fleet.StatusCompleted, &code, nil
		}
		msg := fmt.Sprintf("harness exited with status %d", code)
		return fleet.StatusFailed, &code, &msg
	case StopTimedOut:
		msg := fmt.Sprintf("session exceeded timeout of %ds", snap.Guardrails.TimeoutSecs)
		return fleet.StatusTimedOut, nil, &msg
	case StopCancelled:
		msg := "cancelled by user"
		return fleet.StatusCancelled, nil, &msg
	case StopParkedForHuman:
		if msg := checkPostDrainGuardrails(agg, snap); msg != nil {
			return fleet.StatusFailed, nil, msg
		}
		return fleet.StatusParked, nil, nil
	case StopGuardrailExceeded:
		msg := reason.Reason
		return fleet.StatusFailed, nil, &msg
	default:
		msg := "unknown stop reason"
		return fleet.StatusFailed, nil, &msg
	}
}

func resolveRepoPath(repo *string) (*string, error) {
	if repo == nil {
		return nil, nil
	}
	expanded, err := fleet.ExpandTilde(*repo)
	if err != nil {
		return nil, err
	}
	return &expanded, nil
}
