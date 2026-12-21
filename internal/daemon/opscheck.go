package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/store"
)

const (
	// A gap this long between checks means the computer slept.
	opsCheckSleepGap = 5 * time.Minute
	// Time for a review to run after waking or after a thread goes idle.
	opsCheckSettle = 30 * time.Minute
	// How late a scheduled Ops run may be.
	opsRoutineGrace = time.Hour
	maxListedChecks = 5
	// Runs in a row that never contact Fleet before doctor reports it.
	unreachedRuns = 2

	routineCheckPrefix = "routine:"
	threadCheckPrefix  = "thread:"
	emptyReviewsCheck  = "empty-reviews"
)

// opsCheckClock keeps sleep and pauses from looking like Ops falling behind.
// Only the scheduler goroutine uses it.
type opsCheckClock struct {
	last        time.Time
	awakeSince  time.Time
	activeSince map[fleet.RoutineID]time.Time
}

func (c *opsCheckClock) tick(now time.Time) {
	if c.last.IsZero() || now.Sub(c.last) > opsCheckSleepGap {
		c.awakeSince = now
		c.activeSince = map[fleet.RoutineID]time.Time{}
	}
	c.last = now
}

type opsProblem struct {
	key string
	// detail is for the operator and may quote thread titles.
	detail string
	// brief is for Ops. Titles are untrusted, so it carries only identifiers.
	brief string
	// broken means Ops itself may not be able to act on the message.
	broken bool
}

// EvaluateOpsChecksAt finds work that Ops is not getting to, tells Ops, and
// alerts the operator about anything still true after the deadline. A check
// clears when its condition does, whatever Ops reports.
func (d *Daemon) EvaluateOpsChecksAt(ctx context.Context, now time.Time) error {
	// Wall time: the monotonic clock stops while the computer sleeps.
	now = now.UTC().Round(0)
	d.opsClock.tick(now)
	cfg := d.Config()
	ops, scheduled, err := d.activeWatchdogTarget(ctx, cfg)
	if err != nil {
		return err
	}
	open, err := d.db.OpsChecks(ctx)
	if err != nil {
		return err
	}
	if ops == nil {
		// Pausing Ops or turning off the watchdog is deliberate.
		d.opsClock.activeSince = map[fleet.RoutineID]time.Time{}
		for _, c := range open {
			if err := d.db.DeleteOpsCheck(ctx, c.Key); err != nil {
				return err
			}
		}
		return nil
	}
	if hasReview(scheduled) {
		// A failure here must not hold up the checks.
		if err := d.returnParkedWork(ctx, cfg.Watchdog, now); err != nil {
			slog.Warn("could not return parked work to review", "error", err)
		}
	}
	view, err := d.viewOps(ctx, *ops, scheduled, cfg.Watchdog, now)
	if err != nil {
		return err
	}
	problems := view.problems
	checks, err := d.syncOpsChecks(ctx, ops.Meta.Name, open, view, now)
	if err != nil {
		return err
	}
	// Alert first: a failure to reach Ops must not hold up the operator.
	return errors.Join(
		d.escalateOpsChecks(ctx, ops.Meta.Name, checks, problems, cfg.Watchdog, now),
		d.tellOps(ctx, *ops, checks, problems, now),
	)
}

// opsView is one look at the state behind the checks.
type opsView struct {
	problems []opsProblem
	waiting  []fleet.WaitingThread
	// lastGood has an entry for each routine that is allowed to run.
	lastGood map[fleet.RoutineID]time.Time
	// reviewing is whether scheduled reviews may run; lastDecided is the last one
	// to record a decision.
	reviewing   bool
	lastDecided time.Time
}

