package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/store"
)

const agentInboxThreadKey = "inbox"

// StartThreadReq starts a new durable thread owned by a single agent and runs its opening turn.
type StartThreadReq struct {
	AgentID        fleet.AgentID
	Key            *string
	Title          string
	Body           string
	Mode           *fleet.HandoffMode
	SourceThreadID *fleet.ThreadID
	ReplyChannel   *string
}

// ReplyThreadReq appends an operator reply to an existing thread and dispatches or queues its next turn.
type ReplyThreadReq struct {
	ExpectedRevision int64
	Ref              string
	Body             string
	Mode             *fleet.HandoffMode
	ReplyChannel     *string
}

// ThreadDetail bundles a thread summary with its chronological posts, linked sessions, artifacts, and open gates.
type ThreadDetail struct {
	Thread           fleet.ThreadSummary    `json:"thread"`
	Posts            []fleet.ThreadPost     `json:"posts"`
	Sessions         []fleet.SessionRecord  `json:"sessions"`
	Artifacts        []fleet.ArtifactRecord `json:"artifacts"`
	PendingQuestions []fleet.QuestionRecord `json:"pending_questions"`
	// Settled are the questions its own runs asked that no longer wait, oldest first.
	Settled []fleet.QuestionRecord `json:"settled"`
	// Origin is the run that opened it, when nobody asked for it in a post.
	Origin *fleet.SessionRecord `json:"origin"`
}

// StartThread creates a single-owner thread with an opening post and starts its first execution turn.
func (d *Daemon) StartThread(ctx context.Context, caller fleet.Caller, req StartThreadReq) (fleet.ThreadRecord, fleet.SessionRecord, error) {
	if err := caller.RequireDispatch(); err != nil {
		return fleet.ThreadRecord{}, fleet.SessionRecord{}, err
	}
	body, err := fleet.ValidateThreadBody(req.Body)
	if err != nil {
		return fleet.ThreadRecord{}, fleet.SessionRecord{}, err
	}
	agent, err := d.agents.Get(req.AgentID)
	if err != nil {
		return fleet.ThreadRecord{}, fleet.SessionRecord{}, err
	}

	authorKind, authorID := threadPostAuthor(caller)
	sourceID := req.SourceThreadID
	if sourceID == nil {
		sourceID = d.callerSourceThread(ctx, caller)
	}

	thread, _, err := d.db.CreateThread(ctx, store.NewThread{
		AgentID:        req.AgentID,
		Key:            req.Key,
		Title:          req.Title,
		Disposition:    fleet.ThreadOpen,
		SourceThreadID: sourceID,
		InitialPost: &store.NewThreadPost{
			AuthorKind: authorKind,
			AuthorID:   authorID,
			Kind:       fleet.PostMessage,
			Body:       body,
		},
	})
	if err != nil {
		return fleet.ThreadRecord{}, fleet.SessionRecord{}, err
	}
	d.emitThreadChanged()

	sess, err := d.dispatchThreadTurn(ctx, agent, thread.ID, body, req.Mode, req.ReplyChannel)
	if err != nil {
		return thread, fleet.SessionRecord{}, err
	}
	return thread, sess, nil
}

// ReplyThread posts a reply onto an existing thread, protecting pending tool approvals and serializing active turns.
func (d *Daemon) ReplyThread(ctx context.Context, caller fleet.Caller, req ReplyThreadReq) (fleet.ThreadPost, fleet.SessionRecord, error) {
	if err := caller.RequireDispatch(); err != nil {
		return fleet.ThreadPost{}, fleet.SessionRecord{}, err
	}
	body, err := fleet.ValidateThreadBody(req.Body)
	if err != nil {
		return fleet.ThreadPost{}, fleet.SessionRecord{}, err
	}
	thread, err := d.db.ResolveThreadRef(ctx, req.Ref)
	if err != nil {
		return fleet.ThreadPost{}, fleet.SessionRecord{}, err
	}
	if err := caller.AuthorizeAgentScope(thread.AgentID); err != nil {
		return fleet.ThreadPost{}, fleet.SessionRecord{}, err
	}
	agent, err := d.agents.Get(thread.AgentID)
	if err != nil {
		return fleet.ThreadPost{}, fleet.SessionRecord{}, err
	}

	return d.replyThreadLocked(ctx, caller, agent, thread, body, req.Mode, req.ReplyChannel, req.ExpectedRevision)
}

