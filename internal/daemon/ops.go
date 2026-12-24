package daemon

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
)

// Coalescing must never promote a queued research request to an implementation.
func pendingMode(messages []fleet.PendingMessage, mode *fleet.HandoffMode) *fleet.HandoffMode {
	for _, m := range messages {
		if m.Mode == nil {
			continue
		}
		if *m.Mode == fleet.HandoffAsk {
			return m.Mode
		}
		if mode == nil || *mode == fleet.HandoffSend {
			mode = m.Mode
		}
	}
	return mode
}

func (d *Daemon) OpsHistory(ctx context.Context, caller fleet.Caller, f fleet.OpsFilter) ([]fleet.OpsDecision, error) {
	if err := caller.RequireDispatch(); err != nil {
		return nil, err
	}
	if f.Thread != "" {
		t, err := d.db.ResolveThreadRef(ctx, f.Thread)
		if err != nil {
			return nil, err
		}
		f.Thread = string(t.ID)
	}
	return d.db.OpsHistory(ctx, f)
}

// BeginOpsAction is called before an authenticated coordinator mutation.
func (d *Daemon) BeginOpsAction(ctx context.Context, caller fleet.Caller, a *fleet.OpsDecision, ref string) error {
	if err := caller.RequireDispatch(); err != nil {
		return err
	}
	auth, ok := caller.AgentAuth()
	if !ok {
		return fleet.Forbidden("expected an Ops session")
	}
	a.Actor = string(auth.AgentID)
	a.Session = auth.SessionID
	if ref != "" {
		t, err := d.db.ResolveThreadRef(ctx, ref)
		if err != nil {
			return err
		}
		a.Thread = t.ID
		a.Agent = t.AgentID
		a.Revision = t.Revision
	} else if tid := d.callerSourceThread(ctx, caller); tid != nil {
		a.Thread = *tid
	}
	if a.Agent == "" {
		a.Agent = auth.AgentID
	}
	if strings.TrimSpace(a.Reason) == "" {
		return fleet.InvalidInput("Ops actions require --why '<rationale>'")
	}
	return d.db.RecordOps(ctx, a)
}

func (d *Daemon) FinishOpsAction(ctx context.Context, a *fleet.OpsDecision, result string) error {
	a.Result = result
	err := d.db.FinishOps(context.WithoutCancel(ctx), a)
	d.emitThreadChanged()
	return err
}

func (d *Daemon) ReviewThread(ctx context.Context, caller fleet.Caller, ref string, r fleet.OpsReview) (fleet.OpsDecision, error) {
	var a fleet.OpsDecision
	if err := caller.RequireDispatch(); err != nil {
		return a, err
	}
	r.Reason = strings.TrimSpace(r.Reason)
	if r.Revision <= 0 || r.Reason == "" {
		return a, fleet.InvalidInput("review requires --revision and reasoning")
	}
	if r.Action != "dispatch" && r.Question != "" {
		return a, fleet.InvalidInput("only dispatch accepts --question")
	}
	switch r.Action {
	case "dispatch":
		if _, err := fleet.ValidateThreadBody(r.Question); err != nil {
			return a, fleet.InvalidInput("dispatch requires --question")
		}
	case "watching":
		if strings.TrimSpace(r.Revisit) == "" {
			return a, fleet.InvalidInput("watching requires --revisit")
		}
	case "dismiss":
		if err := r.ValidateDismissal(); err != nil {
			return a, err
		}
		if err := d.mayCloseThreads(caller); err != nil {
			return a, err
		}
	case "escalate", "recommend-dismiss":
	case "recommend-verify":
		if strings.TrimSpace(r.Evidence) == "" {
			return a, fleet.InvalidInput("recommend-verify requires --evidence of the work seen working")
		}
	default:
		return a, fleet.InvalidInput("invalid review verdict")
	}
	t, err := d.db.ResolveThreadRef(ctx, ref)
	if err != nil {
		return a, err
	}
	unlock := d.reg.lockThreadDispatch(t.ID)
	defer unlock()
	a = fleet.OpsDecision{OpsReview: r, Agent: t.AgentID, Thread: t.ID, Target: t.Title, Actor: "operator"}
	if auth, ok := caller.AgentAuth(); ok {
		a.Actor = string(auth.AgentID)
		a.Session = auth.SessionID
		if auth.AgentID == t.AgentID && r.Action == "dispatch" {
			return a, fleet.Forbidden("cannot dispatch a review to yourself")
		}
	}
	if r.Action == "dismiss" {
		return a, d.closeForOps(ctx, &a)
	}
	if err = d.db.RecordOps(ctx, &a); err != nil {
		return a, err
	}
	result := "recorded"
	if r.Action == "dispatch" {
		var sess fleet.SessionRecord
		agent, e := d.agents.Get(t.AgentID)
		if e == nil {
			mode := fleet.HandoffAsk
			sess, e = d.dispatchThreadTurn(ctx, agent, t.ID, r.Question, &mode)
		}
		err = e
		if err != nil {
			result = "failed: " + err.Error()
		} else {
			a.FollowUp = &sess.ID
			result = "dispatched ask " + string(sess.ID)
		}
	}
	if e := d.FinishOpsAction(ctx, &a, result); e != nil {
		return a, e
	}
	return a, err
}

