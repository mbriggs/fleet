package daemon

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/store"
)

const maxRawLogTailBytes int64 = 256 * 1024

// RoutineSummary bundles a routine definition, runtime state, and computed next fire time.
type RoutineSummary struct {
	Routine   fleet.RoutineDef
	Runtime   fleet.RuntimeState
	NextRunAt *fleet.Timestamp
}

// AgentSummary is the roster view for one agent.
type AgentSummary struct {
	Agent          fleet.AgentDef
	Kind           fleet.AgentKind
	Runtime        fleet.RuntimeState
	Routines       []RoutineSummary
	NextRunAt      *fleet.Timestamp
	Running        int
	Waiting        int
	LastStatus     *fleet.SessionStatus
	LastOutcome    fleet.SessionOutcome
	LastActivityAt *fleet.Timestamp
	LastLine       *fleet.LastLine
	NotesPath      fleet.RelMemoryPath
}

// AgentDetail is the drill-in view for one agent.
type AgentDetail struct {
	Summary     AgentSummary
	Calibration *fleet.CalibrationSuggestion
	OneShots    []fleet.OneShotSchedule
	Sessions    []fleet.SessionRecord
}

// ConversationSession bundles a session with its timeline events, questions, and notifications.
type ConversationSession struct {
	Session       fleet.SessionRecord
	Events        []fleet.SessionEvent
	Questions     []fleet.QuestionRecord
	Notifications []fleet.NotificationRecord
}

// RawLogSlice is a bounded tail slice of raw.log.
type RawLogSlice struct {
	Raw       string
	LogPath   string
	Truncated bool
}

func (d *Daemon) ListAgentSummaries(ctx context.Context, caller fleet.Caller) ([]AgentSummary, error) {
	if err := caller.Validate(); err != nil {
		return nil, err
	}
	all, err := d.listAgentSummariesInternal(ctx)
	if err != nil {
		return nil, err
	}
	if auth, ok := caller.AgentAuth(); ok && !auth.Has(fleet.CapDispatchAgents) {
		filtered := make([]AgentSummary, 0, 1)
		for _, s := range all {
			if s.Agent.Meta.Name == auth.AgentID {
				filtered = append(filtered, s)
			}
		}
		return filtered, nil
	}
	return all, nil
}

func (d *Daemon) listAgentSummariesInternal(ctx context.Context) ([]AgentSummary, error) {
	agents, err := d.agents.List()
	if err != nil {
		return nil, err
	}
	ids := make([]fleet.AgentID, len(agents))
	for i, a := range agents {
		ids[i] = a.Meta.Name
	}
	statsMap, err := d.db.ListAgentRosterStats(ctx, ids)
	if err != nil {
		return nil, err
	}
	summaries := make([]AgentSummary, 0, len(agents))
	for _, agent := range agents {
		stats, ok := statsMap[agent.Meta.Name]
		if !ok {
			return nil, fleet.InternalErr("missing roster stats", nil)
		}
		summaries = append(summaries, buildAgentSummary(agent, stats))
	}
	return summaries, nil
}

func (d *Daemon) GetAgentDetail(ctx context.Context, caller fleet.Caller, id fleet.AgentID) (AgentDetail, error) {
	if err := caller.AuthorizeAgentScope(id); err != nil {
		return AgentDetail{}, err
	}
	agent, err := d.agents.Get(id)
	if err != nil {
		return AgentDetail{}, err
	}
	statsMap, err := d.db.ListAgentRosterStats(ctx, []fleet.AgentID{id})
	if err != nil {
		return AgentDetail{}, err
	}
	stats, ok := statsMap[id]
	if !ok {
		return AgentDetail{}, fleet.InternalErr("missing roster stats", nil)
	}
	summary := buildAgentSummary(agent, stats)
	sessions, err := d.db.ListSessions(ctx, &id, 40)
	if err != nil {
		return AgentDetail{}, err
	}
	var calibration *fleet.CalibrationSuggestion
	if sug, err := fleet.SuggestGuardrails(id, sessions[:min(len(sessions), calibrationSessions)], agent.Meta.Guardrails.AskParkGraceSecs); err == nil {
		calibration = &sug
	}
	pending := fleet.OneShotPending
	allOS, err := d.db.ListOneShots(ctx, &pending)
	if err != nil {
		return AgentDetail{}, err
	}
	oneShots := make([]fleet.OneShotSchedule, 0)
	for _, os := range allOS {
		if os.AgentID == id {
			oneShots = append(oneShots, os)
		}
	}
	return AgentDetail{
		Summary:     summary,
		Calibration: calibration,
		OneShots:    oneShots,
		Sessions:    sessions,
	}, nil
}

