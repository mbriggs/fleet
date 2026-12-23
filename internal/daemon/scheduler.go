package daemon

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
)

const (
	schedulerTickInterval = 5 * time.Second
	watchdogInterval      = 60 * time.Second
	lanePruneInterval     = 15 * time.Minute
)

// RunSchedulerLoop runs cron routines, one-shot schedules, the ops watchdog, and merged-lane pruning
// until the daemon shutdown context is cancelled.
func (d *Daemon) RunSchedulerLoop() {
	bootTime := time.Now().UTC()
	lastWatchdog := time.Now()
	lastPrune := time.Now()

	d.ReplayQueuedSessions(d.shutdownCtx)
	d.retryParkedAnswers(d.shutdownCtx)

	ticker := time.NewTicker(schedulerTickInterval)
	defer ticker.Stop()

	for {
		d.runSchedulerIteration(bootTime, &lastWatchdog, &lastPrune)
		select {
		case <-d.shutdownCtx.Done():
			slog.Info("scheduler shutting down")
			return
		case <-ticker.C:
		}
	}
}

func (d *Daemon) runSchedulerIteration(bootTime time.Time, lastWatchdog, lastPrune *time.Time) {
	ctx := d.shutdownCtx
	if err := d.tickOnce(ctx, bootTime, time.Now().UTC()); err != nil {
		slog.Warn("scheduler tick error", "error", err)
		d.ReportSchedulerTickError(err.Error())
	} else {
		d.ReportSchedulerTickOK()
	}

	if time.Since(*lastWatchdog) >= watchdogInterval {
		d.retryParkedAnswers(ctx)
		d.expireParkedQuestions(ctx, time.Now())
		if _, err := d.EvaluateOpsWatchdogAt(ctx, time.Now().UTC()); err != nil {
			slog.Warn("ops watchdog evaluation failed", "error", err)
		}
		if err := d.EvaluateOpsChecksAt(ctx, time.Now()); err != nil {
			slog.Warn("ops checks failed", "error", err)
		}
		*lastWatchdog = time.Now()
	}

	if time.Since(*lastPrune) >= lanePruneInterval {
		d.pruneKnownLaneRepos(ctx)
		*lastPrune = time.Now()
	}
}

// deliverDueAt sends what's waiting to go out. One failing doesn't hold back the other.
func (d *Daemon) deliverDueAt(ctx context.Context, now time.Time) error {
	err := errors.Join(d.FlushOutboxAt(ctx, now), d.DeliverSummaryAt(ctx, now))
	if err != nil {
		slog.Warn("outbound delivery failed", "error", err)
	}
	return err
}

func (d *Daemon) tickOnce(ctx context.Context, bootTime, now time.Time) error {
	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	recordErr(d.deliverDueAt(ctx, now))
	d.drainOrphanedPendingMessages(ctx)

	if err := d.fireDueOneShots(ctx, now); err != nil {
		slog.Warn("one-shot scheduling pass failed", "error", err)
		recordErr(err)
	}

	agents, err := d.agents.List()
	if err != nil {
		return err
	}
	for _, agent := range agents {
		if len(agent.Routines) == 0 {
			continue
		}
		agentRT, err := d.db.GetRuntime(ctx, agent.Meta.Name, nil)
		if err != nil {
			slog.Warn("failed to load agent runtime", "agent", agent.Meta.Name, "error", err)
			recordErr(err)
			continue
		}
		if !agentRT.ScheduleState.AllowsScheduledRun() {
			continue
		}
		for _, routine := range agent.Routines {
			if err := d.evaluateCronRoutine(ctx, agent, routine, bootTime, now); err != nil {
				slog.Warn("failed evaluating cron schedule for routine",
					"agent", agent.Meta.Name, "routine", routine.Meta.Name, "error", err)
				recordErr(err)
			}
		}
	}
	return firstErr
}

