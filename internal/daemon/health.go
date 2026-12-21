package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/store"
	"golang.org/x/sys/unix"
)

// DoctorCheck is one diagnostic result returned by Daemon.RunDoctorChecks.
type DoctorCheck struct {
	Name   string
	OK     bool
	Detail string
}

// HealthSummary is the live health snapshot powering GET /api/health and `fleet status`.
type HealthSummary struct {
	AgentsCount         int
	RunningSessions     int
	ParkedSessions      int
	PendingQuestions    int
	StartedAt           fleet.Timestamp
	UptimeSecs          uint64
	InterruptedOnBoot   int
	TrippedCircuits     int
	FailedNotifications int
	Telegram            fleet.TelegramHealthState
	Scheduler           fleet.SchedulerHealth
	OpsWatchdog         *fleet.OpsWatchdogState
	OpsChecks           []fleet.OpsCheck
}

type daemonTelemetry struct {
	mu                sync.RWMutex
	startedAt         fleet.Timestamp
	interruptedOnBoot int
	telegram          fleet.TelegramHealthState
	scheduler         fleet.SchedulerHealth
}

func newDaemonTelemetry(startedAt fleet.Timestamp, interrupted int, tg fleet.TelegramHealthState) *daemonTelemetry {
	return &daemonTelemetry{
		startedAt:         startedAt,
		interruptedOnBoot: interrupted,
		telegram:          tg,
	}
}

type telemetrySnapshot struct {
	startedAt         fleet.Timestamp
	interruptedOnBoot int
	telegram          fleet.TelegramHealthState
	scheduler         fleet.SchedulerHealth
}

func (d *Daemon) snapshotTelemetry() telemetrySnapshot {
	d.telemetry.mu.RLock()
	defer d.telemetry.mu.RUnlock()
	return telemetrySnapshot{
		startedAt:         d.telemetry.startedAt,
		interruptedOnBoot: d.telemetry.interruptedOnBoot,
		telegram:          d.telemetry.telegram,
		scheduler:         d.telemetry.scheduler,
	}
}

func (d *Daemon) updateTelemetry(fn func(*daemonTelemetry) bool) {
	d.telemetry.mu.Lock()
	changed := fn(d.telemetry)
	d.telemetry.mu.Unlock()
	if changed {
		d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeHealth})
	}
}

func (d *Daemon) ReportTelegramPollOK() {
	now := fleet.Now()
	d.updateTelemetry(func(t *daemonTelemetry) bool {
		wasDeg := t.telegram.IsDegraded()
		t.telegram.RecordPollOK(now)
		return wasDeg != t.telegram.IsDegraded()
	})
}

func (d *Daemon) ReportTelegramPollError(errMsg string) {
	d.updateTelemetry(func(t *daemonTelemetry) bool {
		prevDeg, prevErr := t.telegram.IsDegraded(), t.telegram.LastError
		t.telegram.RecordPollError(errMsg)
		return prevDeg != t.telegram.IsDegraded() || prevErr != t.telegram.LastError
	})
}

// ReportTelegramInitError records that the outbound channel could not be set up.
func (d *Daemon) ReportTelegramInitError(errMsg string) {
	d.connecting.Store(false)
	d.updateTelemetry(func(t *daemonTelemetry) bool {
		t.telegram = fleet.TelegramHealthInitFailed(errMsg)
		return true
	})
}

func (d *Daemon) ReportTelegramDeliveryOK() {
	d.updateTelemetry(func(t *daemonTelemetry) bool {
		wasDeg := t.telegram.IsDegraded()
		t.telegram.RecordDeliveryOK()
		return wasDeg != t.telegram.IsDegraded()
	})
}

func (d *Daemon) ReportTelegramDeliveryFailure(errMsg string) {
	d.updateTelemetry(func(t *daemonTelemetry) bool {
		prevDeg, prevErr := t.telegram.IsDegraded(), t.telegram.LastError
		t.telegram.RecordDeliveryFailure(errMsg)
		return prevDeg != t.telegram.IsDegraded() || prevErr != t.telegram.LastError
	})
}

func (d *Daemon) ReportSchedulerTickOK() {
	now := fleet.Now()
	d.updateTelemetry(func(t *daemonTelemetry) bool {
		hadErr := t.scheduler.LastError != nil
		t.scheduler.LastTickAt = &now
		t.scheduler.LastError = nil
		return hadErr
	})
}