func (d *Daemon) viewOps(ctx context.Context, ops fleet.AgentDef, scheduled []fleet.RoutineDef, cfg fleet.WatchdogConfig, now time.Time) (opsView, error) {
	view := opsView{lastGood: map[fleet.RoutineID]time.Time{}}
	var review *fleet.RoutineDef
	for i, r := range scheduled {
		if r.Meta.ReviewOnly {
			review = &scheduled[i]
		}
		if err := d.viewRoutine(ctx, &view, ops.Meta.Name, r, now); err != nil {
			return view, err
		}
	}
	if review == nil {
		return view, nil
	}
	var err error
	if view.waiting, err = d.db.WaitingThreads(ctx); err != nil {
		return view, err
	}
	runs, err := d.db.RecentRoutineRuns(ctx, ops.Meta.Name, review.Meta.Name, 50)
	if err != nil {
		return view, err
	}
	_, view.reviewing = view.lastGood[review.Meta.Name]
	for _, r := range runs {
		if r.Decided {
			view.lastDecided = r.Finished.Time
			break
		}
	}
	if p := emptyReviews(ops.Meta.Name, review.Meta.Name, runs, view.waiting, cfg.EmptyReviews); p != nil {
		view.problems = append(view.problems, *p)
	}
	view.problems = append(view.problems, d.lateThreads(view.waiting, cfg, now)...)
	return view, nil
}

// viewRoutine tracks each routine separately, so one cannot hide another. A
// tripped circuit is left to the watchdog, which alerts the operator at once.
func (d *Daemon) viewRoutine(ctx context.Context, view *opsView, agent fleet.AgentID, r fleet.RoutineDef, now time.Time) error {
	id := r.Meta.Name
	rt, err := d.db.GetRuntime(ctx, agent, &id)
	if err != nil {
		return err
	}
	if !rt.ScheduleState.AllowsScheduledRun() {
		delete(d.opsClock.activeSince, id)
		return nil
	}
	since, seen := d.opsClock.activeSince[id]
	if !seen {
		since = now
		d.opsClock.activeSince[id] = now
	}
	runs, err := d.db.RecentRoutineRuns(ctx, agent, id, 50)
	if err != nil {
		return err
	}
	good, failed := lastRoutineResults(runs)
	view.lastGood[id] = good
	due, err := fleet.NextCronAfter(*r.Meta.Schedule, latest(good, since))
	if err != nil {
		return err
	}
	what := ""
	switch {
	case !failed.IsZero() && now.Sub(latest(failed, since)) >= opsRoutineGrace:
		what = "keeps failing and hasn’t had a good run since"
	case due != nil && now.Sub(*due) >= opsRoutineGrace:
		what = "has missed its schedule for over an hour"
	default:
		return nil
	}
	text := fmt.Sprintf("%s:%s %s", agent, id, what)
	view.problems = append(view.problems, opsProblem{key: routineCheckPrefix + string(id), detail: text, brief: text, broken: true})
	return nil
}

type checkState int

const (
	checkUnclear checkState = iota // lateness restarted after a wake; keep it open
	checkCleared
	checkMoot // paused, tripped or removed; nothing recovered
)

// stateOf judges a check that is no longer detected. Detection waits for the
// clock to settle after a wake, so its absence alone proves nothing.
func (v opsView) stateOf(c fleet.OpsCheck) checkState {
	if id, ok := strings.CutPrefix(c.Key, routineCheckPrefix); ok {
		good, active := v.lastGood[fleet.RoutineID(id)]
		switch {
		case !active:
			return checkMoot
		case good.After(c.OpenedAt.Time):
			return checkCleared
		}
		return checkUnclear
	}
	// Ops can clear the waiting threads by hand while reviews stay broken, so
	// only a review that decides something closes this.
	if c.Key == emptyReviewsCheck {
		switch {
		case !v.reviewing:
			return checkMoot
		case v.lastDecided.After(c.OpenedAt.Time):
			return checkCleared
		}
		return checkUnclear
	}
	if id, ok := strings.CutPrefix(c.Key, threadCheckPrefix); ok {
		for _, w := range v.waiting {
			if string(w.ID) == id && !w.Since.Time.After(c.OpenedAt.Time) {
				return checkUnclear
			}
		}
	}
	return checkCleared
}