func (d *Daemon) fireDueOneShots(ctx context.Context, now time.Time) error {
	due, err := d.db.ListDueOneShots(ctx, fleet.NewTimestamp(now))
	if err != nil {
		return err
	}
	for _, os := range due {
		if !d.oneShotTargetAllowed(ctx, os) {
			continue
		}
		_, err = d.triggerOneShot(ctx, os.ID, os.AgentID, os.RoutineID, os.PromptOverride)
		switch {
		case err == nil:
		case fleet.IsKind(err, fleet.ErrNotFound):
			slog.Warn("cancelling one-shot for missing target", "one_shot", os.ID, "agent", os.AgentID)
			_, _ = d.db.CancelOneShot(ctx, os.ID)
		case fleet.IsKind(err, fleet.ErrConflict):
			slog.Debug("one-shot deferred or already claimed", "one_shot", os.ID, "agent", os.AgentID, "reason", err.Error())
		default:
			slog.Error("failed to fire one-shot", "one_shot", os.ID, "agent", os.AgentID, "error", err)
		}
	}
	return nil
}

func (d *Daemon) oneShotTargetAllowed(ctx context.Context, os fleet.OneShotSchedule) bool {
	agentRT, err := d.db.GetRuntime(ctx, os.AgentID, nil)
	if err != nil {
		slog.Error("failed to load runtime for one-shot", "one_shot", os.ID, "agent", os.AgentID, "error", err)
		return false
	}
	if !agentRT.ScheduleState.AllowsScheduledRun() {
		slog.Debug("deferring due one-shot while agent is paused or circuit-tripped", "one_shot", os.ID, "agent", os.AgentID)
		return false
	}
	if os.RoutineID == nil {
		return true
	}
	rRT, err := d.db.GetRuntime(ctx, os.AgentID, os.RoutineID)
	if err != nil {
		slog.Error("failed to load routine runtime for one-shot", "one_shot", os.ID, "agent", os.AgentID, "routine", *os.RoutineID, "error", err)
		return false
	}
	if !rRT.ScheduleState.AllowsScheduledRun() {
		slog.Debug("deferring due one-shot while routine is paused or circuit-tripped", "one_shot", os.ID, "agent", os.AgentID, "routine", *os.RoutineID)
		return false
	}
	return true
}

func (d *Daemon) evaluateCronRoutine(ctx context.Context, agent fleet.AgentDef, routine fleet.RoutineDef, bootTime, now time.Time) error {
	if routine.Meta.Schedule == nil {
		return nil
	}
	rid := routine.Meta.Name
	rt, err := d.db.GetRuntime(ctx, agent.Meta.Name, &rid)
	if err != nil {
		return err
	}
	if !rt.ScheduleState.AllowsScheduledRun() {
		return nil
	}
	ref := bootTime
	if rt.LastScheduledAt != nil {
		ref = rt.LastScheduledAt.Time
	}
	nextFire, err := fleet.NextCronAfter(*routine.Meta.Schedule, ref)
	if err != nil {
		slog.Warn("skipping routine with invalid cron schedule", "agent", agent.Meta.Name, "routine", rid, "error", err)
		return nil
	}
	if nextFire == nil {
		return nil
	}
	if nextFire.After(now) {
		return nil
	}
	if now.Sub(*nextFire) > 60*time.Second && routine.Meta.MissedSchedule == fleet.MissedSkip {
		_ = d.db.SetLastScheduledAt(ctx, agent.Meta.Name, &rid, fleet.NewTimestamp(now))
		return nil
	}

	_, err = d.TriggerRoutine(ctx, fleet.OperatorCaller(), agent.Meta.Name, rid, fleet.TriggerSchedule, nil)
	switch {
	case err == nil:
		_ = d.db.SetLastScheduledAt(ctx, agent.Meta.Name, &rid, fleet.NewTimestamp(now))
	case errors.Is(err, errMaxConcurrentSessions):
		slog.Debug("scheduled routine deferred at global session capacity", "agent", agent.Meta.Name, "routine", rid)
	case fleet.IsKind(err, fleet.ErrConflict):
		slog.Debug("scheduled routine skipped", "agent", agent.Meta.Name, "routine", rid, "reason", err.Error())
		_ = d.db.SetLastScheduledAt(ctx, agent.Meta.Name, &rid, fleet.NewTimestamp(now))
	default:
		slog.Warn("failed scheduled routine trigger", "agent", agent.Meta.Name, "routine", rid, "error", err)
	}
	return nil
}

