package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/store"
	"github.com/mbriggs/fleet/internal/workspace"
)

const briefingNotificationsWindow = 7 * 24 * time.Hour

func formatNotificationTarget(aid fleet.AgentID, routineID *fleet.RoutineID) string {
	if routineID != nil {
		return fmt.Sprintf("%s:%s", aid, *routineID)
	}
	return string(aid)
}

func failureStatusVerb(status fleet.SessionStatus) string {
	switch status {
	case fleet.StatusTimedOut:
		return "timed out"
	case fleet.StatusInterrupted:
		return "interrupted"
	case fleet.StatusCancelled:
		return "cancelled"
	default:
		return "failed"
	}
}

// Full errors stay on the session. They can include local paths and command output.
func formatFailureNotification(target string, status fleet.SessionStatus, errMsg *string) string {
	if errMsg != nil {
		switch {
		case strings.HasPrefix(*errMsg, "workspace error:"):
			return "I couldn’t get the workspace ready for " + target + ", so the job never started."
		case strings.Contains(*errMsg, "guardrail"):
			return "I stopped " + target + " because it reached a run limit. The details are in Fleet."
		}
	}
	return fmt.Sprintf("The %s run %s. I saved the details in Fleet.", target, failureStatusVerb(status))
}

func formatCompletionNotification(target string, status fleet.SessionStatus, summary, errMsg *string) string {
	if status.IsFailure() || status == fleet.StatusCancelled {
		return formatFailureNotification(target, status, errMsg)
	}
	if summary != nil && strings.TrimSpace(*summary) != "" {
		return strings.TrimSpace(*summary)
	}
	return fmt.Sprintf("The %s run ended without a summary.", target)
}

func formatCircuitTrippedNotification(target string, consecutiveFailures uint32) string {
	if consecutiveFailures == 1 {
		return "I paused " + target + " after it failed. It’ll stay paused until you resume it."
	}
	return fmt.Sprintf("I paused %s after %d failed runs in a row. It’ll stay paused until you resume it.", target, consecutiveFailures)
}

func (d *Daemon) dispatchCompletionNotification(
	ctx context.Context,
	sid fleet.SessionID,
	aid fleet.AgentID,
	routineID *fleet.RoutineID,
	policy fleet.NotifyPolicy,
	status fleet.SessionStatus,
	summary *string,
	errMsg *string,
) {
	if routineID == nil {
		if s, found, err := d.db.GetSession(ctx, sid); err == nil && found && s.ReplyChannel != nil && *s.ReplyChannel == replyChannelTelegram {
			return // The conversation already has a durable reply.
		}
	}
	sidCopy := sid
	aidCopy := aid
	target := formatNotificationTarget(aid, routineID)
	switch {
	case policy == fleet.NotifyAlways && status != fleet.StatusParked:
		text := formatCompletionNotification(target, status, summary, errMsg)
		_, _ = d.sendNotificationInternal(ctx, &sidCopy, &aidCopy, fleet.NotifySourceDaemon, text)
	case policy == fleet.NotifyQuiet && status.IsFailure():
		text := formatFailureNotification(target, status, errMsg)
		_, _ = d.sendNotificationInternal(ctx, &sidCopy, &aidCopy, fleet.NotifySourceDaemon, text)
	}
}