func (d *Daemon) ReportSchedulerTickError(errMsg string) {
	d.updateTelemetry(func(t *daemonTelemetry) bool {
		changed := t.scheduler.LastError == nil || *t.scheduler.LastError != errMsg
		t.scheduler.TickErrors++
		msg := errMsg
		t.scheduler.LastError = &msg
		return changed
	})
}

func (d *Daemon) HealthSummary(ctx context.Context, caller fleet.Caller) (HealthSummary, error) {
	if err := caller.Validate(); err != nil {
		return HealthSummary{}, err
	}
	agents, err := d.agents.List()
	if err != nil {
		return HealthSummary{}, err
	}
	opsID := findOpsAgentID(agents)
	counts, err := d.db.CollectHealthCounts(ctx, opsID)
	if err != nil {
		return HealthSummary{}, err
	}
	// Checks quote thread titles, which not every agent may read.
	var checks []fleet.OpsCheck
	if caller.RequireDispatch() == nil {
		if checks, err = d.db.OpsChecks(ctx); err != nil {
			return HealthSummary{}, err
		}
	}
	snap := d.snapshotTelemetry()
	uptimeSecs := uint64(max(int64(time.Since(snap.startedAt.Time).Seconds()), 0))
	return HealthSummary{
		AgentsCount:         len(agents),
		RunningSessions:     counts.RunningSessions,
		ParkedSessions:      counts.ParkedSessions,
		PendingQuestions:    counts.PendingQuestions,
		StartedAt:           snap.startedAt,
		UptimeSecs:          uptimeSecs,
		InterruptedOnBoot:   snap.interruptedOnBoot,
		TrippedCircuits:     counts.TrippedCircuits,
		FailedNotifications: counts.FailedNotifications,
		Telegram:            snap.telegram,
		Scheduler:           snap.scheduler,
		OpsWatchdog:         counts.WatchdogState,
		OpsChecks:           checks,
	}, nil
}

func (d *Daemon) ListNotifications(ctx context.Context, caller fleet.Caller, agentID *fleet.AgentID, since *fleet.Timestamp, limit int) ([]fleet.NotificationRecord, error) {
	if err := caller.Validate(); err != nil {
		return nil, err
	}
	effectiveAgent := agentID
	if auth, ok := caller.AgentAuth(); ok && !auth.Has(fleet.CapDispatchAgents) {
		if agentID != nil && *agentID != auth.AgentID {
			return nil, fleet.Forbidden(fmt.Sprintf("agent '%s' cannot list notifications for '%s'", auth.AgentID, *agentID))
		}
		a := auth.AgentID
		effectiveAgent = &a
	}
	return d.db.ListNotifications(ctx, effectiveAgent, since, limit)
}

func (d *Daemon) RunDoctorChecks(ctx context.Context, caller fleet.Caller) (daemonPath string, checks []DoctorCheck, err error) {
	if err := caller.RequireDispatch(); err != nil {
		return "", nil, err
	}
	cfg := d.Config()
	daemonPath = os.Getenv("PATH")
	if cfg.DaemonPath != nil && strings.TrimSpace(*cfg.DaemonPath) != "" {
		daemonPath = *cfg.DaemonPath
	}

	checks = runBinaryChecks(daemonPath)
	agents, err := d.agents.List()
	if err != nil {
		return "", nil, err
	}
	d.appendTelegramDoctorCheck(cfg, &checks)
	appendRepoDoctorChecks(agents, &checks)
	checks = append(checks, readinessChecks(cfg, agents)...)
	access, err := d.fleetAccessChecks(ctx, agents)
	if err != nil {
		return "", nil, err
	}
	checks = append(checks, access...)
	d.appendSecretsDoctorCheck(agents, &checks)
	return daemonPath, checks, nil
}

func (d *Daemon) appendTelegramDoctorCheck(cfg fleet.Config, checks *[]DoctorCheck) {
	if !cfg.Telegram.Enabled {
		return
	}
	tg := d.snapshotTelemetry().telegram
	switch tg.State {
	case fleet.TelegramConnected:
		detail := fmt.Sprintf("enabled (%d failed deliveries)", tg.FailedDeliveries)
		if tg.LastPollOKAt != nil {
			detail = fmt.Sprintf("connected (last poll %s, %d failed deliveries)",
				tg.LastPollOKAt.Time.UTC().Format("15:04:05 UTC"), tg.FailedDeliveries)
		}
		*checks = append(*checks, DoctorCheck{Name: "telegram", OK: true, Detail: detail})
	case fleet.TelegramDegraded:
		*checks = append(*checks, DoctorCheck{
			Name:   "telegram",
			OK:     false,
			Detail: fmt.Sprintf("degraded (%d errors, %d failed deliveries): %s", tg.ConsecutiveErrors, tg.FailedDeliveries, tg.LastError),
		})
	default:
		*checks = append(*checks, DoctorCheck{
			Name:   "telegram",
			OK:     false,
			Detail: "enabled in config but client is inactive (check secrets)",
		})
	}
}