func (d *Daemon) replyThreadLocked(
	ctx context.Context,
	caller fleet.Caller,
	agent fleet.AgentDef,
	thread fleet.ThreadRecord,
	body string,
	mode *fleet.HandoffMode,
	replyChannel *string,
	expected int64,
) (fleet.ThreadPost, fleet.SessionRecord, error) {
	kind, id := threadPostAuthor(caller)
	return d.postThreadTurn(ctx, kind, id, agent, thread, body, mode, replyChannel, expected)
}

// postThreadTurn posts as the given author, then starts or queues the agent's turn.
func (d *Daemon) postThreadTurn(
	ctx context.Context,
	authorKind fleet.ThreadAuthorKind,
	authorID string,
	agent fleet.AgentDef,
	thread fleet.ThreadRecord,
	body string,
	mode *fleet.HandoffMode,
	replyChannel *string,
	expected int64,
) (fleet.ThreadPost, fleet.SessionRecord, error) {
	unlock := d.reg.lockThreadDispatch(thread.ID)
	defer unlock()

	hasApproval, err := d.hasPendingThreadApproval(ctx, thread.ID)
	if err != nil {
		return fleet.ThreadPost{}, fleet.SessionRecord{}, err
	}
	if hasApproval {
		return fleet.ThreadPost{}, fleet.SessionRecord{}, fleet.Conflict("pending tool approval on this thread; approve or deny it explicitly before replying")
	}

	var nextDisp *fleet.ThreadDisposition
	if thread.Disposition != fleet.ThreadOpen {
		open := fleet.ThreadOpen
		nextDisp = &open
	}
	_, post, err := d.db.AppendThreadPost(ctx, store.NewThreadPost{
		ThreadID:         thread.ID,
		ExpectedRevision: expected,
		AuthorKind:       authorKind,
		AuthorID:         authorID,
		Kind:             fleet.PostMessage,
		Disposition:      nextDisp,
		Body:             body,
	})
	if err != nil {
		return fleet.ThreadPost{}, fleet.SessionRecord{}, err
	}
	d.emitThreadChanged()

	active, err := d.db.FindExecutingThreadSession(ctx, thread.ID)
	if err != nil {
		return post, fleet.SessionRecord{}, err
	}
	if active != nil {
		if _, err := d.db.EnqueueThreadPendingMessage(ctx, agent.Meta.Name, thread.ID, body, replyChannel, mode); err != nil {
			return post, fleet.SessionRecord{}, err
		}
		return post, *active, nil
	}

	turnText := body
	turnChannel := replyChannel
	pending, err := d.db.ClaimThreadPendingMessages(ctx, thread.ID)
	if err != nil {
		return post, fleet.SessionRecord{}, err
	}
	if len(pending) > 0 {
		mode = pendingMode(pending, mode)
		turnText, turnChannel = coalescePendingMessages(pending, &turnText, turnChannel)
	}
	sess, err := d.dispatchThreadTurn(ctx, agent, thread.ID, turnText, mode, turnChannel)
	if err != nil {
		return post, fleet.SessionRecord{}, err
	}
	return post, sess, nil
}

func (d *Daemon) dispatchThreadTurn(
	ctx context.Context,
	agent fleet.AgentDef,
	threadID fleet.ThreadID,
	text string,
	mode *fleet.HandoffMode,
	replyChannel *string,
) (fleet.SessionRecord, error) {
	tidCopy := threadID
	if agent.Meta.Repo != nil || mode != nil {
		handoffMode := fleet.HandoffSend
		if mode != nil {
			handoffMode = *mode
		} else if agent.Meta.HandoffDefault != nil {
			handoffMode = *agent.Meta.HandoffDefault
		}
		prompt := formatHandoffPrompt(handoffMode, text)
		snap := fleet.SnapshotFromAgent(agent, &handoffMode)
		msgCopy := text
		return d.enqueueSession(ctx, agent, snap, agent.Meta.Overlap, fleet.TriggerHandoff, &handoffMode, prompt, sessionOpening{
			ThreadID:     &tidCopy,
			Message:      &msgCopy,
			ReplyChannel: replyChannel,
		}, nil)
	}

	resumed, resetReason, err := d.tryResumeRecentThread(ctx, agent.Meta.Name, &tidCopy, text, replyChannel)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	if resumed != nil {
		return *resumed, nil
	}

	snap := fleet.SnapshotFromAgent(agent, nil)
	msgCopy := text
	return d.enqueueSession(ctx, agent, snap, agent.Meta.Overlap, fleet.TriggerMessage, nil, text, sessionOpening{
		ThreadID:     &tidCopy,
		Message:      &msgCopy,
		ResetReason:  resetReason,
		ReplyChannel: replyChannel,
	}, nil)
}

