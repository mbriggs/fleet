package daemon

import (
	"testing"

	"github.com/mbriggs/fleet/internal/fleet"
)

// Another agent may dispatch too, and the watchdog must keep watching the real Ops.
func TestOpsIsTheOneNamedOps(t *testing.T) {
	t.Parallel()
	may := func(name fleet.AgentID) fleet.AgentDef {
		return fleet.AgentDef{Meta: fleet.AgentMeta{Name: name, Capabilities: []fleet.AgentCapability{fleet.CapDispatchAgents}}}
	}
	if got := opsAmong([]fleet.AgentDef{may("a-helper"), may("ops"), may("z")}); got == nil || got.Meta.Name != "ops" {
		t.Fatalf("got %+v", got)
	}
	if got := opsAmong([]fleet.AgentDef{{Meta: fleet.AgentMeta{Name: "ops"}}, may("chief")}); got == nil || got.Meta.Name != "chief" {
		t.Fatalf("got %+v", got)
	}
}