func (d *Daemon) appendSecretsDoctorCheck(agents []fleet.AgentDef, checks *[]DoctorCheck) {
	declaredSet := map[string]struct{}{}
	for _, a := range agents {
		for _, k := range a.Meta.Secrets {
			declaredSet[string(k)] = struct{}{}
		}
	}
	if len(declaredSet) == 0 {
		return
	}
	declared := make([]string, 0, len(declaredSet))
	for k := range declaredSet {
		declared = append(declared, k)
	}
	slices.Sort(declared)

	secStore, err := store.LoadSecrets(d.paths.SecretsFile)
	if err != nil {
		*checks = append(*checks, DoctorCheck{
			Name:   "secrets",
			OK:     false,
			Detail: fmt.Sprintf("could not load secrets.toml: %v", err),
		})
		return
	}
	var missing []string
	for _, k := range declared {
		if _, ok := secStore.Get(k); !ok {
			missing = append(missing, k)
		}
	}
	detail := "all declared agent secrets present in secrets.toml"
	if len(missing) > 0 {
		detail = "missing declared secrets: " + strings.Join(missing, ", ")
	}
	*checks = append(*checks, DoctorCheck{
		Name:   "secrets",
		OK:     len(missing) == 0,
		Detail: detail,
	})
}

// EvaluateOpsWatchdogAt evaluates the deterministic exponential-backoff ops check-in watchdog.
func (d *Daemon) EvaluateOpsWatchdogAt(ctx context.Context, now time.Time) (bool, error) {
	nowUTC := now.UTC()
	nowTS := fleet.NewTimestamp(nowUTC)
	cfg := d.Config()

	ops, scheduled, err := d.activeWatchdogTarget(ctx, cfg)
	if err != nil {
		return false, err
	}
	if ops == nil {
		if err := d.suppressOpsWatchdogIfActive(ctx, nowTS); err != nil {
			return false, err
		}
		return false, nil
	}

	existing, err := d.db.GetOpsWatchdogState(ctx)
	if err != nil {
		return false, err
	}
	startedAt := d.snapshotTelemetry().startedAt

	reason, err := d.findOpsTrippedCircuit(ctx, *ops, scheduled)
	if err != nil {
		return false, err
	}
	if reason == nil {
		unpaused, err := d.hasUnpausedScheduledRoutine(ctx, *ops, scheduled)
		if err != nil {
			return false, err
		}
		if !unpaused {
			if err := d.suppressOpsWatchdogIfActive(ctx, nowTS); err != nil {
				return false, err
			}
			return false, nil
		}
		reason, err = d.detectOpsSilenceProblem(ctx, *ops, existing, startedAt, nowUTC, cfg.Watchdog.MaxSilenceSecs)
		if err != nil {
			return false, err
		}
	}

	if reason == nil {
		return d.handleOpsWatchdogHealthy(ctx, existing, ops.Meta.Name, startedAt, nowTS)
	}
	return d.handleOpsWatchdogAlert(ctx, existing, ops.Meta.Name, *reason, startedAt, nowUTC, cfg.Watchdog)
}

func (d *Daemon) activeWatchdogTarget(ctx context.Context, cfg fleet.Config) (*fleet.AgentDef, []fleet.RoutineDef, error) {
	if !cfg.Watchdog.Enabled {
		return nil, nil, nil
	}
	ops, err := d.findOpsAgent()
	if err != nil || ops == nil {
		return nil, nil, err
	}
	var scheduled []fleet.RoutineDef
	for _, r := range ops.Routines {
		if r.Meta.Schedule != nil {
			scheduled = append(scheduled, r)
		}
	}
	if len(scheduled) == 0 {
		return nil, nil, nil
	}
	rt, err := d.db.GetRuntime(ctx, ops.Meta.Name, nil)
	if err != nil {
		return nil, nil, err
	}
	if rt.ScheduleState.IsPaused() {
		return nil, nil, nil
	}
	return ops, scheduled, nil
}

