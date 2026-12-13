package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/harness"
	"github.com/mbriggs/fleet/internal/store"
)

type outputParserRunner struct {
	d               *Daemon
	ctx             context.Context
	approvalCtx     context.Context
	sessionID       fleet.SessionID
	agentID         fleet.AgentID
	harnessKind     fleet.HarnessKind
	adapter         harness.Adapter
	parser          harness.OutputParser
	maxTurns        *int64
	maxBudgetUSD    *float64
	ctrl            *SessionController
	stdinCh         chan string
	stdinClosed     bool
	agg             parsedAggregate
	runTurns        int64
	runCost         float64
	turnCompleted   bool
	activeApprovals int
	approvalWG      sync.WaitGroup
	approvalDoneCh  chan struct{}
	pendingEvents   []fleet.SessionEventKind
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
	adapter := harness.For(harnessKind)
	approvalCtx, cancelApprovals := context.WithCancel(ctrl.Context())
	defer cancelApprovals()

	r := &outputParserRunner{
		d:              d,
		ctx:            context.Background(),
		approvalCtx:    approvalCtx,
		sessionID:      sessionID,
		agentID:        agentID,
		harnessKind:    harnessKind,
		adapter:        adapter,
		parser:         adapter.NewParser(prior),
		maxTurns:       maxTurns,
		maxBudgetUSD:   maxBudgetUSD,
		ctrl:           ctrl,
		stdinCh:        stdinCh,
		approvalDoneCh: make(chan struct{}, maxConcurrentApprovals),
	}

	ticker := time.NewTicker(eventFlushInterval)
	defer ticker.Stop()

	for running := true; running; {
		select {
		case item, ok := <-lineCh:
			if !ok {
				running = false
				continue
			}
			r.handleLine(item)
		case <-r.approvalDoneCh:
			r.onApprovalDone()
		case <-ticker.C:
			r.flushEvents()
		}
	}

	cancelApprovals()
	r.awaitPendingApprovals()
	r.closeStdin()
	r.flushEvents()

	if r.agg.Summary == nil {
		r.agg.Summary = r.parser.FallbackSummary()
	}
	return r.agg
}

func (r *outputParserRunner) closeStdin() {
	if r.stdinCh != nil && !r.stdinClosed {
		r.stdinClosed = true
		close(r.stdinCh)
	}
}

func (r *outputParserRunner) sendStdin(wire string) {
	if r.stdinCh == nil || r.stdinClosed {
		return
	}
	select {
	case r.stdinCh <- wire:
	case <-r.approvalCtx.Done():
	}
}

func (r *outputParserRunner) flushEvents() {
	if len(r.pendingEvents) == 0 {
		return
	}
	batch := r.pendingEvents
	r.pendingEvents = nil
	_, _ = r.d.db.AppendEventsBatch(r.ctx, r.sessionID, batch)
	for i := range batch {
		evCopy := batch[i]
		r.d.emit(fleet.DomainEvent{
			Type:      fleet.DomainSessionOutput,
			SessionID: r.sessionID,
			AgentID:   r.agentID,
			Event:     &evCopy,
		})
	}
}

func (r *outputParserRunner) handleLine(item OutputLine) {
	if item.IsStderr {
		r.pendingEvents = append(r.pendingEvents, fleet.SessionEventKind{Kind: fleet.EventStderr, Text: item.Text})
	} else {
		r.applyParsedLine(r.parser.ParseLine(item.Text))
	}
	if len(r.pendingEvents) >= eventFlushBatchSize {
		r.flushEvents()
	}
}

