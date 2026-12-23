package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/store"
)

// An upgrade edits a patrol the operator may have rewritten, so their words have to survive it, and a routine they
// delete has to stay deleted.
func TestUpgradeAddsDailySummaryOnce(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	paths := fleet.Paths{Home: home, AgentsDir: filepath.Join(home, "agents")}
	agents := store.NewAgentStore(paths.AgentsDir)
	if _, err := agents.Create(fleet.BuildTemplateAgent("ops", fleet.TemplateOps, fleet.HarnessClaude, nil, nil, paths.AgentsDir)); err != nil {
		t.Fatal(err)
	}
	const mine = "---\nname: patrol\ndescription: Mine\nschedule: 5 */3 * * *\n---\n\nMy own words.\n"
	path := agents.RoutinePathFor("ops", fleet.RoutinePatrol)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(mine), 0o600); err != nil {
		t.Fatal(err)
	}
	if added, err := addDailySummaryOnce(paths); err != nil || len(added) != 2 {
		t.Fatalf("added %q, %v, want the routine and the patrol", added, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || !strings.HasPrefix(string(raw), strings.TrimSpace(mine)) || !strings.Contains(string(raw), "fleet summary update --stdin") {
		t.Fatalf("got %q, %v", raw, err)
	}
	if err := agents.DeleteRoutine("ops", fleet.RoutineSummary); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(mine), 0o600); err != nil {
		t.Fatal(err)
	}
	if added, err := addDailySummaryOnce(paths); err != nil || len(added) != 0 {
		t.Fatalf("added %q again, %v", added, err)
	}
	if ops, err := agents.Get("ops"); err != nil || len(ops.Routines) != 1 {
		t.Fatalf("got %d routines, %v, want only the patrol", len(ops.Routines), err)
	}
}