func (d *Daemon) assembleRuntimeContext(ctx context.Context, session fleet.SessionRecord, lease *workspace.Lease, opening sessionOpening) string {
	var b strings.Builder
	b.WriteString(buildBaseRuntimeContext(session.AgentID, session.Snapshot, lease))
	if session.ReplyChannel != nil && *session.ReplyChannel == replyChannelTelegram {
		b.WriteString("\nYour final answer goes directly to this Telegram chat. Do not repeat it with fleet notify.\n")
	}

	if trimmed := strings.TrimSpace(session.Snapshot.Instructions); trimmed != "" {
		switch session.Trigger {
		case fleet.TriggerMessage:
			b.WriteString("\n\n## Your standing instructions\nAnswer the current message. Run a routine only when requested.\n\n")
			b.WriteString(trimmed)
		case fleet.TriggerHandoff:
			b.WriteString("\n\n## Your standing instructions\nFollow these repository and agent instructions while completing the handoff below.\n\n")
			b.WriteString(trimmed)
		default:
			// Scheduled/manual/other runs carry standing instructions in their primary prompt.
		}
	}

	notesPath := fleet.MemoryPathForAgent(session.AgentID)
	agentNotes := ""
	if content, ok, err := d.memory.ReadOptional(notesPath); err == nil && ok {
		agentNotes = content
	}
	agentIndex := d.listAgentMemorySubfiles(session.AgentID, notesPath)
	sharedMemory, _ := d.memory.LoadSharedContext()
	routines, fleetAgents := d.loadBriefingTopology(ctx, session.AgentID)
	var notifFilter *fleet.AgentID
	if len(fleetAgents) == 0 {
		a := session.AgentID
		notifFilter = &a
	}
	recentNotifs := d.loadBriefingNotifications(ctx, notifFilter)

	aid := session.AgentID
	recent, _ := d.db.ListSessions(ctx, &aid, 40)
	eventsMap := d.loadBriefingEvents(ctx, session, recent)

	bundled := make([]fleet.SessionWithEvents, len(recent))
	for i := range recent {
		bundled[i] = fleet.SessionWithEvents{
			Session: recent[i],
			Events:  eventsMap[recent[i].ID],
		}
	}

	workAgent := &aid
	if slices.Contains(session.Snapshot.Capabilities, fleet.CapDispatchAgents) {
		workAgent = nil
	}
	work, err := d.workAt(ctx, workAgent, time.Now())
	if err != nil {
		slog.Warn("loading open work for briefing", "session", session.ID, "error", err)
	}
	openThreads, err := d.db.ListThreads(ctx, store.ThreadFilter{AgentID: workAgent, Limit: 24})
	if err != nil {
		slog.Warn("loading open threads for briefing", "session", session.ID, "error", err)
	}
	var currentThread *fleet.ThreadRecord
	var threadPosts []fleet.ThreadPost
	if session.ThreadID != nil {
		if thr, ok, err := d.db.GetThread(ctx, *session.ThreadID); err == nil && ok {
			currentThread = &thr
			threadPosts, _ = d.db.ListThreadPosts(ctx, thr.ID, 60)
		}
	}
	briefing := fleet.BuildBriefing(fleet.BriefingInput{
		RoutineID:           session.RoutineID,
		CurrentThread:       currentThread,
		ThreadPosts:         threadPosts,
		CurrentMessage:      opening.Message,
		OpenThreads:         openThreads,
		OpenWork:            work,
		AgentID:             session.AgentID,
		CurrentSessionID:    session.ID,
		AgentNotesPath:      string(notesPath),
		AgentNotes:          agentNotes,
		AgentMemoryIndex:    agentIndex,
		SharedMemory:        sharedMemory,
		Routines:            routines,
		FleetAgents:         fleetAgents,
		RecentNotifications: recentNotifs,
		RecentSessions:      bundled,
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

func (d *Daemon) loadBriefingEvents(ctx context.Context, current fleet.SessionRecord, recent []fleet.SessionRecord) map[fleet.SessionID][]fleet.SessionEvent {
	out := map[fleet.SessionID][]fleet.SessionEvent{}
	var runningIDs, historyIDs []fleet.SessionID
	for _, s := range recent {
		if s.ID == current.ID {
			continue
		}
		if s.Status.IsExecuting() {
			runningIDs = append(runningIDs, s.ID)
		} else if current.RoutineID == nil && current.ThreadID == nil {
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
				collected += fleet.CountSpokenLines(evs)
			}
		}
		maps.Copy(out, batch)
	}
	return out
}

func (d *Daemon) listAgentMemorySubfiles(agentID fleet.AgentID, notesPath fleet.RelMemoryPath) []fleet.MemoryFileSummary {
	all := d.memory.List()
	var subfiles []fleet.MemoryFileSummary
	for _, f := range all {
		if f.Path == notesPath {
			continue
		}
		if owner, ok := fleet.AgentMemoryOwner(f.Path); ok && owner == agentID {
			subfiles = append(subfiles, f)
		}
	}
	return subfiles
}

func (d *Daemon) loadBriefingNotifications(ctx context.Context, filterAgent *fleet.AgentID) []fleet.NotificationRecord {
	since := fleet.NewTimestamp(time.Now().UTC().Add(-briefingNotificationsWindow))
	notifs, err := d.db.ListNotifications(ctx, filterAgent, &since, 10)
	if err != nil {
		return nil
	}
	return notifs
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
		deliveryHint = "For code changes, work on a branch and open a PR. Never push main."
	case fleet.DeliveryMain:
		deliveryHint = "For requested changes, commit and push to main via Hallpass."
	default:
		deliveryHint = "Report only. Leave repository files and branches unchanged."
	}
	laneHint := fmt.Sprintf("Workspace mode: %s.", lease.EffectiveMode)
	if lease.LaneBranch != nil {
		laneHint = fmt.Sprintf("Workspace: isolated worktree lane on branch '%s'.", *lease.LaneBranch)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Fleet agent %s. %s\n%s\n", agentID, laneHint, deliveryHint)
	fmt.Fprintf(&b, "Fleet memory (%s) supports fleet memory list|show|append|write|search within your access. Keep decisions in Fleet and measurements in fleet metric record.\n", snap.MemoryAccess.Effective())
	b.WriteString("Use fleet schedule add <agent>[:<routine>] --at +30m for an authorized one-shot follow-up.\n")
	b.WriteString("Write Telegram messages like a teammate. Answer directly, say what you checked or did and what happens next. Skip headings, status labels and raw errors. Only promise scheduled follow-up. Where alerts are authorized, use fleet notify for actionable changes. For urgent warnings send impact, urgency and next action immediately. Keep diagnostics local. If refused, record the unsent warning locally and finish without waiting. Never use fleet ask for warnings.\n")
	b.WriteString("Use fleet ask for a decision that must precede action. If it prints PARKED (exit 75), stop immediately.\n")
	if slices.Contains(snap.Capabilities, fleet.CapDispatchAgents) {
		b.WriteString("For Ops dispatches, schedule changes, pauses, memory writes, metrics and artifacts supply --why '<reason and supporting evidence>' on each fleet command. Review decisions use their own reasoning argument. Use fleet ops log --json to inspect past decisions and corrections.\n")
	}
	if snap.ReviewOnly {
		return b.String() + "Only review changed work. Use fleet thread review for decisions and fleet report outcome to finish."
	}
	if snap.RoutineID != nil {
		fmt.Fprintf(&b, "\nRoutine %s. Check fleet work --json for unresolved items and last healthy times. Reuse each key across runs.\n", *snap.RoutineID)
		b.WriteString("fleet report work <key> <finding|ready|in_progress|blocked|review|delivered|verified|dismissed> '<evidence and next action>'. Use a separate key per blocker. Only verified or dismissed closes work.\n")
		b.WriteString("fleet report coverage <key> <healthy|partial|blocked|retired> '<evidence>'. Advance each subsystem only after checking it.\n")
		b.WriteString("Before finishing, account for every worker and run fleet report outcome <healthy|no_work|delivered|partial|blocked|failed> '<evidence>'. Use no_work for empty triage, partial for incomplete checks and blocked for missing prerequisites. A matching partial or blocked outcome summarizes the keyed gap.")
		if snap.Delivery == fleet.DeliveryPR {
			b.WriteString(" Attach the real PR with fleet artifact add pr '<title>' '<url>' before reporting delivered.")
		}
	}
	return b.String()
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
	safePath := store.NormalizeDaemonSearchPath(rawPath)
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
	for _, key := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "MISE_DATA_DIR", "MISE_CONFIG_DIR", "MISE_CACHE_DIR", "TMPDIR", "LANG"} {
		if val := os.Getenv(key); val != "" {
			env[key] = val
		}
	}
}

func stripAgentCredentials(env map[string]string) {
	delete(env, "FLEET_RUN_TOKEN")
	delete(env, "FLEET_AGENT_SOCKET")
}