// GetOrCreateAgentInboxThread returns the rolling inbox thread (<agent>:inbox) for conversational agents like ops.
func (d *Daemon) GetOrCreateAgentInboxThread(ctx context.Context, agentID fleet.AgentID) (fleet.ThreadRecord, error) {
	if existing, found, err := d.db.GetThreadByKey(ctx, agentID, agentInboxThreadKey); err != nil {
		return fleet.ThreadRecord{}, err
	} else if found {
		return existing, nil
	}
	key := agentInboxThreadKey
	rec, _, err := d.db.CreateThread(ctx, store.NewThread{
		AgentID:     agentID,
		Key:         &key,
		Title:       fmt.Sprintf("%s inbox", agentID),
		Disposition: fleet.ThreadOpen,
	})
	if err != nil {
		if existing, found, lookupErr := d.db.GetThreadByKey(ctx, agentID, agentInboxThreadKey); lookupErr == nil && found {
			return existing, nil
		}
		return fleet.ThreadRecord{}, err
	}
	d.emitThreadChanged()
	return rec, nil
}

// ListThreads returns single-owner threads scoped to the caller's authorization boundary.
func (d *Daemon) ListThreads(ctx context.Context, caller fleet.Caller, filter fleet.ThreadFilter) ([]fleet.ThreadSummary, error) {
	if err := caller.Validate(); err != nil {
		return nil, err
	}
	if auth, ok := caller.AgentAuth(); ok && !auth.Has(fleet.CapDispatchAgents) {
		if filter.AgentID != nil && *filter.AgentID != auth.AgentID {
			return nil, fleet.Forbidden("cannot inspect another agent's threads")
		}
		aid := auth.AgentID
		filter.AgentID = &aid
	}
	return d.db.ListThreads(ctx, filter)
}

// GetThreadDetail returns a single thread's summary, posts, sessions, artifacts, and open questions.
func (d *Daemon) GetThreadDetail(ctx context.Context, caller fleet.Caller, ref string) (ThreadDetail, error) {
	if err := caller.Validate(); err != nil {
		return ThreadDetail{}, err
	}
	rec, err := d.db.ResolveThreadRef(ctx, ref)
	if err != nil {
		return ThreadDetail{}, err
	}
	if err := caller.AuthorizeAgentScope(rec.AgentID); err != nil {
		return ThreadDetail{}, err
	}
	summary, err := d.loadThreadSummary(ctx, rec)
	if err != nil {
		return ThreadDetail{}, err
	}
	posts, err := d.db.ListThreadPosts(ctx, rec.ID, threadPostLimit)
	if err != nil {
		return ThreadDetail{}, err
	}
	sessions, err := d.db.ListThreadSessions(ctx, rec.ID, 100)
	if err != nil {
		return ThreadDetail{}, err
	}
	artifacts, err := d.db.ListThreadArtifacts(ctx, rec.ID)
	if err != nil {
		return ThreadDetail{}, err
	}
	pending, settled, err := d.threadQuestions(ctx, rec.ID, sessions)
	if err != nil {
		return ThreadDetail{}, err
	}
	return ThreadDetail{
		Origin:           threadOrigin(caller, rec, posts, sessions),
		Settled:          settled,
		Thread:           summary,
		Posts:            posts,
		Sessions:         sessions,
		Artifacts:        artifacts,
		PendingQuestions: pending,
	}, nil
}

