package daemon

import (
	"context"
	"fmt"

	"github.com/mbriggs/fleet/internal/fleet"
)

// CreateAgentInput configures Daemon.CreateAgent.
type CreateAgentInput struct {
	Name        fleet.AgentID
	Template    fleet.AgentTemplate
	Harness     *fleet.HarnessKind
	Repo        *string
	Description *string
	Workspace   *fleet.WorkspacePolicy
	Delivery    *fleet.DeliveryPolicy
	PostCheck   *string
}

// CreateRoutineInput configures Daemon.CreateRoutine.
type CreateRoutineInput struct {
	Name         fleet.RoutineID
	Template     fleet.RoutineTemplate
	Schedule     *string
	Description  *string
	Instructions *string
}

// CalibrationMode controls whether CalibrateAgent computes only or applies changes.
type CalibrationMode int

const (
	CalibrationDryRun CalibrationMode = iota
	CalibrationApply
)

func (d *Daemon) CreateAgent(caller fleet.Caller, in CreateAgentInput) (fleet.AgentDef, error) {
	if err := caller.RequireOperator(); err != nil {
		return fleet.AgentDef{}, err
	}
	cfg := d.Config()
	harnessKind := cfg.DefaultHarness
	if in.Harness != nil {
		harnessKind = *in.Harness
	}
	draft := fleet.BuildTemplateAgent(in.Name, in.Template, harnessKind, in.Repo, in.Description, d.agents.Dir())
	if in.Workspace != nil {
		draft.Meta.Workspace = *in.Workspace
	}
	if in.Delivery != nil {
		draft.Meta.Delivery = *in.Delivery
	}
	if in.PostCheck != nil {
		pc := *in.PostCheck
		draft.Meta.PostCheck = &pc
	}
	created, err := d.agents.Create(draft)
	if err != nil {
		return fleet.AgentDef{}, err
	}
	if in.Template == fleet.TemplateOps {
		summary := fleet.BuildTemplateRoutine(fleet.RoutineSummary, fleet.RoutineTemplateSummary, nil, nil, d.agents.RoutinesDirFor(created.Meta.Name))
		if _, err := d.agents.CreateRoutine(created.Meta.Name, summary); err != nil {
			return fleet.AgentDef{}, err
		}
		if created, err = d.agents.Get(created.Meta.Name); err != nil {
			return fleet.AgentDef{}, err
		}
	}
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	return created, nil
}

func (d *Daemon) AgentAvatar(caller fleet.Caller, id fleet.AgentID) ([]byte, error) {
	if err := caller.RequireOperator(); err != nil {
		return nil, err
	}
	return d.agents.Avatar(id)
}

func (d *Daemon) SetAgentAvatar(caller fleet.Caller, id fleet.AgentID, rgba []byte) error {
	if err := caller.RequireOperator(); err != nil {
		return err
	}
	if err := d.agents.SetAvatar(id, rgba); err != nil {
		return err
	}
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	return nil
}

func (d *Daemon) GetAgentSource(caller fleet.Caller, id fleet.AgentID) (path, content string, err error) {
	if err := caller.RequireOperator(); err != nil {
		return "", "", err
	}
	content, err = d.agents.ReadSource(id)
	if err != nil {
		return "", "", err
	}
	return d.agents.PathFor(id), content, nil
}

func (d *Daemon) UpdateAgentSource(caller fleet.Caller, id fleet.AgentID, content string, expected *fleet.Revision) (fleet.AgentDef, error) {
	if err := caller.RequireOperator(); err != nil {
		return fleet.AgentDef{}, err
	}
	updated, err := d.agents.SaveSource(id, content, expected)
	if err != nil {
		return fleet.AgentDef{}, err
	}
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	return updated, nil
}

// editAttempts is how often an edit starts over when the file changes between reading and saving it.
const editAttempts = 3

// EditAgent changes only the settings and instructions that the edit names.
func (d *Daemon) EditAgent(caller fleet.Caller, id fleet.AgentID, edit fleet.DefinitionEdit) (path, content string, err error) {
	return editDefinition(edit, fleet.ApplyDefinitionEdit[fleet.AgentMeta],
		func() (string, string, error) { return d.GetAgentSource(caller, id) },
		func(content string, expected *fleet.Revision) error {
			_, err := d.UpdateAgentSource(caller, id, content, expected)
			return err
		})
}

