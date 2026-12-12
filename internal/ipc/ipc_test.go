package ipc

import (
	"testing"

	"github.com/mbriggs/fleet/internal/fleet"
)

func TestIsAgentEnvAndFromEnvRouting(t *testing.T) {
	t.Setenv("FLEET_RUN_TOKEN", "")
	t.Setenv("FLEET_RUN_ID", "")
	t.Setenv("FLEET_AGENT_ID", "")
	t.Setenv("FLEET_AGENT_SOCKET", "/tmp/custom-agent.sock")

	paths := fleet.PathsFromRoot("/tmp/fleet-test", 7420)
	if IsAgentEnv() {
		t.Fatal("expected IsAgentEnv=false when only FLEET_AGENT_SOCKET is set")
	}
	if c := FromEnv(paths); c.SocketPath() != paths.AdminSocket {
		t.Fatalf("expected admin socket %s, got %s", paths.AdminSocket, c.SocketPath())
	}

	t.Setenv("FLEET_RUN_ID", "run-123")
	if !IsAgentEnv() {
		t.Fatal("expected IsAgentEnv=true when FLEET_RUN_ID is set")
	}
	if c := FromEnv(paths); c.SocketPath() != paths.AgentSocket {
		t.Fatalf("expected agent socket %s, got %s", paths.AgentSocket, c.SocketPath())
	}
}
