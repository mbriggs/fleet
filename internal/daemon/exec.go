package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/harness"
	"github.com/mbriggs/fleet/internal/store"
	"github.com/mbriggs/fleet/internal/workspace"
)

const (
	maxConcurrentApprovals       = 8
	preCheckTimeout              = 120 * time.Second
	postCheckTimeout             = 300 * time.Second
	eventFlushInterval           = 50 * time.Millisecond
	eventFlushBatchSize          = 32
	maxHarnessFailureDetailChars = 1200
)

type sessionRunMode struct {
	isResume     bool
	resumePrompt string
	needsQueue   bool
	opening      sessionOpening
	preApproved  *fleet.ToolApprovalMeta
}

type parsedAggregate struct {
	SessionID    *string
	Summary      *string
	ErrorMessage *string
	StderrTail   *string
	UsageDelta   fleet.UsageDelta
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
		state := resumeRunning
		if mode.needsQueue {
			state = resumeQueued
		}
		finalStatus, pipeErr = d.runPipelineResume(session, mode.resumePrompt, state, mode.preApproved, ctrl)
	} else {
		finalStatus, pipeErr = d.runPipelineNew(session, mode.opening, ctrl)
	}

	if pipeErr != nil {
		finalStatus = d.handlePipelineError(dbCtx, session.ID, session.AgentID, session.Snapshot, pipeErr)
	}

	qa := d.reg.cleanupSession(session.ID, finalStatus)
	d.maybeResumeQueuedAnswer(session.ID, finalStatus, qa)
	if finalStatus != fleet.StatusParked {
		if finalRec, found, err := d.db.GetSession(dbCtx, session.ID); err == nil && found {
			d.enqueueAndDeliverSessionReply(dbCtx, finalRec)
			if needsFailurePatrol(finalRec) {
				if err := d.queueFailurePatrol(dbCtx, session.AgentID); err != nil {
					slog.Warn("queue failure patrol", "error", err)
				}
			}
		}
		if d.shutdownCtx.Err() == nil {
			if session.ThreadID != nil {
				d.drainThreadPendingMessages(*session.ThreadID)
			} else if session.RoutineID == nil {
				d.drainPendingMessages(session.AgentID, session.ID)
			}
		}
	}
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
	if !d.applyCircuitOutcome(ctx, sid, aid, snap, status, &errStr) {
		d.dispatchCompletionNotification(ctx, sid, aid, snap.RoutineID, snap.Notify, status, nil, &errStr)
	}
	if failedRec, found, err := d.db.GetSession(ctx, sid); err == nil && found {
		d.recordThreadSessionCompletion(ctx, failedRec, threadLaneKeep)
	}
	return status
}