// ResolveThread records an operator verified/dismissed disposition with CAS revision checking.
func (d *Daemon) ResolveThread(
	ctx context.Context,
	caller fleet.Caller,
	ref string,
	disposition fleet.ThreadDisposition,
	reason string,
	expectedRevision int64,
) (fleet.ThreadRecord, fleet.ThreadPost, error) {
	if err := caller.RequireOperator(); err != nil {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, err
	}
	rec, err := d.db.ResolveThreadRef(ctx, ref)
	if err != nil {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, err
	}
	updated, post, err := d.db.ResolveThread(ctx, rec.ID, disposition, reason, "operator", expectedRevision)
	if err != nil {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, err
	}
	if rec.Key != nil && *rec.Key != "" {
		reportState := fleet.StateVerified
		if disposition == fleet.ThreadDismissed {
			reportState = fleet.StateDismissed
		}
		_ = d.db.ResolveWork(ctx, rec.AgentID, fleet.Report{
			Kind:   fleet.ReportWork,
			Key:    *rec.Key,
			State:  reportState,
			Detail: fleet.ClipChars(strings.TrimSpace(reason), 512),
		}, 0)
	}
	d.emitThreadChanged()
	return updated, post, nil
}

func (d *Daemon) drainThreadPendingMessages(threadID fleet.ThreadID) {
	if d.shutdownCtx.Err() != nil {
		return
	}
	unlock := d.reg.lockThreadDispatch(threadID)
	defer unlock()

	ctx := d.shutdownCtx
	active, err := d.db.FindExecutingThreadSession(ctx, threadID)
	if err != nil || active != nil {
		return
	}
	hasApproval, err := d.hasPendingThreadApproval(ctx, threadID)
	if err != nil || hasApproval {
		return
	}
	thread, found, err := d.db.GetThread(ctx, threadID)
	if err != nil || !found {
		return
	}
	pending, err := d.db.ClaimThreadPendingMessages(ctx, threadID)
	if err != nil || len(pending) == 0 {
		return
	}
	agent, err := d.agents.Get(thread.AgentID)
	if err != nil {
		slog.Warn("dropping pending thread messages for missing agent", "thread", threadID, "agent", thread.AgentID, "error", err)
		return
	}
	text, replyChan := coalescePendingMessages(pending, nil, nil)
	if text == "" {
		return
	}
	mode := pendingMode(pending, nil)
	if _, err := d.dispatchThreadTurn(ctx, agent, threadID, text, mode, replyChan); err != nil {
		slog.Warn("failed dispatching coalesced thread messages; re-enqueueing", "thread", threadID, "error", err)
		_, _ = d.db.EnqueueThreadPendingMessage(context.Background(), thread.AgentID, threadID, text, replyChan, mode)
	}
}

type threadLaneState uint8

const (
	threadLaneKeep threadLaneState = iota
	threadLaneCleared
)

func (d *Daemon) recordThreadSessionCompletion(ctx context.Context, session fleet.SessionRecord, lane threadLaneState) {
	if session.ThreadID == nil || session.Status == fleet.StatusParked {
		return
	}
	tid := *session.ThreadID
	sid := session.ID

	if lane == threadLaneCleared {
		_ = d.db.SetThreadLane(ctx, tid, nil, nil)
	} else if session.WorkspaceMode == fleet.ResolvedLane && session.LaneBranch != nil {
		wd := session.Workdir
		_ = d.db.SetThreadLane(ctx, tid, session.LaneBranch, &wd)
	}

	body, authorKind, postKind := threadCompletionPost(session)
	if body != "" {
		authorID := string(session.AgentID)
		if authorKind == fleet.AuthorSystem {
			authorID = "fleet"
		}
		if _, _, err := d.db.AppendThreadPost(ctx, store.NewThreadPost{
			ThreadID:   tid,
			SessionID:  &sid,
			AuthorKind: authorKind,
			AuthorID:   authorID,
			Kind:       postKind,
			Body:       body,
		}); err != nil {
			slog.Warn("appending thread completion post failed", "thread", tid, "session", sid, "error", err)
		}
	}
	d.emitThreadChanged()
}

