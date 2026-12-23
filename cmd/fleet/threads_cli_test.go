package main

import (
	"testing"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
)

func TestE2ECLIThreadLifecycle(t *testing.T) {
	h := startLiveTestHarness(t)
	ctx := t.Context()

	runCLI := func(args ...string) {
		t.Helper()
		code, err := executeArgs(args, h.paths)
		if err != nil || code != 0 {
			t.Fatalf("fleet %v failed: code=%d err=%v", args, code, err)
		}
	}

	runCLI("agent", "init", "worker", "--template", "workspace", "--harness", "script", "--description", "Worker")
	wid, _ := fleet.ParseAgentID("worker")
	md := "---\nname: worker\ndescription: Worker\nharness: script\nworkspace: readonly\ndelivery: report\n---\necho \"FLEET_SUMMARY=handled\"\n"
	if _, err := h.daemon.UpdateAgentSource(fleet.OperatorCaller(), wid, md, nil); err != nil {
		t.Fatalf("UpdateAgentSource: %v", err)
	}

	// Start a keyed thread via CLI and inspect it via API + CLI.
	runCLI("thread", "start", "worker", "Investigate slow query", "--key", "slow-query", "--title", "Slow query")
	var detail api.ThreadDetailDTO
	if err := h.adminClient.Get(ctx, "/api/threads/worker:slow-query", &detail); err != nil {
		t.Fatalf("GET /api/threads/worker:slow-query: %v", err)
	}
	if len(detail.Sessions) == 0 {
		t.Fatalf("expected opening session on thread")
	}
	if _, err := h.daemon.WaitForSession(ctx, detail.Sessions[0].ID); err != nil {
		t.Fatal(err)
	}

	runCLI("thread", "list", "--agent", "worker")
	runCLI("thread", "show", "worker:slow-query")
	runCLI("thread", "show", "worker:slow-query", "--json")

	// Reply and verify via CLI.
	runCLI("thread", "reply", "worker:slow-query", "Add index on created_at")
	if err := h.adminClient.Get(ctx, "/api/threads/worker:slow-query", &detail); err != nil {
		t.Fatalf("GET after reply: %v", err)
	}
	for _, s := range detail.Sessions {
		if _, err := h.daemon.WaitForSession(ctx, s.ID); err != nil {
			t.Fatal(err)
		}
	}

	runCLI("thread", "verify", "worker:slow-query", "Confirmed latency drop")
	var open []fleet.ThreadSummary
	if err := h.adminClient.Get(ctx, "/api/threads?agent=worker", &open); err != nil || len(open) != 0 {
		t.Fatalf("expected 0 open threads after verify, got %d err=%v", len(open), err)
	}
	var all []fleet.ThreadSummary
	if err := h.adminClient.Get(ctx, "/api/threads?agent=worker&all=true", &all); err != nil || len(all) != 1 || all[0].Disposition != fleet.ThreadVerified {
		t.Fatalf("expected 1 verified thread in all list, got %+v err=%v", all, err)
	}
}
