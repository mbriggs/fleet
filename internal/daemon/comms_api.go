package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/store"
)

func (d *Daemon) Ask(ctx context.Context, caller fleet.Caller, body string, options []string, waitSecsOverride *uint64) (fleet.AskOutcome, error) {
	if err := caller.Validate(); err != nil {
		return fleet.AskOutcome{}, err
	}
	trimmed, err := validateAskInput(body, options)
	if err != nil {
		return fleet.AskOutcome{}, err
	}
	sessionID, agentID, err := d.resolveAskCaller(caller)
	if err != nil {
		return fleet.AskOutcome{}, err
	}

	questionID := fleet.NewQuestionID()
	initStatus, nextAt := d.initialOutboxState(time.Now().UTC())
	rec, err := d.db.CreateQuestion(ctx, store.NewQuestion{
		ID:             questionID,
		SessionID:      sessionID,
		AgentID:        agentID,
		Body:           trimmed,
		Options:        options,
		DeliveryStatus: initStatus,
		NextDeliveryAt: nextAt,
	})
	if err != nil {
		return fleet.AskOutcome{}, err
	}

	waitCh := d.reg.registerInlineWaiter(questionID)
	d.emit(fleet.DomainEvent{Type: fleet.DomainQuestionCreated, Question: &rec})
	d.deliverQuestionOutbound(ctx, rec)

	if ans, ok := waitForInlineAnswer(ctx, waitCh, d.effectiveAskWaitSecs(waitSecsOverride)); ok {
		return fleet.AskAnswered(questionID, ans), nil
	}
	return d.parkAfterAskTimeout(ctx, questionID, sessionID, agentID), nil
}

func validateAskInput(body string, options []string) (string, error) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return "", fleet.InvalidInput("question body cannot be empty")
	}
	if len(trimmed) > maxMessageBytes {
		return "", fleet.InvalidInput(fmt.Sprintf("question body exceeds maximum length of %d bytes", maxMessageBytes))
	}
	if len(options) > maxQuestionOptions {
		return "", fleet.InvalidInput(fmt.Sprintf("question options exceed limits (max %d options, %d chars each)", maxQuestionOptions, maxQuestionOptionChars))
	}
	for _, opt := range options {
		if utf8.RuneCountInString(opt) > maxQuestionOptionChars {
			return "", fleet.InvalidInput(fmt.Sprintf("question options exceed limits (max %d options, %d chars each)", maxQuestionOptions, maxQuestionOptionChars))
		}
	}
	return trimmed, nil
}

func (d *Daemon) resolveAskCaller(caller fleet.Caller) (*fleet.SessionID, *fleet.AgentID, error) {
	auth, ok := caller.AgentAuth()
	if !ok {
		return nil, nil, nil
	}
	if d.reg.isParkingForQuestion(auth.SessionID) {
		return nil, nil, fleet.Conflict("session is already parking for a pending question")
	}
	if err := d.reg.checkQuota(auth.SessionID, quotaAsk); err != nil {
		return nil, nil, err
	}
	sid := auth.SessionID
	aid := auth.AgentID
	return &sid, &aid, nil
}

func (d *Daemon) effectiveAskWaitSecs(override *uint64) uint64 {
	waitSecs := d.Config().AskInlineWaitSecs
	if override != nil {
		waitSecs = *override
	}
	return min(waitSecs, maxAskWaitSecs)
}

func (d *Daemon) effectiveApprovalWaitSecs() uint64 {
	return min(d.Config().ApprovalInlineWaitSecs, maxAskWaitSecs)
}

func waitForInlineAnswer(ctx context.Context, waitCh <-chan string, waitSecs uint64) (string, bool) {
	if waitSecs == 0 {
		return "", false
	}
	timer := time.NewTimer(fleet.SafeSecondsDuration(waitSecs))
	defer timer.Stop()
	select {
	case ans := <-waitCh:
		return ans, true
	case <-timer.C:
		return "", false
	case <-ctx.Done():
		// Client disconnected (or shutdown); still fall through to park if agent session.
		return "", false
	}
}