func (d *Daemon) maybeResumeQueuedAnswer(sid fleet.SessionID, finalStatus fleet.SessionStatus, qa *queuedAnswer) {
	if d.shutdownCtx.Err() != nil || finalStatus != fleet.StatusParked || qa == nil {
		return
	}
	prompt, preApproved := buildAnswerResume(qa.QuestionBody, qa.Answer, qa.ToolApproval)
	if _, err := d.resumeSessionInternal(d.shutdownCtx, sid, prompt, fleet.SessionEventKind{
		Kind:       fleet.EventAnswer,
		QuestionID: qa.QuestionID,
		Question:   qa.QuestionBody,
		Answer:     qa.Answer,
	}, resumeOpts{preApproved: preApproved, fromAnswer: true}); err != nil {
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
	if outcome.DrainTimedOut {
		return false, fleet.InternalErr("pre_check output did not drain", nil)
	}
	if outcome.TimedOut {
		return false, fleet.InternalErr("pre_check timed out after 120s", nil)
	}
	check, err := fleet.ParseCheckResult(outcome.Stdout, outcome.ExitCode)
	if err != nil {
		return false, err
	}
	if outcome.ExitCode != 0 || check != nil {
		code := outcome.ExitCode
		summary := fmt.Sprintf("pre_check exited with %d; skipped", code)
		if outcome.Output != "" {
			summary = fmt.Sprintf("pre_check exited with %d: %s", code, outcome.Output)
		}
		if check != nil {
			summary = check.Detail
		}
		if _, err := d.db.FinishSession(dbCtx, session.ID, store.FinishSessionUpdate{
			Check:    check,
			Status:   fleet.StatusSkipped,
			Summary:  &summary,
			ExitCode: &code,
		}); err != nil {
			return false, err
		}
		if check != nil {
			d.applyCircuitOutcome(dbCtx, session.ID, session.AgentID, session.Snapshot, fleet.StatusCompleted, nil)
		}
		d.emit(fleet.DomainEvent{
			Type: fleet.DomainSessionUpdated, SessionID: session.ID, AgentID: session.AgentID, Status: fleet.StatusSkipped,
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
		MemoryAccess: snap.MemoryAccess,
		ReviewOnly:   snap.ReviewOnly,
	})

	if _, err := d.db.TransitionSession(dbCtx, session.ID, fleet.StatusPreparing, nil); err != nil {
		return "", err
	}
	ctrl.SetStatus(fleet.StatusPreparing)

	if snap.ReviewOnly {
		if !slices.Contains(snap.Capabilities, fleet.CapDispatchAgents) {
			return "", fleet.Forbidden("thread review requires dispatch_agents")
		}
		items, err := d.db.ListThreads(dbCtx, fleet.ThreadFilter{NeedsReview: true, Limit: 1})
		if err != nil {
			return "", err
		}
		if len(items) == 0 {
			summary := "No threads need review"
			_, err = d.db.FinishSession(dbCtx, session.ID, store.FinishSessionUpdate{Status: fleet.StatusSkipped, Summary: &summary})
			if err == nil {
				d.emit(fleet.DomainEvent{Type: fleet.DomainSessionUpdated, SessionID: session.ID, AgentID: session.AgentID, Status: fleet.StatusSkipped})
			}
			return fleet.StatusSkipped, err
		}
	}
	if snap.PreCheck != nil {
		ok, err := d.runPreCheck(session, *snap.PreCheck, repoPath, token, cfg, ctrl)
		if err != nil {
			return "", err
		}
		if !ok {
			return fleet.StatusSkipped, nil
		}
	}

	lease, err := d.acquireSessionWorkspace(ctrl.Context(), session, repoPath, snap, cfg)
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

	return d.runHarnessAndFinalize(session.ID, session.AgentID, snap, lease, token, cfg, spec, harness.PriorUsage{}, nil, session.LogPath, ctrl)
}

func (d *Daemon) acquireSessionWorkspace(
	ctx context.Context,
	session fleet.SessionRecord,
	repoPath *string,
	snap fleet.ExecutionSnapshot,
	cfg fleet.Config,
) (*workspace.Lease, error) {
	laneWait := time.Duration(min(snap.Guardrails.TimeoutSecs, 600)) * time.Second
	branchName := fmt.Sprintf("fleet-%s-%s", session.AgentID, session.ID.Short())
	if lease, reusedBranch := d.tryResumeThreadLane(ctx, session, repoPath, snap, cfg, laneWait); lease != nil {
		return lease, nil
	} else if reusedBranch != "" {
		branchName = reusedBranch
	}
	return d.workspaces.Acquire(ctx, workspace.AcquireRequest{
		BeforeProvision:  func(repo string) error { return laneReadiness(cfg, session.AgentID, repo) },
		Repo:             repoPath,
		FallbackWorkdir:  d.paths.Home,
		Policy:           snap.WorkspacePolicy,
		Delivery:         snap.Delivery,
		BranchName:       branchName,
		DaemonPath:       cfg.DaemonPath,
		LaneWaitTimeout:  laneWait,
		ProvisionTimeout: fleet.SafeSecondsDuration(uint64(cfg.ProvisionTimeoutSecs)),
	})
}

func (d *Daemon) tryResumeThreadLane(
	ctx context.Context,
	session fleet.SessionRecord,
	repoPath *string,
	snap fleet.ExecutionSnapshot,
	cfg fleet.Config,
	laneWait time.Duration,
) (*workspace.Lease, string) {
	if session.ThreadID == nil || snap.WorkspacePolicy == fleet.WorkspaceReadonly || repoPath == nil {
		return nil, ""
	}
	thr, ok, err := d.db.GetThread(context.Background(), *session.ThreadID)
	if err != nil || !ok {
		return nil, ""
	}
	branch := trimmedDeref(thr.LaneBranch)
	workdir := trimmedDeref(thr.LaneWorkdir)
	if branch == "" || workdir == "" {
		return nil, branch
	}
	lease, err := d.workspaces.Resume(ctx, workspace.ResumeRequest{
		BeforeProvision:  func(repo string) error { return laneReadiness(cfg, session.AgentID, repo) },
		Workdir:          workdir,
		PrimaryRepo:      repoPath,
		LaneBranch:       &branch,
		FallbackBranch:   branch,
		Mode:             fleet.ResolvedLane,
		DaemonPath:       cfg.DaemonPath,
		LaneWaitTimeout:  laneWait,
		ProvisionTimeout: fleet.SafeSecondsDuration(uint64(cfg.ProvisionTimeoutSecs)),
	})
	if err != nil {
		return nil, branch
	}
	return lease, branch
}

func trimmedDeref(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

type resumeStartState uint8

const (
	resumeRunning resumeStartState = iota
	resumeQueued
)

func (d *Daemon) runPipelineResume(existing fleet.SessionRecord, followupPrompt string, startState resumeStartState, preApproved *fleet.ToolApprovalMeta, ctrl *SessionController) (fleet.SessionStatus, error) {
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
		MemoryAccess: effectiveSnap.MemoryAccess,
		ReviewOnly:   effectiveSnap.ReviewOnly,
	})

	fallbackBranch := fmt.Sprintf("fleet-%s-%s", existing.AgentID, existing.ID.Short())
	laneWait := fleet.SafeSecondsDuration(min(effectiveSnap.Guardrails.TimeoutSecs, 600))
	lease, err := d.workspaces.Resume(ctrl.Context(), workspace.ResumeRequest{
		BeforeProvision:  func(repo string) error { return laneReadiness(cfg, existing.AgentID, repo) },
		Workdir:          existing.Workdir,
		PrimaryRepo:      repoPath,
		LaneBranch:       existing.LaneBranch,
		FallbackBranch:   fallbackBranch,
		Mode:             existing.WorkspaceMode,
		DaemonPath:       cfg.DaemonPath,
		LaneWaitTimeout:  laneWait,
		ProvisionTimeout: fleet.SafeSecondsDuration(uint64(cfg.ProvisionTimeoutSecs)),
	})
	if err != nil {
		return "", err
	}
	defer lease.Release()

	if startState == resumeQueued {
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

	return d.runHarnessAndFinalize(existing.ID, existing.AgentID, effectiveSnap, lease, token, cfg, spec, prior, preApproved, existing.LogPath, ctrl)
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
	preApproved *fleet.ToolApprovalMeta,
	logPath string,
	ctrl *SessionController,
) (fleet.SessionStatus, error) {
	ctx := context.Background()
	if snap.Harness == fleet.HarnessCodex && lease != nil && lease.PrimaryRepo != nil && !spec.TrustProject {
		spec.TrustProject = harness.CodexWorktreeInheritsTrust(lease.Workdir, *lease.PrimaryRepo)
	}
	spec.AgentSocket = d.paths.AgentSocket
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
		Timeout:          fleet.SafeSecondsDuration(snap.Guardrails.TimeoutSecs),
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
		aggCh <- d.runOutputParser(sessionID, agentID, snap.Harness, maxTurns, snap.Guardrails.MaxBudgetUSD, prior, preApproved, ctrl, lineCh, stdinCh)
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
		status, postCheckPassed, errMsg, err = d.runPostCheck(ctx, sessionID, *snap.PostCheck, lease.Workdir, env, ctrl)
		if err != nil {
			return "", err
		}
	}

	status, errMsg, err = d.failSilentReview(ctx, sessionID, snap, status, errMsg)
	if err != nil {
		return "", err
	}

	laneState := threadLaneKeep
	if status != fleet.StatusParked && lease.EffectiveMode == fleet.ResolvedLane && lease.PrimaryRepo != nil && lease.LaneBranch != nil {
		tornDown, tdErr := d.workspaces.TeardownLaneIfUnchanged(ctx, *lease.PrimaryRepo, lease.Workdir, *lease.LaneBranch, cfg.DaemonPath)
		if tdErr != nil {
			slog.Warn("lane teardown failed", "session", sessionID, "branch", *lease.LaneBranch, "error", tdErr)
		} else if tornDown {
			laneState = threadLaneCleared
			_, _ = d.db.AppendEvent(ctx, sessionID, fleet.SessionEventKind{
				Kind: fleet.EventWorkspace,
				Text: fmt.Sprintf("tore down clean unchanged lane '%s'", *lease.LaneBranch),
			})
		}
	}

	finished, err := d.db.FinishSession(ctx, sessionID, store.FinishSessionUpdate{
		Status:          status,
		NativeSessionID: agg.SessionID,
		Summary:         agg.Summary,
		Error:           errMsg,
		ExitCode:        exitCode,
		UsageDelta:      agg.UsageDelta,
		DurationMS:      outcome.DurationMS,
		PostCheckPassed: postCheckPassed,
	})
	if err != nil {
		return "", err
	}
	d.recordThreadSessionCompletion(ctx, finished, laneState)

	if status.IsFailure() {
		errText := ""
		if errMsg != nil {
			errText = *errMsg
		}
		slog.Error("session failed", "session", sessionID, "agent", agentID, "status", status, "error", errText)
	}

	d.emit(fleet.DomainEvent{
		Type:      fleet.DomainSessionUpdated,
		SessionID: sessionID,
		AgentID:   agentID,
		Status:    status,
	})
	if !d.applyCircuitOutcome(ctx, sessionID, agentID, snap, status, errMsg) {
		d.dispatchCompletionNotification(ctx, sessionID, agentID, snap.RoutineID, snap.Notify, status, agg.Summary, errMsg)
	}
	return status, nil
}

// runPostCheck runs the agent's post_check without agent credentials and returns the resulting
// session status, whether the check passed (nil when cancelled) and any failure message.
func (d *Daemon) runPostCheck(
	ctx context.Context,
	sessionID fleet.SessionID,
	command, workdir string,
	env map[string]string,
	ctrl *SessionController,
) (fleet.SessionStatus, *bool, *string, error) {
	_, _ = d.db.TransitionSession(ctx, sessionID, fleet.StatusFinalizing, nil)
	ctrl.SetStatus(fleet.StatusFinalizing)
	postEnv := maps.Clone(env)
	stripAgentCredentials(postEnv)

	out, err := RunShellCheck(command, workdir, postEnv, postCheckTimeout, ctrl, d.makePGIDCallback(sessionID))
	d.reg.clearPGID(sessionID)
	_ = d.db.UpdateSessionPGID(ctx, sessionID, nil, nil)
	if err != nil {
		if !fleet.IsKind(err, fleet.ErrCancelled) {
			return "", nil, nil, err
		}
		msg := err.Error()
		return fleet.StatusCancelled, nil, &msg, nil
	}
	_, _ = d.db.AppendEvent(ctx, sessionID, fleet.SessionEventKind{
		Kind:   fleet.EventPostCheck,
		Output: out.Output,
	})
	passed := !out.TimedOut && out.ExitCode == 0
	if passed {
		return fleet.StatusCompleted, &passed, nil, nil
	}
	msg := fmt.Sprintf("post_check failed (exit %d): %s", out.ExitCode, out.Output)
	if out.TimedOut {
		msg = "post_check timed out after 300s"
	}
	return fleet.StatusFailed, &passed, &msg, nil
}

// failSilentReview fails a completed review that never declared an outcome. A review does
// all its work through Fleet, so one that never reports back did nothing.
func (d *Daemon) failSilentReview(ctx context.Context, id fleet.SessionID, snap fleet.ExecutionSnapshot, status fleet.SessionStatus, errMsg *string) (fleet.SessionStatus, *string, error) {
	if status != fleet.StatusCompleted || !snap.ReviewOnly {
		return status, errMsg, nil
	}
	reported, err := d.db.HasReportedOutcome(ctx, id)
	if err != nil || reported {
		return status, errMsg, err
	}
	msg := "review finished without reporting an outcome; it may not have reached Fleet"
	return fleet.StatusFailed, &msg, nil
}

func (d *Daemon) applyCircuitOutcome(ctx context.Context, sid fleet.SessionID, aid fleet.AgentID, snap fleet.ExecutionSnapshot, status fleet.SessionStatus, errMsg *string) bool {
	res, err := d.db.RecordCircuitOutcome(ctx, aid, snap.RoutineID, status, snap.Guardrails.MaxConsecutiveFailures, errMsg)
	if err != nil || !res.NewlyTripped {
		return false
	}
	target := formatNotificationTarget(aid, snap.RoutineID)
	msg := formatCircuitTrippedNotification(target, res.Runtime.ScheduleState.ConsecutiveFailures)
	sidCopy := sid
	aidCopy := aid
	_, err = d.sendNotificationInternal(ctx, &sidCopy, &aidCopy, fleet.NotifySourceDaemon, msg)
	return err == nil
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
		msg := formatHarnessExitError(code, agg)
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

func formatHarnessExitError(code int32, agg parsedAggregate) string {
	headline := fmt.Sprintf("harness exited with status %d", code)
	detail := harnessFailureDetail(agg)
	if detail == "" {
		return headline
	}
	return headline + "\n" + detail
}

func harnessFailureDetail(agg parsedAggregate) string {
	for _, cand := range []*string{agg.ErrorMessage, agg.StderrTail, agg.Summary} {
		if cand == nil {
			continue
		}
		if trimmed := strings.TrimSpace(*cand); trimmed != "" {
			return fleet.ClipChars(trimmed, maxHarnessFailureDetailChars)
		}
	}
	return ""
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