func (d *Daemon) GetConversation(ctx context.Context, caller fleet.Caller, agentID fleet.AgentID, sessionsLimit int) ([]ConversationSession, error) {
	if err := caller.AuthorizeAgentScope(agentID); err != nil {
		return nil, err
	}
	sessions, err := d.db.ListSessions(ctx, &agentID, sessionsLimit)
	if err != nil {
		return nil, err
	}
	slices.Reverse(sessions)

	ids := make([]fleet.SessionID, len(sessions))
	for i, s := range sessions {
		ids[i] = s.ID
	}
	eventsMap, err := d.db.ListEventsBatch(ctx, ids, 5000)
	if err != nil {
		return nil, err
	}
	questionsMap, err := d.db.ListQuestionsForSessions(ctx, ids)
	if err != nil {
		return nil, err
	}
	allNotifs, err := d.db.ListNotificationsForAgent(ctx, agentID, 200)
	if err != nil {
		return nil, err
	}

	notifsBySession := map[fleet.SessionID][]fleet.NotificationRecord{}
	var detached []fleet.NotificationRecord
	for _, n := range allNotifs {
		if n.SessionID != nil {
			notifsBySession[*n.SessionID] = append(notifsBySession[*n.SessionID], n)
		} else {
			detached = append(detached, n)
		}
	}

	out := make([]ConversationSession, 0, len(sessions))
	lastIdx := len(sessions) - 1
	for idx, sess := range sessions {
		evs := eventsMap[sess.ID]
		if evs == nil {
			evs = []fleet.SessionEvent{}
		}
		qs := questionsMap[sess.ID]
		if qs == nil {
			qs = []fleet.QuestionRecord{}
		}
		ns := notifsBySession[sess.ID]
		if idx == lastIdx && len(detached) > 0 {
			ns = append(ns, detached...)
			slices.SortFunc(ns, func(a, b fleet.NotificationRecord) int {
				return cmp.Compare(a.CreatedAt.Time.UnixNano(), b.CreatedAt.Time.UnixNano())
			})
		}
		if ns == nil {
			ns = []fleet.NotificationRecord{}
		}
		out = append(out, ConversationSession{
			Session:       sess,
			Events:        evs,
			Questions:     qs,
			Notifications: ns,
		})
	}
	return out, nil
}

func (d *Daemon) ListSessions(ctx context.Context, caller fleet.Caller, agentID *fleet.AgentID, limit int) ([]fleet.SessionRecord, error) {
	return d.ListSessionsSince(ctx, caller, agentID, limit, nil)
}

// ListSessionsSince leaves out checks that found nothing to do before skipsSince, if it's set.
func (d *Daemon) ListSessionsSince(ctx context.Context, caller fleet.Caller, agentID *fleet.AgentID, limit int, skipsSince *fleet.Timestamp) ([]fleet.SessionRecord, error) {
	if err := caller.Validate(); err != nil {
		return nil, err
	}
	effectiveAgent := agentID
	if auth, ok := caller.AgentAuth(); ok && !auth.Has(fleet.CapDispatchAgents) {
		if agentID != nil && *agentID != auth.AgentID {
			return nil, fleet.Forbidden(fmt.Sprintf("agent '%s' cannot list sessions for '%s'", auth.AgentID, *agentID))
		}
		a := auth.AgentID
		effectiveAgent = &a
	}
	if skipsSince != nil {
		return d.db.ListSessionsWithoutOldSkips(ctx, effectiveAgent, limit, *skipsSince)
	}
	return d.db.ListSessions(ctx, effectiveAgent, limit)
}

func (d *Daemon) GetSessionDetail(ctx context.Context, caller fleet.Caller, idOrPrefix string) (fleet.SessionRecord, []fleet.SessionEvent, []fleet.ArtifactRecord, error) {
	if err := caller.Validate(); err != nil {
		return fleet.SessionRecord{}, nil, nil, err
	}
	session, err := d.db.ResolveSession(ctx, idOrPrefix)
	if err != nil {
		return fleet.SessionRecord{}, nil, nil, err
	}
	if err := caller.AuthorizeAgentScope(session.AgentID); err != nil {
		return fleet.SessionRecord{}, nil, nil, err
	}
	events, err := d.db.ListEvents(ctx, session.ID, 5000)
	if err != nil {
		return fleet.SessionRecord{}, nil, nil, err
	}
	artifacts, err := d.db.ListArtifacts(ctx, session.ID)
	if err != nil {
		return fleet.SessionRecord{}, nil, nil, err
	}
	return session, events, artifacts, nil
}