func threadCompletionPost(s fleet.SessionRecord) (string, fleet.ThreadAuthorKind, fleet.ThreadPostKind) {
	if s.Status == fleet.StatusCompleted {
		if s.Summary != nil && strings.TrimSpace(*s.Summary) != "" {
			return strings.TrimSpace(*s.Summary), fleet.AuthorAgent, fleet.PostMessage
		}
		return "", fleet.AuthorAgent, fleet.PostMessage
	}
	if s.Status.IsFailure() || s.Status == fleet.StatusCancelled {
		detail := fmt.Sprintf("Session %s %s.", s.ID.Short(), failureStatusVerb(s.Status))
		if s.Error != nil && strings.TrimSpace(*s.Error) != "" {
			detail = strings.TrimSpace(*s.Error)
		}
		return detail, fleet.AuthorSystem, fleet.PostSystem
	}
	return "", fleet.AuthorSystem, fleet.PostSystem
}

func (d *Daemon) hasPendingThreadApproval(ctx context.Context, threadID fleet.ThreadID) (bool, error) {
	pending, err := d.listThreadPendingQuestions(ctx, threadID)
	if err != nil {
		return false, err
	}
	for _, q := range pending {
		if q.ToolApproval != nil {
			return true, nil
		}
	}
	return false, nil
}

const threadPostLimit = 500

// threadOrigin finds the run whose report opened the thread. Its prompt is what set the work off, and no post
// has it. An agent may only see its own.
func threadOrigin(caller fleet.Caller, rec fleet.ThreadRecord, posts []fleet.ThreadPost, sessions []fleet.SessionRecord) *fleet.SessionRecord {
	if len(posts) == 0 || len(posts) >= threadPostLimit || posts[0].SessionID == nil || posts[0].AuthorKind == fleet.AuthorOperator {
		return nil
	}
	i := slices.IndexFunc(sessions, func(s fleet.SessionRecord) bool { return s.ID == *posts[0].SessionID })
	if i < 0 || sessions[i].Prompt == "" || (caller.IsAgent() && sessions[i].AgentID != rec.AgentID) {
		return nil
	}
	return &sessions[i]
}

func (d *Daemon) listThreadPendingQuestions(ctx context.Context, threadID fleet.ThreadID) ([]fleet.QuestionRecord, error) {
	sessions, err := d.db.ListThreadSessions(ctx, threadID, 100)
	if err != nil {
		return nil, err
	}
	pending, _, err := d.threadQuestions(ctx, threadID, sessions)
	return pending, err
}

