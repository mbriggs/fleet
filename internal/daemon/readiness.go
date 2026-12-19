package daemon

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/store"
	"github.com/mbriggs/fleet/internal/workspace"
)

func laneReadiness(cfg fleet.Config, agent fleet.AgentID, repo string) error {
	req, ok := cfg.Readiness[string(agent)]
	if !ok {
		return nil
	}
	path := os.Getenv("PATH")
	if cfg.DaemonPath != nil && strings.TrimSpace(*cfg.DaemonPath) != "" {
		path = *cfg.DaemonPath
	}
	path = store.NormalizeDaemonSearchPath(path)
	for _, bin := range req.Binaries {
		if filepath.Base(bin) != bin || bin == "" || findInPath(bin, path) == "" {
			return fleet.WorkspaceErr(fmt.Sprintf("lane readiness: %s missing or not executable on daemon PATH", bin))
		}
	}
	if req.MinFreeGiB == 0 {
		return nil
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(repo, &stat); err != nil {
		return fleet.IOErr("check free disk space", err)
	}
	free := float64(stat.Bavail) * float64(stat.Bsize) / (1 << 30)
	if free < float64(req.MinFreeGiB) {
		return fleet.WorkspaceErr(fmt.Sprintf("lane readiness: %.1f GiB free, need %d GiB", free, req.MinFreeGiB))
	}
	return nil
}

func readinessChecks(cfg fleet.Config, agents []fleet.AgentDef) []DoctorCheck {
	checks := policyTargets(cfg, agents)
	for _, a := range agents {
		if a.Meta.Repo == nil {
			continue
		}
		repo, err := fleet.ExpandTilde(*a.Meta.Repo)
		if err != nil {
			continue
		}
		uses := workspace.UsesLane(repo, a.Meta.Workspace, a.Meta.Delivery)
		for _, routine := range a.Routines {
			snap := fleet.SnapshotFromRoutine(a, routine)
			uses = uses || workspace.UsesLane(repo, snap.WorkspacePolicy, snap.Delivery)
		}
		if !uses {
			continue
		}
		err = workspace.CheckLaneScript(repo)
		if err == nil {
			err = laneReadiness(cfg, a.Meta.Name, repo)
		}
		detail := "worktree executable and configured prerequisites available"
		if err != nil {
			detail = err.Error()
		}
		checks = append(checks, DoctorCheck{Name: "lane:" + string(a.Meta.Name), OK: err == nil, Detail: detail})
	}
	return checks
}

func needsFailurePatrol(s fleet.SessionRecord) bool {
	return s.Trigger == fleet.TriggerSchedule && (s.Status.IsFailure() || s.Outcome == fleet.OutcomeFailed || s.Outcome == fleet.OutcomeBlocked)
}

// Use the existing scheduler, including its pause and circuit checks. Never
// copy untrusted output into a privileged coordinator's instructions.
func (d *Daemon) queueFailurePatrol(ctx context.Context, source fleet.AgentID) error {
	if !d.Config().PatrolOnFailure {
		return nil
	}
	ops, err := d.findOpsAgent()
	if err != nil || ops == nil || ops.Meta.Name == source {
		return err
	}
	patrol := ops.Routine("patrol")
	if patrol == nil || patrol.Meta.Schedule == nil {
		return nil
	}
	now := time.Now()
	added, err := d.db.QueuePatrol(ctx, ops.Meta.Name, patrol.Meta.Name, fleet.NewTimestamp(now.Add(time.Minute)), fleet.NewTimestamp(now.Add(-15*time.Minute)))
	if added {
		d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeAgents})
	}
	return err
}

func policyTargets(cfg fleet.Config, agents []fleet.AgentDef) []DoctorCheck {
	known := map[string]bool{}
	for _, a := range agents {
		id := string(a.Meta.Name)
		known[id] = true
		for _, r := range a.Routines {
			known[id+":"+string(r.Meta.Name)] = true
		}
	}
	var checks []DoctorCheck
	missing := func(name, target string) {
		if !known[target] {
			checks = append(checks, DoctorCheck{Name: name, Detail: "unknown policy target " + target})
		}
	}
	for _, agent := range slices.Sorted(maps.Keys(cfg.Readiness)) {
		missing("readiness."+agent, agent)
	}
	for _, key := range slices.Sorted(maps.Keys(cfg.QuestionTTLMinutes)) {
		missing("question_ttl_minutes."+key, key)
	}
	for _, key := range slices.Sorted(maps.Keys(cfg.CoverageMaxAgeMinutes)) {
		agent, _, _ := strings.Cut(key, ":")
		missing("coverage_max_age_minutes."+key, agent)
	}
	return checks
}