func (d *Daemon) suppressOpsWatchdogIfActive(ctx context.Context, now fleet.Timestamp) error {
	prev, err := d.db.GetOpsWatchdogState(ctx)
	if err != nil || prev == nil || prev.ConsecutiveAlerts == 0 {
		return err
	}
	return d.db.SaveOpsWatchdogState(ctx, fleet.OpsWatchdogState{
		ConsecutiveAlerts: 0,
		LastAlertAt:       prev.LastAlertAt,
		LastOKAt:          &now,
		UpdatedAt:         now,
	})
}

func (d *Daemon) findOpsAgent() (*fleet.AgentDef, error) {
	if tgOps, err := d.findTelegramOpsInternal(); err != nil {
		return nil, err
	} else if tgOps != nil {
		return tgOps, nil
	}
	agents, err := d.agents.List()
	if err != nil {
		return nil, err
	}
	for i := range agents {
		if agents[i].Meta.Kind() == fleet.AgentKindOps {
			a := agents[i]
			return &a, nil
		}
	}
	return nil, nil
}

func (d *Daemon) findOpsTrippedCircuit(ctx context.Context, ops fleet.AgentDef, scheduled []fleet.RoutineDef) (*string, error) {
	opsRT, err := d.db.GetRuntime(ctx, ops.Meta.Name, nil)
	if err != nil {
		return nil, err
	}
	if opsRT.ScheduleState.IsCircuitTripped() {
		msg := fmt.Sprintf("%s is paused after repeated failures", ops.Meta.Name)
		return &msg, nil
	}
	for _, r := range scheduled {
		rid := r.Meta.Name
		rt, err := d.db.GetRuntime(ctx, ops.Meta.Name, &rid)
		if err != nil {
			return nil, err
		}
		if rt.ScheduleState.IsCircuitTripped() {
			msg := fmt.Sprintf("%s:%s is paused after repeated failures", ops.Meta.Name, rid)
			return &msg, nil
		}
	}
	return nil, nil
}

func (d *Daemon) hasUnpausedScheduledRoutine(ctx context.Context, ops fleet.AgentDef, scheduled []fleet.RoutineDef) (bool, error) {
	for _, r := range scheduled {
		rid := r.Meta.Name
		rt, err := d.db.GetRuntime(ctx, ops.Meta.Name, &rid)
		if err != nil {
			return false, err
		}
		if !rt.ScheduleState.IsPaused() {
			return true, nil
		}
	}
	return false, nil
}

func (d *Daemon) detectOpsSilenceProblem(
	ctx context.Context,
	ops fleet.AgentDef,
	existing *fleet.OpsWatchdogState,
	startedAt fleet.Timestamp,
	now time.Time,
	maxSilenceSecs uint64,
) (*string, error) {
	aid := ops.Meta.Name
	counts, err := d.db.CollectHealthCounts(ctx, &aid)
	if err != nil {
		return nil, err
	}
	if counts.LastOpsCompletedAt == nil && existing != nil && existing.ConsecutiveAlerts > 0 {
		if existing.LastReason != nil {
			r := *existing.LastReason
			return &r, nil
		}
		msg := fmt.Sprintf("I’m still waiting for the first check-in from %s", ops.Meta.Name)
		return &msg, nil
	}
	ref := startedAt.Time
	if counts.LastOpsCompletedAt != nil {
		ref = counts.LastOpsCompletedAt.Time
	} else if existing != nil && existing.LastOKAt != nil {
		ref = existing.LastOKAt.Time
	}
	silenceSecs := uint64(max(int64(now.Sub(ref).Seconds()), 0))
	if silenceSecs >= maxSilenceSecs {
		msg := fmt.Sprintf("I haven’t heard from %s in %d minutes", ops.Meta.Name, silenceSecs/60)
		return &msg, nil
	}
	return nil, nil
}

func (d *Daemon) handleOpsWatchdogHealthy(ctx context.Context, existing *fleet.OpsWatchdogState, opsID fleet.AgentID, startedAt, now fleet.Timestamp) (bool, error) {
	if existing == nil {
		err := d.db.SaveOpsWatchdogState(ctx, fleet.OpsWatchdogState{
			ConsecutiveAlerts: 0,
			LastOKAt:          &startedAt,
			UpdatedAt:         now,
		})
		return false, err
	}
	if existing.ConsecutiveAlerts == 0 {
		return false, nil
	}
	if err := d.db.SaveOpsWatchdogState(ctx, fleet.OpsWatchdogState{
		ConsecutiveAlerts: 0,
		LastAlertAt:       existing.LastAlertAt,
		LastOKAt:          &now,
		UpdatedAt:         now,
	}); err != nil {
		return false, err
	}
	msg := fmt.Sprintf("I heard back from %s. Check-ins are working again.", opsID)
	aid := opsID
	_, _ = d.sendNotificationInternal(ctx, nil, &aid, fleet.NotifySourceWatchdog, msg)
	return true, nil
}