// lastRoutineResults returns the last good run and the first failure after it.
// A skipped review counts as good: it ran and found nothing to review.
func lastRoutineResults(runs []fleet.RoutineRun) (good, failed time.Time) {
	for _, r := range runs {
		if r.Status == fleet.StatusCompleted || r.Status == fleet.StatusSkipped {
			return r.Finished.Time, failed
		}
		if r.Status == fleet.StatusFailed || r.Status == fleet.StatusTimedOut {
			failed = r.Finished.Time
		}
	}
	return good, failed
}

// emptyReviews finds consecutive reviews that decided nothing about a thread
// that was waiting before the first of them started. A thread that changes
// mid-review is reviewed next time, so one empty run is not a problem.
func emptyReviews(agent fleet.AgentID, routine fleet.RoutineID, runs []fleet.RoutineRun, waiting []fleet.WaitingThread, limit uint32) *opsProblem {
	if limit == 0 {
		return nil
	}
	var empty uint32
	for _, r := range runs {
		if r.Status != fleet.StatusCompleted && r.Status != fleet.StatusFailed && r.Status != fleet.StatusTimedOut {
			continue
		}
		if r.Decided || !waitingBefore(waiting, r.CreatedAt.Time) {
			return nil
		}
		if empty++; empty == limit {
			text := fmt.Sprintf("the last %d %s:%s runs decided nothing while threads were waiting", limit, agent, routine)
			return &opsProblem{key: emptyReviewsCheck, detail: text, brief: text, broken: true}
		}
	}
	return nil
}

func waitingBefore(waiting []fleet.WaitingThread, at time.Time) bool {
	for _, w := range waiting {
		if w.Since.Time.Before(at) && (w.IdleSince == nil || w.IdleSince.Time.Before(at)) {
			return true
		}
	}
	return false
}

func (d *Daemon) lateThreads(waiting []fleet.WaitingThread, cfg fleet.WatchdogConfig, now time.Time) []opsProblem {
	if cfg.ThreadWaitSecs == 0 || now.Sub(d.opsClock.awakeSince) < opsCheckSettle {
		return nil
	}
	var out []opsProblem
	for _, w := range waiting {
		if now.Sub(w.Since.Time) < fleet.SafeSecondsDuration(cfg.ThreadWaitSecs) ||
			(w.IdleSince != nil && now.Sub(w.IdleSince.Time) < opsCheckSettle) {
			continue
		}
		out = append(out, opsProblem{
			key:    threadCheckPrefix + string(w.ID),
			detail: fmt.Sprintf("“%s” is still waiting for a review", w.Title),
			brief:  fmt.Sprintf("thread %s has waited since %s for a review", w.ID, w.Since.Time.Format(time.RFC3339)),
		})
	}
	return out
}

// syncOpsChecks opens new checks, closes cleared ones, and tells the operator
// when something they were alerted about has cleared.
func (d *Daemon) syncOpsChecks(ctx context.Context, ops fleet.AgentID, open []fleet.OpsCheck, view opsView, now time.Time) (map[string]fleet.OpsCheck, error) {
	current := map[string]fleet.OpsCheck{}
	for _, p := range view.problems {
		current[p.key] = fleet.OpsCheck{Key: p.key, Detail: p.detail, OpenedAt: fleet.NewTimestamp(now)}
	}
	var cleared []string
	for _, c := range open {
		if fresh, still := current[c.Key]; still {
			c.Detail = fresh.Detail
			current[c.Key] = c
			continue
		}
		state := view.stateOf(c)
		if state == checkUnclear {
			continue
		}
		if err := d.db.DeleteOpsCheck(ctx, c.Key); err != nil {
			return nil, err
		}
		if state == checkCleared && c.OperatorToldAt != nil {
			cleared = append(cleared, c.Detail)
		}
	}
	for _, c := range current {
		if err := d.db.SaveOpsCheck(ctx, c); err != nil {
			return nil, err
		}
	}
	if len(cleared) == 0 {
		return current, nil
	}
	_, err := d.sendNotificationInternal(ctx, nil, &ops, fleet.NotifySourceWatchdog, "This has cleared, nothing to do:\n"+checkLines(cleared))
	return current, err
}