// threadQuestions splits what a thread's runs asked into what still waits and what's settled. A run that only
// reported on the thread may have asked about something else, so its settled questions are left out.
func (d *Daemon) threadQuestions(ctx context.Context, threadID fleet.ThreadID, sessions []fleet.SessionRecord) (pending, settled []fleet.QuestionRecord, err error) {
	ids := make([]fleet.SessionID, len(sessions))
	for i, s := range sessions {
		ids[i] = s.ID
	}
	bySess, err := d.db.ListQuestionsForSessions(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	pending, settled = []fleet.QuestionRecord{}, []fleet.QuestionRecord{}
	for _, s := range sessions {
		for _, q := range bySess[s.ID] {
			if q.Status == fleet.QuestionPending {
				pending = append(pending, q)
			} else if s.ThreadID != nil && *s.ThreadID == threadID {
				settled = append(settled, q)
			}
		}
	}
	slices.SortStableFunc(settled, func(a, b fleet.QuestionRecord) int { return a.CreatedAt.Time.Compare(b.CreatedAt.Time) })
	return pending, settled, nil
}

func (d *Daemon) loadThreadSummary(ctx context.Context, rec fleet.ThreadRecord) (fleet.ThreadSummary, error) {
	aid := rec.AgentID
	list, err := d.db.ListThreads(ctx, store.ThreadFilter{AgentID: &aid, IncludeClosed: true, Limit: 500})
	if err != nil {
		return fleet.ThreadSummary{}, err
	}
	for _, item := range list {
		if item.ID == rec.ID {
			return item, nil
		}
	}
	return fleet.ThreadSummary{ThreadRecord: rec}, nil
}

func (d *Daemon) callerSourceThread(ctx context.Context, caller fleet.Caller) *fleet.ThreadID {
	auth, ok := caller.AgentAuth()
	if !ok {
		return nil
	}
	sess, found, err := d.db.GetSession(ctx, auth.SessionID)
	if err != nil || !found || sess.ThreadID == nil {
		return nil
	}
	tid := *sess.ThreadID
	return &tid
}

func (d *Daemon) syncWorkReportToThread(ctx context.Context, sessionID fleet.SessionID, agentID fleet.AgentID, r fleet.Report) {
	if r.Kind != fleet.ReportWork {
		return
	}
	disp, ok := fleet.ThreadDispositionFromReport(r.State)
	if !ok {
		return
	}
	authorKind := fleet.AuthorAgent
	authorID := string(agentID)
	if sess, found, err := d.db.GetSession(ctx, sessionID); err == nil && found && sess.RoutineID != nil {
		authorKind = fleet.AuthorMonitor
		authorID = fmt.Sprintf("%s:%s", agentID, *sess.RoutineID)
	}
	sid := sessionID
	if _, _, err := d.db.UpsertKeyedThread(ctx, store.UpsertKeyedThreadPost{
		AgentID:     agentID,
		Key:         r.Key,
		Title:       strings.TrimSpace(r.Title),
		SessionID:   &sid,
		AuthorKind:  authorKind,
		AuthorID:    authorID,
		Kind:        fleet.PostUpdate,
		Disposition: disp,
		Body:        r.Detail,
	}); err != nil {
		slog.Warn("syncing work report to thread failed", "agent", agentID, "key", r.Key, "error", err)
		return
	}
	d.emitThreadChanged()
}

func (d *Daemon) appendThreadArtifactPost(ctx context.Context, art fleet.ArtifactRecord) {
	if art.ThreadID == nil {
		return
	}
	payload, _ := json.Marshal(struct {
		ArtifactID int64  `json:"artifact_id"`
		Kind       string `json:"kind"`
		Label      string `json:"label"`
		Location   string `json:"location"`
	}{art.ID, art.Kind, art.Label, art.Location})
	sid := art.SessionID
	body := fmt.Sprintf("Attached %s: %s (%s)", art.Kind, art.Label, art.Location)
	if _, _, err := d.db.AppendThreadPost(ctx, store.NewThreadPost{
		ThreadID:   *art.ThreadID,
		SessionID:  &sid,
		AuthorKind: fleet.AuthorAgent,
		AuthorID:   string(art.AgentID),
		Kind:       fleet.PostArtifact,
		Body:       body,
		Payload:    payload,
	}); err != nil {
		slog.Warn("appending artifact post to thread failed", "thread", *art.ThreadID, "error", err)
		return
	}
	d.emitThreadChanged()
}

func threadPostAuthor(caller fleet.Caller) (fleet.ThreadAuthorKind, string) {
	if auth, ok := caller.AgentAuth(); ok {
		return fleet.AuthorAgent, string(auth.AgentID)
	}
	return fleet.AuthorOperator, "operator"
}

// ReplyTelegramThread routes a Telegram reply directly to a thread and requests Telegram delivery for the response.
func (d *Daemon) ReplyTelegramThread(ctx context.Context, caller fleet.Caller, threadID fleet.ThreadID, body string) (fleet.ThreadPost, fleet.SessionRecord, error) {
	ch := replyChannelTelegram
	return d.ReplyThread(ctx, caller, ReplyThreadReq{
		Ref:          threadID.String(),
		Body:         body,
		ReplyChannel: &ch,
	})
}

// StartTelegramThread starts a new workspace thread from Telegram and routes its completion reply back to Telegram.
func (d *Daemon) StartTelegramThread(ctx context.Context, caller fleet.Caller, agentID fleet.AgentID, body string, mode fleet.HandoffMode) (fleet.ThreadRecord, fleet.SessionRecord, error) {
	ch := replyChannelTelegram
	m := mode
	return d.StartThread(ctx, caller, StartThreadReq{
		AgentID:      agentID,
		Body:         body,
		Mode:         &m,
		ReplyChannel: &ch,
	})
}

// LookupTelegramMessage resolves a delivered Telegram chunk ID to its Fleet thread/question target.
func (d *Daemon) LookupTelegramMessage(ctx context.Context, caller fleet.Caller, messageID string) (*fleet.TelegramMessageRecord, error) {
	if err := caller.RequireOperator(); err != nil {
		return nil, err
	}
	return d.db.LookupTelegramMessage(ctx, messageID)
}

func (d *Daemon) emitThreadChanged() {
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeThreads})
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
}
