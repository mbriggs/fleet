package fleet

import (
	"fmt"
	"slices"
	"time"
)

// SessionAuth binds an authenticated agent session token to its agent and granted capabilities.
type SessionAuth struct {
	ReviewOnly   bool              `json:"review_only,omitempty"`
	SessionID    SessionID         `json:"session_id"`
	AgentID      AgentID           `json:"agent_id"`
	Capabilities []AgentCapability `json:"capabilities"`
	MemoryAccess MemoryAccess      `json:"memory_access,omitempty"`
}

// MemoryWriteOp distinguishes append-only writes from full-file replacement/curation.
type MemoryWriteOp uint8

const (
	MemoryWriteAppend MemoryWriteOp = iota
	MemoryWriteReplace
)

func (a SessionAuth) Has(cap AgentCapability) bool {
	return slices.Contains(a.Capabilities, cap)
}

type callerKind uint8

const (
	callerInvalid callerKind = iota
	callerOperator
	callerAgent
)

// Caller identifies who is invoking a daemon operation.
// The zero value is intentionally invalid and rejected by every authorization check.
type Caller struct {
	kind  callerKind
	agent SessionAuth
}

func OperatorCaller() Caller {
	return Caller{kind: callerOperator}
}

func AgentCaller(auth SessionAuth) Caller {
	return Caller{kind: callerAgent, agent: auth}
}

func (c Caller) IsOperator() bool { return c.kind == callerOperator }
func (c Caller) IsAgent() bool    { return c.kind == callerAgent }

func (c Caller) AgentAuth() (SessionAuth, bool) {
	if c.kind != callerAgent {
		return SessionAuth{}, false
	}
	return c.agent, true
}

// Validate rejects an uninitialized zero-value Caller so missing auth middleware fails closed.
func (c Caller) Validate() error {
	switch c.kind {
	case callerOperator:
		return nil
	case callerAgent:
		if c.agent.SessionID == "" || c.agent.AgentID == "" {
			return Unauthorized("incomplete agent caller identity")
		}
		return nil
	default:
		return Unauthorized("missing caller identity")
	}
}

func (c Caller) RequireOperator() error {
	if err := c.Validate(); err != nil {
		return err
	}
	if c.kind == callerOperator {
		return nil
	}
	return Forbidden(fmt.Sprintf(
		"agent '%s' session %s is not authorized for operator actions",
		c.agent.AgentID, c.agent.SessionID.Short(),
	))
}

func (c Caller) RequireDispatch() error {
	return c.requireCapability(CapDispatchAgents, "dispatch_agents")
}

func (c Caller) RequireScheduleManagement() error {
	return c.requireCapability(CapManageSchedules, "manage_schedules")
}

// AuthorizeAgentScope permits Operator, the target agent itself, or an agent with DispatchAgents.
func (c Caller) AuthorizeAgentScope(target AgentID) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if c.kind == callerOperator {
		return nil
	}
	if c.agent.AgentID == target || c.agent.Has(CapDispatchAgents) {
		return nil
	}
	return Forbidden(fmt.Sprintf("agent '%s' is not authorized to manage agent '%s'", c.agent.AgentID, target))
}

// AuthorizeMemoryWrite enforces append memory write scoping at timestamp `now`.
func (c Caller) AuthorizeMemoryWrite(path RelMemoryPath, now time.Time) error {
	return c.AuthorizeMemoryOp(path, MemoryWriteAppend, now)
}

// AuthorizeMemoryOp enforces memory access policy and path scoping for append or replace writes.
func (c Caller) AuthorizeMemoryOp(path RelMemoryPath, op MemoryWriteOp, now time.Time) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if c.kind == callerOperator {
		return nil
	}
	access := c.agent.MemoryAccess.Effective()
	if access == MemoryReadOnly {
		return Forbidden(fmt.Sprintf("agent '%s' session has read-only memory access", c.agent.AgentID))
	}
	if access == MemoryAppendOnly && op == MemoryWriteReplace {
		return Forbidden(fmt.Sprintf("agent '%s' session has append-only memory access", c.agent.AgentID))
	}
	if owner, ok := AgentMemoryOwner(path); ok {
		if owner == c.agent.AgentID {
			return nil
		}
		if c.agent.Has(CapWriteSharedMemory) && c.agent.Has(CapDispatchAgents) {
			return nil
		}
		return Forbidden(fmt.Sprintf("agent '%s' cannot write memory path '%s'", c.agent.AgentID, path))
	}
	todayPath, err := DailyMemoryPath(now.UTC().Format("2006-01-02"))
	isToday := err == nil && path == todayPath
	isShared := path == LongTermMemoryPath() || isToday
	if isShared && c.agent.Has(CapWriteSharedMemory) {
		return nil
	}
	return Forbidden(fmt.Sprintf("agent '%s' cannot write memory path '%s'", c.agent.AgentID, path))
}

func (c Caller) requireCapability(cap AgentCapability, label string) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if c.kind == callerOperator || c.agent.Has(cap) {
		return nil
	}
	return Forbidden(fmt.Sprintf("agent '%s' lacks the '%s' capability", c.agent.AgentID, label))
}
