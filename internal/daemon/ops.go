package daemon

import (
	"context"
	"fmt"
	"strings"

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
	case "escalate", "recommend-dismiss":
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
	if err = d.db.RecordOps(ctx, &a); err != nil {
		return a, err
	}
	result := "recorded"
	if r.Action == "dispatch" {
		var sess fleet.SessionRecord
		agent, e := d.agents.Get(t.AgentID)
		if e == nil {
			mode := fleet.HandoffAsk
			sess, e = d.dispatchThreadTurn(ctx, agent, t.ID, r.Question, &mode, nil)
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
	if err = d.db.RecordOps(ctx, &a); err != nil {
		return a, err
	}
	result := "correction recorded"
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
	if prev.Action != "recommend-dismiss" || prev.Corrected || prev.Result != "recorded" {
		return a, fleet.Conflict("no active dismissal recommendation")
	}
	a = fleet.OpsDecision{OpsReview: fleet.OpsReview{Action: "accept", Reason: prev.Reason, Revision: prev.Revision}, Parent: id, Actor: "operator", Agent: prev.Agent, Thread: prev.Thread, Target: prev.Target}
	if err = d.db.RecordOps(ctx, &a); err != nil {
		return a, err
	}
	_, _, err = d.ResolveThread(ctx, caller, string(prev.Thread), fleet.ThreadDismissed, fmt.Sprintf("Accepted Ops #%d: %s", id, prev.Reason), prev.Revision)
	result := "dismissed"
	if err != nil {
		result = "failed: " + err.Error()
	}
	if e := d.FinishOpsAction(ctx, &a, result); e != nil {
		return a, e
	}
	return a, err
}