func (d *Daemon) handleOpsWatchdogAlert(
	ctx context.Context,
	existing *fleet.OpsWatchdogState,
	opsID fleet.AgentID,
	reason string,
	startedAt fleet.Timestamp,
	now time.Time,
	wdCfg fleet.WatchdogConfig,
) (bool, error) {
	var prev fleet.OpsWatchdogState
	if existing != nil {
		prev = *existing
	}
	if prev.NextAlertAt != nil && now.Before(prev.NextAlertAt.Time) {
		return false, nil
	}
	nextCount := prev.ConsecutiveAlerts + 1
	backoffSecs := fleet.WatchdogBackoffSecs(nextCount, wdCfg.BaseBackoffSecs, wdCfg.MaxBackoffSecs)
	nowTS := fleet.NewTimestamp(now)
	nextTS := fleet.NewTimestamp(now.Add(fleet.SafeSecondsDuration(backoffSecs)))
	lastOK := prev.LastOKAt
	if lastOK == nil {
		s := startedAt
		lastOK = &s
	}
	reasonCopy := reason
	if err := d.db.SaveOpsWatchdogState(ctx, fleet.OpsWatchdogState{
		ConsecutiveAlerts: nextCount,
		LastAlertAt:       &nowTS,
		NextAlertAt:       &nextTS,
		LastReason:        &reasonCopy,
		LastOKAt:          lastOK,
		UpdatedAt:         nowTS,
	}); err != nil {
		return false, err
	}
	mins := (backoffSecs + 59) / 60
	msg := fmt.Sprintf("%s. I’ll check back in %d minutes if %s is still quiet.", reason, mins, opsID)
	aid := opsID
	_, _ = d.sendNotificationInternal(ctx, nil, &aid, fleet.NotifySourceWatchdog, msg)
	return true, nil
}

func findOpsAgentID(agents []fleet.AgentDef) *fleet.AgentID {
	for _, a := range agents {
		if a.Meta.Channel != nil && *a.Meta.Channel == fleet.ChannelTelegramDefault {
			id := a.Meta.Name
			return &id
		}
	}
	for _, a := range agents {
		if a.Meta.Kind() == fleet.AgentKindOps {
			id := a.Meta.Name
			return &id
		}
	}
	return nil
}

func runBinaryChecks(pathEnv string) []DoctorCheck {
	checks := make([]DoctorCheck, 0, 5)
	for _, bin := range []string{"claude", "codex", "agy", "git"} {
		found := findInPath(bin, pathEnv)
		detail := "not found on daemon PATH"
		if found != "" {
			detail = found
		}
		checks = append(checks, DoctorCheck{
			Name:   "harness:" + bin,
			OK:     found != "",
			Detail: detail,
		})
	}
	const hallpassPath = "/opt/hallpass/bin/hallpass" //nolint:gosec // G101: executable path, not a credential
	hpOK := isRegularFile(hallpassPath)
	hpDetail := "not installed (optional)"
	if hpOK {
		hpDetail = hallpassPath
	}
	checks = append(checks, DoctorCheck{Name: "hallpass", OK: hpOK, Detail: hpDetail})
	return checks
}

func findInPath(bin, pathEnv string) string {
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, bin)
		if isRegularFile(cand) && unix.Access(cand, unix.X_OK) == nil {
			return cand
		}
	}
	return ""
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func appendRepoDoctorChecks(agents []fleet.AgentDef, checks *[]DoctorCheck) {
	for _, a := range agents {
		if a.Meta.Repo == nil {
			continue
		}
		expanded, err := fleet.ExpandTilde(*a.Meta.Repo)
		var ok bool
		var detail string
		if err != nil {
			detail = fmt.Sprintf("invalid path '%s': %v", *a.Meta.Repo, err)
		} else if info, statErr := os.Stat(expanded); statErr == nil && info.IsDir() {
			ok = true
			detail = expanded
		} else {
			detail = "missing directory: " + expanded
		}
		*checks = append(*checks, DoctorCheck{
			Name:   "repo:" + string(a.Meta.Name),
			OK:     ok,
			Detail: detail,
		})
	}
}
