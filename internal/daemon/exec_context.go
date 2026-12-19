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

const (
	maxNotificationOutputChars  = 900
	briefingNotificationsWindow = 7 * 24 * time.Hour
)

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

func splitErrorSummaryAndOutput(detail string) (summary, rawOutput string) {
	trimmed := strings.TrimSpace(detail)
	if trimmed == "" {
		return "unknown failure", ""
	}
	if exitIdx := strings.Index(trimmed, "failed (exit "); exitIdx >= 0 {
		if closeOffset := strings.Index(trimmed[exitIdx:], "):"); closeOffset >= 0 {
			splitAt := exitIdx + closeOffset + 1 // keep closing ')'
			head := strings.TrimSpace(trimmed[:splitAt])
			tail := strings.TrimSpace(trimmed[splitAt+1:])
			if tail != "" {
				return head, fleet.ClipChars(tail, maxNotificationOutputChars)
			}
			return head, ""
		}
	}
	firstLine, rest, hasRest := strings.Cut(trimmed, "\n")
	if !hasRest {
		return trimmed, ""
	}
	firstTrimmed := strings.TrimSpace(firstLine)
	restTrimmed := strings.TrimSpace(rest)
	if restTrimmed == "" {
		return firstTrimmed, ""
	}
	if len(firstTrimmed) <= 140 {
		return firstTrimmed, fleet.ClipChars(restTrimmed, maxNotificationOutputChars)
	}
	return "", fleet.ClipChars(trimmed, maxNotificationOutputChars)
}

func formatCodeFence(text string) string {
	fence := "```"
	for strings.Contains(text, fence) {
		fence += "`"
	}
	return fence + "\n" + text + "\n" + fence
}

func formatFailureNotification(target string, status fleet.SessionStatus, errMsg *string) string {
	detail := ""
	if errMsg != nil {
		detail = *errMsg
	}
	summary, rawOutput := splitErrorSummaryAndOutput(detail)
	var b strings.Builder
	fmt.Fprintf(&b, "**%s %s**", target, failureStatusVerb(status))
	if summary != "" {
		b.WriteString("\n\n")
		b.WriteString(summary)
	}
	if rawOutput != "" {
		b.WriteString("\n\n")
		b.WriteString(formatCodeFence(rawOutput))
	}
	return b.String()
}

func formatCompletionNotification(target string, status fleet.SessionStatus, summary, errMsg *string) string {
	if status.IsFailure() || status == fleet.StatusCancelled {
		return formatFailureNotification(target, status, errMsg)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**%s %s**", target, status)
	if summary != nil {
		if body := strings.TrimSpace(*summary); body != "" {
			b.WriteString("\n\n")
			b.WriteString(body)
		}
	}
	return b.String()
}

func formatCircuitTrippedNotification(target, kind string, consecutiveFailures uint32, errMsg *string) string {
	detail := ""
	if errMsg != nil {
		detail = *errMsg
	}
	summary, rawOutput := splitErrorSummaryAndOutput(detail)
	var b strings.Builder
	fmt.Fprintf(&b, "**%s paused (circuit breaker)**\n\n%s auto-paused after %d consecutive failures.", target, kind, consecutiveFailures)
	if summary != "" {
		b.WriteString("\n\nLatest error: ")
		b.WriteString(summary)
	}
	if rawOutput != "" {
		b.WriteString("\n\n")
		b.WriteString(formatCodeFence(rawOutput))
	}
	return b.String()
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

	if trimmed := strings.TrimSpace(session.Snapshot.Instructions); trimmed != "" {
		switch session.Trigger {
		case fleet.TriggerMessage:
			b.WriteString("\n\n## Your standing instructions\nThese define your role. The user has sent you a message; answer it, and only run the full routine below if they ask for it.\n\n")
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
	eventsMap := d.loadBriefingEvents(ctx, session.ID, recent)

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
	briefing := fleet.BuildBriefing(fleet.BriefingInput{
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
			"Your own notes live in `memory/agents/%s.md`, and you can keep topic or task-progress files under `memory/agents/%s/<topic>.md`.\n"+
			"Always store durable facts, cursors, and decisions via `fleet memory append|write` rather than harness-native memory.\n\n"+
			"Available `fleet` CLI commands (automatically scoped to this session):\n"+
			"- `fleet ask '<question>' [--option A --option B]` (or `fleet ask --stdin ... <<'EOF'`) — ask the human when judgment is required; if it prints PARKED (exit 75), end your turn immediately.\n"+
			"- `fleet notify '<message>'` (or `fleet notify --stdin <<'EOF'`) — send an async update on actionable findings. Notifications render Markdown in Telegram and the dashboard: for multi-part updates, pass Markdown via `--stdin <<'EOF'` with a bold 1-line headline, a blank line, short `-` bullets with bold lead-ins, and backticks for commands and paths.\n"+
			"- `fleet memory list|show|append|write|search ...` — read, append, rewrite/curate, or search Markdown memory (including `agents/%s/<topic>.md` progress files).\n"+
			"- `fleet routine list|init|show|edit|delete ...` — manage routine definitions.\n"+
			"- `fleet run|pause|unpause <agent>[:<routine>]` — trigger, pause, or resume routines.\n"+
			"- `fleet schedule add <agent>[:<routine>] --at <+30m|RFC3339> [--prompt '<text>']` — schedule a one-shot follow-up.\n"+
			"- `fleet metric record <name> <value> [--unit <unit>]` — record time-series metrics.\n"+
			"- `fleet artifact add <kind> <label> <url-or-path>` — attach PR URLs or reports.\n"+
			"- Track unfinished obligations with fleet report work <stable-slug> <finding|ready|in_progress|blocked|review|delivered|verified|dismissed> '<evidence and next action>'. Reuse keys across sessions. Reconcile against current evidence before acting. Only verified or dismissed closes an item.\n"+
			"- For monitoring, record each subsystem independently via fleet report coverage <slug> <healthy|partial|blocked|retired> '<evidence>'. Use fleet work --json for last healthy times. Never advance a failed check. Keep raw measurements in metrics, not briefing notes.\n"+
			"- Before finishing a routine, run fleet report outcome <healthy|no_work|delivered|partial|blocked|failed> '<evidence or next action>'. Wait for workers. For PR delivery attach the GitHub PR with fleet artifact add pr first. Use distinct work keys for independent blockers. A matching blocked or partial outcome summarizes the keyed gap. Report blocked for unmet prerequisites, partial for incomplete checks, no_work for empty triage. No report is needed when parked.",
		agentID, routineLine, laneHint, deliveryHint, agentID, agentID, agentID,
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