func (d *Daemon) ReadRawLogTail(ctx context.Context, caller fleet.Caller, idOrPrefix string) (RawLogSlice, error) {
	if err := caller.Validate(); err != nil {
		return RawLogSlice{}, err
	}
	session, err := d.db.ResolveSession(ctx, idOrPrefix)
	if err != nil {
		return RawLogSlice{}, err
	}
	if err := caller.AuthorizeAgentScope(session.AgentID); err != nil {
		return RawLogSlice{}, err
	}
	return readRawLogTailFile(session.LogPath)
}

func buildAgentSummary(agent fleet.AgentDef, stats store.AgentRosterStats) AgentSummary {
	now := time.Now().UTC()
	nowTS := fleet.NewTimestamp(now)
	id := agent.Meta.Name
	kind := agent.Meta.Kind()
	agentAllows := stats.Runtime.ScheduleState.AllowsScheduledRun()

	var nextRunAt *fleet.Timestamp
	routines := make([]RoutineSummary, 0, len(agent.Routines))
	for _, routine := range agent.Routines {
		rid := routine.Meta.Name
		rt, ok := stats.RoutineRuntimes[rid]
		if !ok {
			ridCopy := rid
			rt = fleet.RuntimeState{
				AgentID:       id,
				RoutineID:     &ridCopy,
				ScheduleState: fleet.ActiveScheduleState(0),
				UpdatedAt:     nowTS,
			}
		}
		var rNext *fleet.Timestamp
		if routine.Meta.Schedule != nil && agentAllows && rt.ScheduleState.AllowsScheduledRun() {
			if nextT, err := fleet.NextCronAfter(*routine.Meta.Schedule, now); err == nil && nextT != nil {
				ts := fleet.NewTimestamp(*nextT)
				rNext = &ts
			}
		}
		if rNext != nil {
			if nextRunAt == nil || rNext.Time.Before(nextRunAt.Time) {
				ts := *rNext
				nextRunAt = &ts
			}
		}
		routines = append(routines, RoutineSummary{
			Routine:   routine,
			Runtime:   rt,
			NextRunAt: rNext,
		})
	}

	var lastStatus *fleet.SessionStatus
	var lastOutcome fleet.SessionOutcome
	var lastActivityAt *fleet.Timestamp
	if stats.LatestSession != nil {
		st := stats.LatestSession.Status
		lastStatus = &st
		lastOutcome = stats.LatestSession.Outcome
		switch {
		case stats.LatestSession.FinishedAt != nil:
			t := *stats.LatestSession.FinishedAt
			lastActivityAt = &t
		case stats.LatestSession.StartedAt != nil:
			t := *stats.LatestSession.StartedAt
			lastActivityAt = &t
		default:
			t := stats.LatestSession.CreatedAt
			lastActivityAt = &t
		}
	}

	return AgentSummary{
		Agent:          agent,
		Kind:           kind,
		Runtime:        stats.Runtime,
		Routines:       routines,
		NextRunAt:      nextRunAt,
		Running:        stats.Running,
		Waiting:        stats.Waiting,
		LastStatus:     lastStatus,
		LastOutcome:    lastOutcome,
		LastActivityAt: lastActivityAt,
		LastLine:       fleet.LastLineOf(stats.LatestEvents),
		NotesPath:      fleet.MemoryPathForAgent(id),
	}
}

func readRawLogTailFile(logPath string) (RawLogSlice, error) {
	fd, err := unix.Open(logPath, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return RawLogSlice{LogPath: logPath}, nil
		}
		if errors.Is(err, syscall.ELOOP) {
			return RawLogSlice{}, fleet.Forbidden("refusing to read symlinked log " + logPath)
		}
		return RawLogSlice{}, fleet.IOErr("opening "+logPath, err)
	}
	f := os.NewFile(uintptr(fd), logPath)
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return RawLogSlice{}, fleet.IOErr("stat "+logPath, err)
	}
	if !info.Mode().IsRegular() {
		return RawLogSlice{LogPath: logPath}, nil
	}

	truncated := info.Size() > maxRawLogTailBytes
	if truncated {
		if _, err := f.Seek(-maxRawLogTailBytes, io.SeekEnd); err != nil {
			return RawLogSlice{}, fleet.IOErr("seeking "+logPath, err)
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, maxRawLogTailBytes+4096))
	if err != nil {
		return RawLogSlice{}, fleet.IOErr("reading "+logPath, err)
	}
	if truncated {
		if nl := bytes.IndexByte(data, '\n'); nl >= 0 {
			data = data[nl+1:]
		}
	}
	return RawLogSlice{
		Raw:       sanitizeUTF8(data),
		LogPath:   logPath,
		Truncated: truncated,
	}, nil
}