func (d *Daemon) escalateOpsChecks(ctx context.Context, ops fleet.AgentID, checks map[string]fleet.OpsCheck, problems []opsProblem, cfg fleet.WatchdogConfig, now time.Time) error {
	var due []fleet.OpsCheck
	var lines []string
	unreached := false
	for _, p := range problems {
		c := checks[p.key]
		deadline := cfg.OpsDeadlineSecs
		if p.broken {
			deadline = cfg.OpsBrokenDeadlineSecs
		}
		start := latest(c.OpenedAt.Time, d.opsClock.awakeSince)
		if c.OperatorToldAt != nil || now.Sub(start) < fleet.SafeSecondsDuration(deadline) {
			continue
		}
		unreached = unreached || c.OpsToldAt == nil
		due = append(due, c)
		lines = append(lines, p.detail)
	}
	if len(due) == 0 {
		return nil
	}
	intro := fmt.Sprintf("%s hasn’t fixed this, so it needs you:", ops)
	if unreached {
		intro = fmt.Sprintf("I couldn’t get this to %s, so it needs you:", ops)
	}
	if _, err := d.sendNotificationInternal(ctx, nil, &ops, fleet.NotifySourceWatchdog, intro+"\n"+checkLines(lines)); err != nil {
		return err
	}
	told := fleet.NewTimestamp(now)
	for _, c := range due {
		c.OperatorToldAt = &told
		checks[c.Key] = c
		if err := d.db.SaveOpsCheck(ctx, c); err != nil {
			return err
		}
	}
	return nil
}