// mayCloseThreads limits closing to a review by the agent that coordinates the others. What it may close is decided
// with the thread itself, in the same step that closes it.
func (d *Daemon) mayCloseThreads(caller fleet.Caller) error {
	auth, ok := caller.AgentAuth()
	if !ok {
		return fleet.InvalidInput("close the thread yourself with fleet thread dismiss")
	}
	ops, err := d.findOpsAgent()
	if err != nil {
		return err
	}
	if ops == nil || ops.Meta.Name != auth.AgentID || !auth.ReviewOnly {
		return fleet.Forbidden("only an Ops review can dismiss a thread; use recommend-dismiss")
	}
	return nil
}

func midnight() fleet.Timestamp {
	now := time.Now()
	return fleet.NewTimestamp(time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()))
}

func (d *Daemon) opsPolicy(ctx context.Context) (fleet.OpsPolicy, error) {
	p, err := d.db.OpsPolicy(ctx, midnight())
	if err != nil {
		return p, err
	}
	p.Recent, err = d.closedLately(ctx, time.Now())
	return p, err
}

// closedLately goes back to yesterday, or as far as it takes to include every closure you haven't been told about.
func (d *Daemon) closedLately(ctx context.Context, now time.Time) ([]fleet.OpsDecision, error) {
	return d.db.ClosedLately(ctx, fleet.NewTimestamp(time.Date(now.Year(), now.Month(), now.Day()-1, 0, 0, 0, 0, now.Location())))
}

func (d *Daemon) closeForOps(ctx context.Context, a *fleet.OpsDecision) error {
	if a.DuplicateOf != "" {
		other, err := d.db.ResolveThreadRef(ctx, a.DuplicateOf)
		if err != nil {
			return err
		}
		a.DuplicateOf = string(other.ID)
	}
	if err := d.db.CloseOps(ctx, a, midnight()); err != nil {
		return err
	}
	d.emitThreadChanged()
	return nil
}

func (d *Daemon) OpsPolicy(ctx context.Context, caller fleet.Caller) (fleet.OpsPolicy, error) {
	if err := caller.RequireOperator(); err != nil {
		return fleet.OpsPolicy{}, err
	}
	return d.opsPolicy(ctx)
}

func (d *Daemon) OpsDecision(ctx context.Context, caller fleet.Caller, id int64) (fleet.OpsDecision, error) {
	if err := caller.RequireOperator(); err != nil {
		return fleet.OpsDecision{}, err
	}
	return d.db.OpsDecision(ctx, id)
}

// SetOpsLevel changes what Ops may close by itself.
func (d *Daemon) SetOpsLevel(ctx context.Context, caller fleet.Caller, level fleet.OpsLevel, revision int64) (fleet.OpsPolicy, error) {
	if err := caller.RequireOperator(); err != nil {
		return fleet.OpsPolicy{}, err
	}
	level, err := fleet.ParseOpsLevel(string(level))
	if err != nil {
		return fleet.OpsPolicy{}, err
	}
	if err := d.db.SetOpsLevel(ctx, level, revision); err != nil {
		return fleet.OpsPolicy{}, err
	}
	d.emitThreadChanged()
	return d.opsPolicy(ctx)
}

// SetHumanOnly keeps an agent's threads, or a single one, for you to close, or stops doing so.
func (d *Daemon) SetHumanOnly(ctx context.Context, caller fleet.Caller, req fleet.HumanOnlyChange) (fleet.OpsPolicy, error) {
	if err := caller.RequireOperator(); err != nil {
		return fleet.OpsPolicy{}, err
	}
	h, err := d.humanOnly(ctx, req)
	if err != nil {
		return fleet.OpsPolicy{}, err
	}
	change := d.db.UnkeepForHuman
	if req.On {
		change = d.db.KeepForHuman
	}
	if err := change(ctx, h); err != nil {
		return fleet.OpsPolicy{}, err
	}
	d.emitThreadChanged()
	return d.opsPolicy(ctx)
}

func (d *Daemon) humanOnly(ctx context.Context, req fleet.HumanOnlyChange) (fleet.OpsHumanOnly, error) {
	if (req.Agent == "") == (req.Thread == "") {
		return fleet.OpsHumanOnly{}, fleet.InvalidInput("name an agent or a thread")
	}
	if req.Thread != "" {
		t, err := d.db.ResolveThreadRef(ctx, req.Thread)
		return fleet.OpsHumanOnly{Thread: t.ID}, err
	}
	// One that was deleted can still be taken off.
	if req.On {
		if _, err := d.agents.Get(req.Agent); err != nil {
			return fleet.OpsHumanOnly{}, err
		}
	}
	return fleet.OpsHumanOnly{Agent: req.Agent}, nil
}