func (d *Daemon) pruneKnownLaneRepos(ctx context.Context) {
	agents, err := d.agents.List()
	if err != nil {
		return
	}
	cfg := d.Config()
	repoSet := map[string]struct{}{}
	for _, a := range agents {
		if a.Meta.Workspace == fleet.WorkspaceReadonly || a.Meta.Repo == nil {
			continue
		}
		needsLane := a.Meta.Delivery != fleet.DeliveryReport
		if !needsLane {
			for _, r := range a.Routines {
				del := a.Meta.Delivery
				if r.Meta.Delivery != nil {
					del = *r.Meta.Delivery
				}
				if del != fleet.DeliveryReport {
					needsLane = true
					break
				}
			}
		}
		if !needsLane {
			continue
		}
		if expanded, err := fleet.ExpandTilde(*a.Meta.Repo); err == nil {
			repoSet[expanded] = struct{}{}
		}
	}
	repos := make([]string, 0, len(repoSet))
	for r := range repoSet {
		repos = append(repos, r)
	}
	slices.Sort(repos)
	for _, repo := range repos {
		if err := d.workspaces.PruneMergedLanes(ctx, repo, cfg.DaemonPath); err != nil {
			slog.Warn("prune_merged_lanes failed", "repo", repo, "error", err)
		}
	}
}

func (d *Daemon) expireParkedQuestions(ctx context.Context, now time.Time) {
	for target, minutes := range d.Config().QuestionTTLMinutes {
		if minutes == 0 {
			continue
		}
		agent, routine, err := fleet.ParseAgentOrRoutineTarget(target)
		if err != nil || routine == nil {
			continue
		}
		cutoff := fleet.NewTimestamp(now.Add(-fleet.SafeMinutesDuration(uint64(minutes))))
		ids, err := d.db.ExpireParked(ctx, agent, *routine, cutoff)
		if err != nil {
			slog.Warn("expire parked questions", "target", target, "error", err)
			continue
		}
		for _, id := range ids {
			d.cleanupExpiredLane(ctx, id)
			d.emit(fleet.DomainEvent{Type: fleet.DomainSessionUpdated, SessionID: id, AgentID: agent, Status: fleet.StatusCancelled})
		}
	}
}

// A manual resume can reclaim a cancelled session. Recheck its state while
// holding its registry slot before removing any workspace.
func (d *Daemon) cleanupExpiredLane(ctx context.Context, id fleet.SessionID) {
	d.spawnBackground(func() {
		ctrl := NewSessionController(d.shutdownCtx, fleet.StatusCancelled)
		defer ctrl.Finish(fleet.StatusCancelled)
		if !d.reg.reserveCleanup(id, ctrl) {
			return
		}
		defer d.reg.releaseSlot(id)
		s, ok, err := d.db.GetSession(ctx, id)
		if err != nil || !ok || s.Status != fleet.StatusCancelled || s.WorkspaceMode != fleet.ResolvedLane || s.LaneBranch == nil {
			return
		}
		repo, err := resolveRepoPath(s.Snapshot.Repo)
		if err != nil || repo == nil {
			return
		}
		if _, err := d.workspaces.TeardownLaneIfUnchanged(ctrl.Context(), *repo, s.Workdir, *s.LaneBranch, d.Config().DaemonPath); err != nil {
			slog.Warn("expired session lane cleanup", "session", id, "error", err)
		}
	})
}

func (d *Daemon) retryParkedAnswers(ctx context.Context) {
	answers, err := d.db.PendingAnswers(ctx)
	if err != nil {
		slog.Warn("loading parked answers", "error", err)
		return
	}
	for _, q := range answers {
		if q.SessionID != nil && q.Answer != nil {
			d.maybeResumeQueuedAnswer(*q.SessionID, fleet.StatusParked, &queuedAnswer{QuestionID: q.ID, QuestionBody: q.Body, Answer: *q.Answer, ToolApproval: q.ToolApproval})
		}
	}
}