// tellOps sends one message covering every new problem. It goes to the inbox,
// which is never reviewed, so a check cannot create more review work.
func (d *Daemon) tellOps(ctx context.Context, ops fleet.AgentDef, checks map[string]fleet.OpsCheck, problems []opsProblem, now time.Time) error {
	var fresh []fleet.OpsCheck
	var lines []string
	for _, p := range problems {
		if c := checks[p.key]; c.OpsToldAt == nil && c.OperatorToldAt == nil {
			fresh = append(fresh, c)
			lines = append(lines, p.brief)
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	body := "Automatic check from Fleet, not the operator. These need your attention:\n" + checkLines(lines) +
		"\n\nFix what you can within your existing authority. For waiting threads use `fleet thread list --needs-review --json` and record a verdict with `fleet thread review`. " +
		"Each check clears only when its condition does. Fleet alerts the operator itself if that takes too long, so don’t notify them about these."
	if err := d.postToOpsInbox(ctx, ops, body); err != nil {
		slog.Warn("could not tell ops about failed checks", "error", err)
		return nil
	}
	told := fleet.NewTimestamp(now)
	for _, c := range fresh {
		c.OpsToldAt = &told
		if err := d.db.SaveOpsCheck(ctx, c); err != nil {
			return err
		}
	}
	return nil
}

func (d *Daemon) postToOpsInbox(ctx context.Context, ops fleet.AgentDef, body string) error {
	inbox, err := d.GetOrCreateAgentInboxThread(ctx, ops.Meta.Name)
	if err != nil {
		return err
	}
	post, _, err := d.postThreadTurn(ctx, fleet.AuthorSystem, "fleet", ops, inbox, body, nil, nil, 0)
	if err != nil && post.ID != 0 {
		// The post is already visible. Retrying would repeat it every minute,
		// and the deadline still covers a turn that never starts.
		slog.Warn("ops inbox turn did not start", "error", err)
		return nil
	}
	return err
}

func checkLines(lines []string) string {
	shown := lines[:min(len(lines), maxListedChecks)]
	text := "• " + strings.Join(shown, "\n• ")
	if extra := len(lines) - len(shown); extra > 0 {
		text += fmt.Sprintf("\n• and %d more", extra)
	}
	return text
}

func latest(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func hasReview(routines []fleet.RoutineDef) bool {
	return slices.ContainsFunc(routines, func(r fleet.RoutineDef) bool { return r.Meta.ReviewOnly })
}

// returnParkedWork posts a reminder on work that has sat too long. The post makes
// the thread reviewable again, so Ops hears first through its normal queue and the
// waiting-thread check alerts the operator if Ops does not act. The reminder also
// restarts the thread's clock, so it goes out once per period.
func (d *Daemon) returnParkedWork(ctx context.Context, cfg fleet.WatchdogConfig, now time.Time) error {
	parked, err := d.db.ParkedThreads(ctx)
	if err != nil {
		return err
	}
	posted := false
	var errs []error
	for _, p := range parked {
		body := parkedReminder(p, cfg, now)
		if body == "" {
			continue
		}
		_, _, err := d.db.AppendThreadPost(ctx, store.NewThreadPost{
			ThreadID: p.ID, ExpectedRevision: p.Revision,
			AuthorKind: fleet.AuthorSystem, AuthorID: "fleet", Kind: fleet.PostSystem, Body: body,
		})
		switch {
		case err == nil:
			posted = true
		case !fleet.IsKind(err, fleet.ErrConflict): // a conflict means it just moved
			errs = append(errs, err)
		}
	}
	if posted {
		d.emitThreadChanged()
	}
	return errors.Join(errs...)
}

// parkedReminder returns the reminder that is due, or nothing.
func parkedReminder(p fleet.ParkedThread, cfg fleet.WatchdogConfig, now time.Time) string {
	limit, what := cfg.ParkedSecs, ""
	switch {
	case p.Verdict == "dispatch":
		limit = cfg.FollowUpSecs
		what = fmt.Sprintf("The follow-up from Ops decision #%d got no answer", p.Decision)
	case p.Verdict == "watching":
		what = fmt.Sprintf("Ops has been watching this since decision #%d and nothing new has arrived. Check the revisit condition", p.Decision)
	case p.Disposition == fleet.ThreadDelivered:
		what = "This was delivered but never verified. Check whether it worked"
	}
	if what == "" || limit == 0 || now.Sub(p.Since.Time) < fleet.SafeSecondsDuration(limit) {
		return ""
	}
	return fmt.Sprintf("%s. Last activity was %s, so it is back in review.", what, p.Since.Time.In(time.Local).Format("January 2"))
}

// fleetAccessChecks uses real runs to show whether agents get through to Fleet
// from inside their sandbox. Routine runs are always asked to report back.
func (d *Daemon) fleetAccessChecks(ctx context.Context, agents []fleet.AgentDef) ([]DoctorCheck, error) {
	var checks []DoctorCheck
	seen := map[string]bool{}
	for _, a := range agents {
		for _, r := range a.Routines {
			snap := fleet.SnapshotFromRoutine(a, r)
			name := fmt.Sprintf("access:%s:%s", snap.Harness, snap.Permissions)
			if snap.Harness == fleet.HarnessScript || seen[name] {
				continue
			}
			seen[name] = true
			runs, err := d.db.FleetAccess(ctx, snap.Harness, snap.Permissions, unreachedRuns)
			if err != nil {
				return nil, err
			}
			ok, detail := fleetAccess(runs)
			checks = append(checks, DoctorCheck{Name: name, OK: ok, Detail: detail})
		}
	}
	return checks, nil
}

func fleetAccess(runs []bool) (bool, string) {
	switch {
	case len(runs) == 0:
		return true, "no routine runs to judge yet"
	case runs[0]:
		return true, "the latest routine run reached Fleet"
	case len(runs) < unreachedRuns || slices.Contains(runs, true):
		return true, "the latest routine run did not contact Fleet; watching for a repeat"
	}
	return false, fmt.Sprintf("the last %d routine runs never reached Fleet; the sandbox may be blocking agent.sock", unreachedRuns)
}