func preferenceTarget(c fleet.OpsCorrection, prev fleet.OpsDecision) (fleet.MemoryTarget, error) {
	target := fleet.MemoryTarget{Target: "agent", AgentID: fleet.AgentID(prev.Actor)}
	if c.Preference != "" {
		if strings.ContainsAny(c.Preference, "\r\n") {
			return target, fleet.InvalidInput("use a single-line preference")
		}
		switch c.Scope {
		case "fleet":
			target.Target = "long_term"
		case "workspace":
			target.AgentID = prev.Agent
		case "ops":
			if prev.Actor == "operator" {
				target.AgentID = "ops"
			}
		default:
			return target, fleet.InvalidInput("choose ops, workspace or fleet memory")
		}
	}
	return target, nil
}

func (d *Daemon) CorrectOps(ctx context.Context, caller fleet.Caller, id int64, c fleet.OpsCorrection) (fleet.OpsDecision, error) {
	var a fleet.OpsDecision
	if err := caller.RequireOperator(); err != nil {
		return a, err
	}
	prev, err := d.db.OpsDecision(ctx, id)
	if err != nil {
		return a, err
	}
	c.Reason = strings.TrimSpace(c.Reason)
	if c.Reason == "" || prev.Action == "correct" || prev.Action == "accept" {
		return a, fleet.InvalidInput("select an Ops decision and explain the correction")
	}
	c.Preference = strings.TrimSpace(c.Preference)
	target, err := preferenceTarget(c, prev)
	if err != nil {
		return a, err
	}
	if c.Redirect != "" {
		if _, err := fleet.ValidateThreadBody(c.Redirect); err != nil {
			return a, err
		}
		if prev.Thread == "" || c.Revision <= 0 {
			return a, fleet.InvalidInput("redirect requires a thread and current revision")
		}
	}
	a = fleet.OpsDecision{OpsReview: fleet.OpsReview{Action: "correct", Reason: c.Reason, Question: c.Redirect, Revision: c.Revision}, Parent: id, Actor: "operator", Agent: prev.Agent, Thread: prev.Thread, Target: prev.Target, Preference: c.Preference, Scope: c.Scope}
	result := "correction recorded"
	if prev.Action == "dismiss" {
		// Undoing it is the correction, and moves the thread on.
		t, e := d.db.UndoOps(ctx, &a, fmt.Sprintf("Reopened after Ops #%d: %s", id, c.Reason))
		if fleet.IsKind(e, fleet.ErrConflict) {
			// Asked twice, perhaps because the first answer got lost.
			if saved, err := d.db.OpsCorrection(ctx, id); err == nil && c.Repeats(saved) {
				return saved, nil
			}
		}
		if e != nil {
			return a, e
		}
		c.Revision, result = t.Revision, a.Result
	} else if err = d.db.RecordOps(ctx, &a); err != nil {
		return a, err
	}
	if c.Redirect != "" {
		mode := fleet.HandoffAsk
		_, sess, e := d.ReplyThread(ctx, caller, ReplyThreadReq{Ref: string(prev.Thread), Body: c.Redirect, Mode: &mode, ExpectedRevision: c.Revision})
		err = e
		if err == nil {
			a.FollowUp = &sess.ID
			result += "; redirected (ask) " + string(sess.ID)
		}
	}
	if err == nil && c.Preference != "" {
		var path fleet.RelMemoryPath
		path, err = d.AppendMemory(ctx, caller, target, c.Preference)
		if err == nil {
			result += fmt.Sprintf("; saved %s", path)
		}
	}
	if err != nil {
		result += "; failed: " + err.Error()
	}
	if e := d.FinishOpsAction(ctx, &a, result); e != nil {
		return a, e
	}
	return a, err
}

// AcceptOps uses the reviewed revision, never a newly fetched revision.
func (d *Daemon) AcceptOps(ctx context.Context, caller fleet.Caller, id int64) (fleet.OpsDecision, error) {
	var a fleet.OpsDecision
	if err := caller.RequireOperator(); err != nil {
		return a, err
	}
	prev, err := d.db.OpsDecision(ctx, id)
	if err != nil {
		return a, err
	}
	disposition, ok := prev.Recommends()
	if !ok || prev.Corrected || prev.Result != "recorded" {
		return a, fleet.Conflict("no active recommendation to accept")
	}
	a = fleet.OpsDecision{OpsReview: fleet.OpsReview{Action: "accept", Reason: prev.Reason, Revision: prev.Revision}, Parent: id, Actor: "operator", Agent: prev.Agent, Thread: prev.Thread, Target: prev.Target}
	if err := d.db.AcceptOps(ctx, &a, disposition, fmt.Sprintf("Accepted Ops #%d: %s", id, prev.Reason)); err != nil {
		return a, err
	}
	d.emitThreadChanged()
	return a, nil
}