// EditRoutine changes only the settings and instructions that the edit names.
func (d *Daemon) EditRoutine(caller fleet.Caller, agentID fleet.AgentID, routineID fleet.RoutineID, edit fleet.DefinitionEdit) (path, content string, err error) {
	return editDefinition(edit, fleet.ApplyDefinitionEdit[fleet.RoutineMeta],
		func() (string, string, error) { return d.GetRoutineSource(caller, agentID, routineID) },
		func(content string, expected *fleet.Revision) error {
			_, err := d.UpdateRoutineSource(caller, agentID, routineID, content, expected)
			return err
		})
}

func editDefinition(edit fleet.DefinitionEdit, apply func(string, fleet.DefinitionEdit) (string, error), read func() (string, string, error), save func(string, *fleet.Revision) error) (path, content string, err error) {
	for range editAttempts {
		path, content, err = read()
		if err != nil {
			return "", "", err
		}
		var edited string
		// This is what refuses instructions that changed since they were opened.
		if edited, err = apply(content, edit); err != nil {
			return "", "", err
		}
		expected := fleet.RevisionOf(content)
		if err = save(edited, &expected); err == nil {
			return path, edited, nil
		}
		if _, now, again := read(); again != nil || fleet.RevisionOf(now) == expected {
			break
		}
	}
	return "", "", err
}

func (d *Daemon) DeleteAgent(ctx context.Context, caller fleet.Caller, id fleet.AgentID) error {
	if err := caller.RequireOperator(); err != nil {
		return err
	}
	if err := d.agents.Delete(id); err != nil {
		return err
	}
	_ = d.db.DeleteRuntime(ctx, id, nil)
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	return nil
}

func (d *Daemon) SetPaused(ctx context.Context, caller fleet.Caller, agentID fleet.AgentID, routineID *fleet.RoutineID, action fleet.PauseAction) (fleet.RuntimeState, error) {
	if err := caller.Validate(); err != nil {
		return fleet.RuntimeState{}, err
	}
	if routineID != nil {
		if err := caller.AuthorizeAgentScope(agentID); err != nil {
			return fleet.RuntimeState{}, err
		}
		if _, err := d.agents.GetRoutine(agentID, *routineID); err != nil {
			return fleet.RuntimeState{}, err
		}
	} else {
		if err := caller.RequireScheduleManagement(); err != nil {
			return fleet.RuntimeState{}, err
		}
		if auth, ok := caller.AgentAuth(); ok && auth.AgentID != agentID {
			if err := caller.RequireDispatch(); err != nil {
				return fleet.RuntimeState{}, err
			}
		}
		if _, err := d.agents.Get(agentID); err != nil {
			return fleet.RuntimeState{}, err
		}
	}

	// Only an operator may clear a tripped circuit breaker.
	if caller.IsAgent() && action == fleet.ActionUnpause {
		current, err := d.db.GetRuntime(ctx, agentID, routineID)
		if err != nil {
			return fleet.RuntimeState{}, err
		}
		if current.ScheduleState.IsCircuitTripped() {
			target := fmt.Sprintf("agent '%s'", agentID)
			if routineID != nil {
				target = fmt.Sprintf("routine '%s:%s'", agentID, *routineID)
			}
			return fleet.RuntimeState{}, fleet.Forbidden("only an operator may unpause circuit-tripped " + target)
		}
	}

	state, err := d.db.SetPaused(ctx, agentID, routineID, action)
	if err != nil {
		return fleet.RuntimeState{}, err
	}
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	return state, nil
}

// calibrationSessions is how many recent runs a suggestion comes from. Showing one and applying one
// have to agree on it.
const calibrationSessions = 25

func (d *Daemon) CalibrateAgent(ctx context.Context, caller fleet.Caller, id fleet.AgentID, mode CalibrationMode) (fleet.CalibrationSuggestion, error) {
	if err := caller.RequireOperator(); err != nil {
		return fleet.CalibrationSuggestion{}, err
	}
	agent, err := d.agents.Get(id)
	if err != nil {
		return fleet.CalibrationSuggestion{}, err
	}
	sessions, err := d.db.ListSessions(ctx, &id, calibrationSessions)
	if err != nil {
		return fleet.CalibrationSuggestion{}, err
	}
	suggestion, err := fleet.SuggestGuardrails(id, sessions, agent.Meta.Guardrails.AskParkGraceSecs)
	if err != nil {
		return fleet.CalibrationSuggestion{}, err
	}
	if mode == CalibrationApply {
		if _, err := d.agents.SaveGuardrails(id, suggestion.Suggested); err != nil {
			return fleet.CalibrationSuggestion{}, err
		}
		d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	}
	return suggestion, nil
}