func (d *Daemon) parkAfterAskTimeout(ctx context.Context, questionID fleet.QuestionID, sessionID *fleet.SessionID, agentID *fleet.AgentID) fleet.AskOutcome {
	graceSecs := uint64(fleet.DefaultAskParkGraceSecs)
	if sessionID != nil {
		if sess, found, err := d.db.GetSession(ctx, *sessionID); err == nil && found {
			graceSecs = sess.Snapshot.Guardrails.AskParkGraceSecs
		}
	}

	answeredInRace, parkCtrl := d.reg.transitionAskToParking(questionID, sessionID)
	if answeredInRace {
		if q, found, err := d.db.GetQuestion(ctx, questionID); err == nil && found && q.Answer != nil {
			return fleet.AskAnswered(questionID, *q.Answer)
		}
	}

	// Commit SQLite Running -> Parking BEFORE applying ParkForHuman to controller and returning PARKED.
	if sessionID != nil && parkCtrl != nil {
		if err := d.db.ParkForQuestion(d.shutdownCtx, *sessionID, questionID); err == nil {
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
	return fleet.AskParked(questionID)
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

	if d.reg.deliverAnswer(updated.ID, updated.SessionID, updated.Body, trimmed, updated.ToolApproval) {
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
		prompt, preApproved := buildAnswerResume(updated.Body, trimmed, updated.ToolApproval)
		resumed, err := d.resumeSessionInternal(ctx, session.ID, prompt, fleet.SessionEventKind{
			Kind:       fleet.EventAnswer,
			QuestionID: updated.ID,
			Question:   updated.Body,
			Answer:     trimmed,
		}, resumeOpts{preApproved: preApproved, fromAnswer: true})
		if fleet.IsKind(err, fleet.ErrConflict) {
			slog.Info("answer committed; resume in progress or awaiting capacity", "session", session.ID, "question", updated.ID, "error", err)
			return updated, nil, nil
		}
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

func (d *Daemon) WriteMemory(ctx context.Context, caller fleet.Caller, rel fleet.RelMemoryPath, content string, expected *fleet.Revision) error {
	if err := caller.AuthorizeMemoryOp(rel, fleet.MemoryWriteReplace, time.Now().UTC()); err != nil {
		return err
	}
	if auth, ok := caller.AgentAuth(); ok {
		if err := d.reg.checkQuota(auth.SessionID, quotaMemoryWrite); err != nil {
			return err
		}
	}
	if err := d.memory.Write(ctx, rel, content, expected); err != nil {
		return err
	}
	if auth, ok := caller.AgentAuth(); ok {
		_, _ = d.db.AppendEvent(ctx, auth.SessionID, fleet.SessionEventKind{
			Kind: fleet.EventMemory,
			Path: string(rel),
			Text: fmt.Sprintf("updated %s (%d bytes)", rel, len(content)),
		})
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
	if err := caller.AuthorizeMemoryOp(rel, fleet.MemoryWriteAppend, time.Now().UTC()); err != nil {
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

func (d *Daemon) ListMetrics(ctx context.Context, caller fleet.Caller, agentID *fleet.AgentID, metricName *string, limit, perName int) ([]fleet.MetricPoint, error) {
	if err := caller.Validate(); err != nil {
		return nil, err
	}
	effectiveAgent := agentID
	if auth, ok := caller.AgentAuth(); ok && !auth.Has(fleet.CapDispatchAgents) {
		a := auth.AgentID
		effectiveAgent = &a
	}
	return d.db.ListLatestMetrics(ctx, effectiveAgent, metricName, limit, perName)
}

func (d *Daemon) AddArtifact(ctx context.Context, caller fleet.Caller, kind, label, location string, threadRef *string) (fleet.ArtifactRecord, error) {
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
	var explicitThreadID *fleet.ThreadID
	if threadRef != nil && strings.TrimSpace(*threadRef) != "" {
		thr, err := d.resolveAgentThreadRef(ctx, caller, auth.AgentID, *threadRef)
		if err != nil {
			return fleet.ArtifactRecord{}, err
		}
		tid := thr.ID
		explicitThreadID = &tid
	}
	art, err := d.db.AddArtifact(ctx, auth.SessionID, auth.AgentID, explicitThreadID, k, l, cleanLoc)
	if err != nil {
		return fleet.ArtifactRecord{}, err
	}
	d.appendThreadArtifactPost(ctx, art)
	return art, nil
}

func (d *Daemon) resolveAgentThreadRef(ctx context.Context, caller fleet.Caller, agentID fleet.AgentID, ref string) (fleet.ThreadRecord, error) {
	trimmed := strings.TrimSpace(ref)
	if !strings.Contains(trimmed, ":") && !strings.HasPrefix(trimmed, "thr_") {
		if thr, found, err := d.db.GetThreadByKey(ctx, agentID, trimmed); err == nil && found {
			return thr, nil
		}
	}
	thr, err := d.db.ResolveThreadRef(ctx, trimmed)
	if err != nil {
		return fleet.ThreadRecord{}, err
	}
	if err := caller.AuthorizeAgentScope(thr.AgentID); err != nil {
		return fleet.ThreadRecord{}, err
	}
	return thr, nil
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

func shouldForceMacOSFallback(source fleet.NotificationSource, deliveryStatus fleet.DeliveryStatus) bool {
	return deliveryStatus == fleet.DeliveryFailed &&
		(source == fleet.NotifySourceDaemon || source == fleet.NotifySourceWatchdog || source == fleet.NotifySourceSummary)
}

func formatAnswerResumePrompt(question, answer string) string {
	return fmt.Sprintf("The user answered your question.\n\nQuestion: %s\nAnswer: %s\n\nContinue the task using this answer.", question, answer)
}

func buildAnswerResume(question, answer string, approval *fleet.ToolApprovalMeta) (string, *fleet.ToolApprovalMeta) {
	if approval == nil {
		return formatAnswerResumePrompt(question, answer), nil
	}
	decision := classifyApprovalAnswer(answer)
	if decision.Allow {
		prompt := fmt.Sprintf(
			"The operator approved your deferred tool call.\n\nTool: %s\n\nProceed with that tool call and continue the task.",
			approval.Summary,
		)
		copyMeta := *approval
		return prompt, &copyMeta
	}
	prompt := fmt.Sprintf(
		"The operator denied your deferred tool call.\n\nTool: %s\nResponse: %s\n\nDo not execute that tool call; adjust your approach accordingly.",
		approval.Summary, strings.TrimSpace(answer),
	)
	return prompt, nil
}

func (d *Daemon) Report(ctx context.Context, caller fleet.Caller, r fleet.Report) error {
	if err := caller.Validate(); err != nil {
		return err
	}
	auth, ok := caller.AgentAuth()
	if !ok {
		return fleet.Forbidden("report requires a running session")
	}
	if err := r.Validate(); err != nil {
		return err
	}
	if err := d.reg.checkQuota(auth.SessionID, quotaReport); err != nil {
		return err
	}
	if err := d.db.Report(ctx, auth.SessionID, r); err != nil {
		return err
	}
	d.syncWorkReportToThread(ctx, auth.SessionID, auth.AgentID, r)
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	return nil
}

func (d *Daemon) ResolveWork(ctx context.Context, caller fleet.Caller, agent fleet.AgentID, r fleet.Report, revision int64) error {
	if err := caller.RequireOperator(); err != nil {
		return err
	}
	if err := d.db.ResolveWork(ctx, agent, r, revision); err != nil {
		return err
	}
	if r.Kind == fleet.ReportWork {
		if disp, ok := fleet.ThreadDispositionFromReport(r.State); ok && disp.IsTerminal() {
			if thr, found, err := d.db.GetThreadByKey(ctx, agent, r.Key); err == nil && found {
				_, _, _ = d.db.ResolveThread(ctx, thr.ID, disp, r.Detail, "operator", 0)
			}
		}
	}
	d.emitThreadChanged()
	return nil
}

func (d *Daemon) OpenWork(ctx context.Context, caller fleet.Caller, agent *fleet.AgentID) ([]fleet.WorkItem, error) {
	if err := caller.Validate(); err != nil {
		return nil, err
	}
	if auth, ok := caller.AgentAuth(); ok && !auth.Has(fleet.CapDispatchAgents) {
		if agent != nil && *agent != auth.AgentID {
			return nil, fleet.Forbidden("cannot inspect another agent's work")
		}
		agent = &auth.AgentID
	}
	return d.workAt(ctx, agent, time.Now())
}

func (d *Daemon) workAt(ctx context.Context, agent *fleet.AgentID, now time.Time) ([]fleet.WorkItem, error) {
	items, err := d.db.OpenWork(ctx, agent)
	if err != nil {
		return nil, err
	}
	applyCoverageDeadlines(items, d.Config().CoverageMaxAgeMinutes, now)
	return items, nil
}

func applyCoverageDeadlines(items []fleet.WorkItem, limits map[string]uint32, now time.Time) {
	for i := range items {
		item := &items[i]
		minutes := limits[string(item.Agent)+":"+item.Key]
		if minutes > 0 && item.Kind == fleet.ReportCoverage && item.State == fleet.StateHealthy && now.Sub(item.Updated.Time) > fleet.SafeMinutesDuration(uint64(minutes)) {
			item.State = fleet.StateStale
			item.Attention = true
		}
	}
	slices.SortStableFunc(items, func(a, b fleet.WorkItem) int { return workPriority(a) - workPriority(b) })
}

func workPriority(item fleet.WorkItem) int {
	s := item.State
	if s == fleet.StateBlocked || s == fleet.StateFailed {
		return 0
	}
	if item.Attention || s.IsAttention() {
		return 1
	}
	if s == fleet.StateHealthy {
		return 3
	}
	return 2
}