func (r *outputParserRunner) applyParsedLine(parsed harness.ParsedOutput) {
	if parsed.SessionID != nil {
		sid := *parsed.SessionID
		r.agg.SessionID = &sid
		_ = r.d.db.UpdateSessionNativeID(r.ctx, r.sessionID, sid)
	}
	r.accumulateUsage(parsed.UsageDelta)
	if parsed.FinalSummary != nil {
		s := *parsed.FinalSummary
		r.agg.Summary = &s
	}
	for i := range parsed.Events {
		ev := parsed.Events[i]
		if ev.IsEphemeralDelta() {
			evCopy := ev
			r.d.emit(fleet.DomainEvent{Type: fleet.DomainSessionOutput, SessionID: r.sessionID, AgentID: r.agentID, Event: &evCopy})
		} else {
			r.pendingEvents = append(r.pendingEvents, ev)
		}
	}
	r.dispatchApprovals(parsed.ApprovalRequests)
	if parsed.TurnCompleted {
		r.turnCompleted = true
		if r.activeApprovals == 0 {
			r.closeStdin()
		}
	}
}

func (r *outputParserRunner) accumulateUsage(delta fleet.UsageDelta) {
	r.agg.UsageDelta.InputTokens += delta.InputTokens
	r.agg.UsageDelta.OutputTokens += delta.OutputTokens
	r.agg.UsageDelta.Turns += delta.Turns
	r.runTurns += delta.Turns
	if delta.CostUSD != nil {
		cur := 0.0
		if r.agg.UsageDelta.CostUSD != nil {
			cur = *r.agg.UsageDelta.CostUSD
		}
		next := cur + *delta.CostUSD
		r.agg.UsageDelta.CostUSD = &next
		r.runCost += *delta.CostUSD
	}
	if r.maxTurns != nil && r.runTurns > *r.maxTurns {
		r.ctrl.RequestGuardrail(fmt.Sprintf("session exceeded max_turns guardrail (%d > %d)", r.runTurns, *r.maxTurns))
	}
	if r.maxBudgetUSD != nil && r.runCost > *r.maxBudgetUSD {
		r.ctrl.RequestGuardrail(fmt.Sprintf("session exceeded max_budget_usd guardrail ($%.3f > $%.2f)", r.runCost, *r.maxBudgetUSD))
	}
}

func (r *outputParserRunner) dispatchApprovals(reqs []harness.ApprovalRequest) {
	for _, req := range reqs {
		if reason, blocked := checkApprovalPolicy(r.d.paths.Home, req); blocked {
			r.pendingEvents = append(r.pendingEvents, fleet.SessionEventKind{
				Kind: fleet.EventWarning,
				Text: fmt.Sprintf("Auto-denied tool approval (%s): %s", req.Summary, reason),
			})
			if wire, ok := r.adapter.FormatApprovalResponse(req, harness.ApprovalDecision{Allow: false, Reason: reason}); ok {
				r.sendStdin(wire)
			}
			continue
		}
		if r.stdinCh == nil || r.stdinClosed {
			continue
		}
		if r.activeApprovals >= maxConcurrentApprovals {
			if wire, ok := r.adapter.FormatApprovalResponse(req, harness.ApprovalDecision{
				Allow:  false,
				Reason: "too many concurrent pending tool approvals",
			}); ok {
				r.sendStdin(wire)
			}
			continue
		}
		r.activeApprovals++
		r.approvalWG.Add(1)
		reqCopy := req
		go func() {
			defer r.approvalWG.Done()
			defer func() {
				select {
				case r.approvalDoneCh <- struct{}{}:
				default:
				}
			}()
			r.d.forwardToolApproval(r.approvalCtx, r.sessionID, r.agentID, r.harnessKind, reqCopy, r.stdinCh)
		}()
	}
}

func (r *outputParserRunner) onApprovalDone() {
	if r.activeApprovals > 0 {
		r.activeApprovals--
	}
	if r.turnCompleted && r.activeApprovals == 0 {
		r.closeStdin()
	}
}

func (r *outputParserRunner) awaitPendingApprovals() {
	// Wait briefly for in-flight approval goroutines so inlineWaiters & SQLite questions are always cleaned up.
	waitDone := make(chan struct{})
	go func() {
		r.approvalWG.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(1 * time.Second):
	}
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