// FindTelegramOps returns the agent bound to ChannelTelegramDefault (if any).
func (d *Daemon) FindTelegramOps(caller fleet.Caller) (*fleet.AgentDef, error) {
	if err := caller.Validate(); err != nil {
		return nil, err
	}
	return d.findTelegramOpsInternal()
}

func (d *Daemon) findTelegramOpsInternal() (*fleet.AgentDef, error) {
	all, err := d.agents.List()
	if err != nil {
		return nil, err
	}
	for i := range all {
		if all[i].Meta.Channel != nil && *all[i].Meta.Channel == fleet.ChannelTelegramDefault {
			a := all[i]
			return &a, nil
		}
	}
	return nil, nil
}

func (d *Daemon) CreateRoutine(caller fleet.Caller, agentID fleet.AgentID, in CreateRoutineInput) (fleet.RoutineDef, error) {
	if err := caller.AuthorizeAgentScope(agentID); err != nil {
		return fleet.RoutineDef{}, err
	}
	parent, err := d.agents.Get(agentID)
	if err != nil {
		return fleet.RoutineDef{}, err
	}
	draft := fleet.BuildTemplateRoutine(in.Name, in.Template, in.Schedule, in.Description, d.agents.RoutinesDirFor(agentID))
	if in.Instructions != nil {
		draft.Instructions = *in.Instructions
	}
	if err := fleet.ValidateRoutineMutation(caller, parent.Meta, draft, nil); err != nil {
		return fleet.RoutineDef{}, err
	}
	created, err := d.agents.CreateRoutine(agentID, draft)
	if err != nil {
		return fleet.RoutineDef{}, err
	}
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	return created, nil
}

func (d *Daemon) GetRoutineSource(caller fleet.Caller, agentID fleet.AgentID, routineID fleet.RoutineID) (path, content string, err error) {
	if err := caller.AuthorizeAgentScope(agentID); err != nil {
		return "", "", err
	}
	_, content, err = d.agents.ReadRoutineSource(agentID, routineID)
	if err != nil {
		return "", "", err
	}
	return d.agents.RoutinePathFor(agentID, routineID), content, nil
}

func (d *Daemon) UpdateRoutineSource(caller fleet.Caller, agentID fleet.AgentID, routineID fleet.RoutineID, content string, expected *fleet.Revision) (fleet.RoutineDef, error) {
	if err := caller.AuthorizeAgentScope(agentID); err != nil {
		return fleet.RoutineDef{}, err
	}
	parent, err := d.agents.Get(agentID)
	if err != nil {
		return fleet.RoutineDef{}, err
	}
	existing := parent.Routine(routineID)
	path := d.agents.RoutinePathFor(agentID, routineID)
	parsed, err := fleet.ParseRoutineMarkdown(content, path)
	if err != nil {
		return fleet.RoutineDef{}, err
	}
	if parsed.Meta.Name != routineID {
		return fleet.RoutineDef{}, fleet.InvalidInput(fmt.Sprintf("frontmatter name '%s' must match routine '%s'", parsed.Meta.Name, routineID))
	}
	if err := fleet.ValidateRoutineMutation(caller, parent.Meta, parsed, existing); err != nil {
		return fleet.RoutineDef{}, err
	}
	updated, err := d.agents.SaveRoutineSource(agentID, routineID, content, expected)
	if err != nil {
		return fleet.RoutineDef{}, err
	}
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	return updated, nil
}

func (d *Daemon) DeleteRoutine(ctx context.Context, caller fleet.Caller, agentID fleet.AgentID, routineID fleet.RoutineID) error {
	if err := caller.AuthorizeAgentScope(agentID); err != nil {
		return err
	}
	if err := d.agents.DeleteRoutine(agentID, routineID); err != nil {
		return err
	}
	_ = d.db.DeleteRuntime(ctx, agentID, &routineID)
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	return nil
}
