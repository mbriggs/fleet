package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
)

func migrateOpsClosing(ctx context.Context, tx *sql.Tx) error {
	if _, err := addColumnIfMissing(ctx, tx, "threads", "reopened_at", "TEXT"); err != nil {
		return err
	}
	if _, err := addColumnIfMissing(ctx, tx, "sessions", "resumed_by_hand", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
 CREATE TABLE IF NOT EXISTS ops_policy (
 id INTEGER PRIMARY KEY CHECK (id=1), level TEXT NOT NULL, revision INTEGER NOT NULL,
 changed_at TEXT NOT NULL, stopped_by INTEGER NOT NULL DEFAULT 0);
 INSERT OR IGNORE INTO ops_policy(id,level,revision,changed_at) VALUES(1,'off',1,strftime('%Y-%m-%dT%H:%M:%fZ','now'));
 CREATE TABLE IF NOT EXISTS ops_human_only (
 agent_id TEXT NOT NULL, thread_id TEXT NOT NULL, created_at TEXT NOT NULL, PRIMARY KEY(agent_id,thread_id));
 CREATE TABLE IF NOT EXISTS ops_closures (
 decision INTEGER PRIMARY KEY REFERENCES ops_actions(id), closed_at TEXT NOT NULL, post_id INTEGER NOT NULL,
 was TEXT NOT NULL, work_report INTEGER, work_healthy_at TEXT, closing_report INTEGER NOT NULL);
 CREATE INDEX IF NOT EXISTS ops_closures_day ON ops_closures(closed_at);
 UPDATE threads SET reopened_at=(
   SELECT min(p.created_at) FROM thread_posts p WHERE p.thread_id=threads.id AND p.author_kind='operator' AND p.disposition='open'
   AND (SELECT c.disposition FROM thread_posts c WHERE c.thread_id=p.thread_id AND c.id<p.id AND c.disposition IS NOT NULL ORDER BY c.id DESC LIMIT 1) IN ('verified','dismissed'));
 `)
	return sqlErr(err)
}

// migrateNamedClosures records which day's summary first named each closure to the operator. It's empty until one has.
func migrateNamedClosures(ctx context.Context, tx *sql.Tx) error {
	_, err := addColumnIfMissing(ctx, tx, "ops_closures", "named_in", "TEXT NOT NULL DEFAULT ''")
	return err
}

// OpsPolicy reads what Ops may close, and how much of the day's limit it has used since midnight.
func (d *Database) OpsPolicy(ctx context.Context, midnight fleet.Timestamp) (fleet.OpsPolicy, error) {
	p := fleet.OpsPolicy{DailyLimit: fleet.OpsDailyLimit, HumanOnly: []fleet.OpsHumanOnly{}}
	var changed string
	err := d.db.QueryRowContext(ctx, `SELECT level,revision,changed_at,stopped_by,(SELECT count(*) FROM ops_closures WHERE closed_at>=?) FROM ops_policy`, midnight).
		Scan(&p.Level, &p.Revision, &changed, &p.StoppedBy, &p.ClosedToday)
	if err != nil {
		return p, sqlErr(err)
	}
	if p.ChangedAt, err = fleet.ParseTimestamp(changed); err != nil {
		return p, err
	}
	rows, err := d.db.QueryContext(ctx, `SELECT h.agent_id,h.thread_id,coalesce(t.title,'') FROM ops_human_only h LEFT JOIN threads t ON t.id=h.thread_id ORDER BY h.created_at`)
	if err != nil {
		return p, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var h fleet.OpsHumanOnly
		if err := rows.Scan(&h.Agent, &h.Thread, &h.Title); err != nil {
			return p, sqlErr(err)
		}
		p.HumanOnly = append(p.HumanOnly, h)
	}
	return p, sqlErr(rows.Err())
}

// SetOpsLevel conflicts if closing was turned off, or changed in any other way, since the revision was read.
func (d *Database) SetOpsLevel(ctx context.Context, level fleet.OpsLevel, revision int64) error {
	res, err := d.db.ExecContext(ctx, `UPDATE ops_policy SET level=?,revision=revision+1,changed_at=?,stopped_by=0 WHERE revision=?`, level, fleet.Now(), revision)
	if err != nil {
		return sqlErr(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fleet.Conflict("what Ops may close has changed since you looked")
	}
	return nil
}

// KeepForHuman leaves an agent's threads, or a single one, for you to close.
func (d *Database) KeepForHuman(ctx context.Context, h fleet.OpsHumanOnly) error {
	_, err := d.db.ExecContext(ctx, `INSERT OR IGNORE INTO ops_human_only(agent_id,thread_id,created_at) VALUES(?,?,?)`, h.Agent, h.Thread, fleet.Now())
	return sqlErr(err)
}

func (d *Database) UnkeepForHuman(ctx context.Context, h fleet.OpsHumanOnly) error {
	_, err := d.db.ExecContext(ctx, `DELETE FROM ops_human_only WHERE agent_id=? AND thread_id=?`, h.Agent, h.Thread)
	return sqlErr(err)
}

// isHumanOnly matches threads only you close.
const isHumanOnly = `EXISTS(SELECT 1 FROM ops_human_only h WHERE h.agent_id=t.agent_id OR h.thread_id=t.id)`

// closingRule leaves a thread for you unless its condition is false.
type closingRule struct {
	why, unless string
	retry       string // when Ops may look at the same thread again, if the reason can pass by itself
}

// When Ops may try again. A time is another way to say it.
const (
	retryAllowed = "allowed" // once you let it close threads
	retryIdle    = "idle"    // once nothing is about to move the thread
)

// canRetry matches a held review whose reason has passed, unless you've corrected it: then you've decided.
const canRetry = `(NOT EXISTS(SELECT 1 FROM ops_actions c WHERE c.parent=a.id AND c.action='correct') AND (json_extract(a.payload,'$.retry')='` + retryIdle + `' AND EXISTS(SELECT 1 FROM threads t WHERE t.id=a.thread_id AND ` + threadIdle + `)
 OR json_extract(a.payload,'$.retry')='` + retryAllowed + `' AND EXISTS(SELECT 1 FROM ops_policy WHERE level='dismiss')
 OR json_extract(a.payload,'$.retry') GLOB '2*' AND json_extract(a.payload,'$.retry')<=strftime('%Y-%m-%dT%H:%M:%fZ','now')
 AND EXISTS(SELECT 1 FROM ops_policy WHERE level='dismiss')))`

func lastRunFailed(among string) string {
	return `coalesce((SELECT s.status IN ('failed','timed_out','interrupted','cancelled') OR s.outcome IN ('failed','blocked') FROM sessions s
 WHERE ` + threadRuns + ` ` + among + ` ORDER BY coalesce(s.finished_at,s.started_at,s.created_at) DESC,s.rowid DESC LIMIT 1),0)`
}

var closingRules = []closingRule{
	{"it is on your human-only list", isHumanOnly, ""},
	{"you reopened it before", `t.reopened_at IS NOT NULL`, ""},
	{"a run is still going or waiting", `EXISTS(SELECT 1 FROM sessions s WHERE ` + threadRuns + ` AND ` + runWaits + `)`, retryIdle},
	{"a question or approval is waiting for you", `EXISTS(SELECT 1 FROM questions q JOIN sessions s ON s.id=q.session_id WHERE ` + threadRuns + ` AND q.status='pending')`, retryIdle},
	{"a message is waiting for its agent", `EXISTS(SELECT 1 FROM pending_messages m WHERE m.thread_id=t.id)`, retryIdle},
	{"no agent has answered your last message", `coalesce((SELECT max(p.id) FROM thread_posts p WHERE p.thread_id=t.id AND p.author_kind='operator'),0)
 > coalesce((SELECT max(p.id) FROM thread_posts p JOIN sessions s ON s.id=p.session_id
 WHERE p.thread_id=t.id AND s.thread_id=t.id AND p.author_kind='agent' AND p.post_kind<>'artifact'),0)`, ""},
	{"its last run failed or was blocked", lastRunFailed("") + ` OR ` + lastRunFailed(`AND s.id NOT IN (SELECT r.session_id FROM ops_results r JOIN ops_actions a ON a.id=r.decision
 WHERE a.is_review=1 AND r.session_id IS NOT NULL)`), ""}, // a question from Ops doesn't make up for a failure before it
	{"other work came out of it", `EXISTS(SELECT 1 FROM threads c WHERE c.source_thread_id=t.id) OR EXISTS(SELECT 1 FROM reports r JOIN sessions s ON s.id=r.session_id
 WHERE s.thread_id=t.id AND r.kind='work' AND NOT (r.agent_id=t.agent_id AND r.key=coalesce(t.key,'')))`, ""},
	{"one of its runs left a check or result open", `EXISTS(SELECT 1 FROM work_items w JOIN reports cur ON cur.id=w.report_id
 JOIN reports r ON r.agent_id=w.agent_id AND r.kind=w.kind AND r.key=w.key JOIN sessions s ON s.id=r.session_id
 WHERE s.thread_id=t.id AND w.kind<>'work' AND cur.state NOT IN ('healthy','no_work'))`, ""},
}

// whyHeld returns what keeps Ops from closing the thread, or an empty rule if it may.
func whyHeld(ctx context.Context, tx *sql.Tx, a *fleet.OpsDecision, midnight fleet.Timestamp) (closingRule, error) {
	var level fleet.OpsLevel
	var today int
	if err := tx.QueryRowContext(ctx, `SELECT level,(SELECT count(*) FROM ops_closures WHERE closed_at>=?) FROM ops_policy`, midnight).Scan(&level, &today); err != nil {
		return closingRule{}, sqlErr(err)
	}
	unknown := a.Unknowns()
	switch {
	case fleet.AgentID(a.Actor) == a.Agent:
		return closingRule{why: "it is one of Ops's own threads"}, nil
	case len(unknown) > 0:
		return closingRule{why: "Ops did not rule out: " + strings.Join(unknown, ", ")}, nil
	}
	for _, rule := range slices.Concat(closingRules, groundRules(a)) {
		var held bool
		if err := tx.QueryRowContext(ctx, `SELECT (`+rule.unless+`) FROM threads t WHERE t.id=?`, a.Thread).Scan(&held); err != nil {
			return closingRule{}, sqlErr(err)
		}
		if held {
			return rule, nil
		}
	}
	// Last, so that while closing is off you can tell what Ops would have closed.
	switch {
	case today >= fleet.OpsDailyLimit:
		return closingRule{why: fmt.Sprintf("Ops has closed %d threads today, which is the limit", today), retry: nextMidnight(midnight, time.Local).String()}, nil
	case level != fleet.OpsLevelDismiss:
		return closingRule{why: "you haven't let Ops close threads", retry: retryAllowed}, nil
	}
	return closingRule{}, nil
}

// nextMidnight goes by the calendar, since a day can be 23 or 25 hours long.
func nextMidnight(midnight fleet.Timestamp, loc *time.Location) fleet.Timestamp {
	return fleet.NewTimestamp(midnight.Time.In(loc).AddDate(0, 0, 1))
}

// groundRules check the reason Ops gave. The other thread's ID comes from Fleet, not from Ops.
func groundRules(a *fleet.OpsDecision) []closingRule {
	delivered := closingRule{why: "delivered work has to be verified, not dismissed", unless: `t.disposition='delivered'`}
	switch a.Ground {
	case fleet.GroundCleared:
		return []closingRule{delivered, {why: "the latest word is not from a monitor",
			unless: `coalesce((SELECT p.author_kind FROM thread_posts p WHERE p.thread_id=t.id AND p.author_kind<>'system' ORDER BY p.id DESC LIMIT 1),'')<>'monitor'`}}
	case fleet.GroundAnswered:
		return []closingRule{delivered, {why: "a monitor reports on it, so a monitor has to clear it",
			unless: `EXISTS(SELECT 1 FROM thread_posts p WHERE p.thread_id=t.id AND p.author_kind='monitor')`}}
	case fleet.GroundDuplicate:
		return []closingRule{delivered, {why: "the thread it duplicates is not another open one",
			unless: `NOT EXISTS(SELECT 1 FROM threads o WHERE o.id='` + strings.ReplaceAll(a.DuplicateOf, "'", "''") + `' AND o.id<>t.id AND o.closed_at IS NULL)`}}
	}
	return []closingRule{{why: "it gave no reason Fleet knows", unless: "1"}}
}

// CloseOps dismisses a thread as Ops decided, with the work it tracks and the record of the decision, or none of it.
// If you haven't allowed that, or a rule leaves the thread for you, it records the same as a recommendation and why.
func (d *Database) CloseOps(ctx context.Context, a *fleet.OpsDecision, midnight fleet.Timestamp) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()
	cur, found, err := fetchThreadQuery(ctx, tx, "SELECT "+threadColumns+" FROM threads WHERE id=?", string(a.Thread))
	if err != nil {
		return err
	}
	if !found || cur.Revision != a.Revision || cur.ClosedAt != nil {
		return fleet.Conflict("the thread has changed since you read it")
	}
	held, err := whyHeld(ctx, tx, a, midnight)
	if err != nil {
		return err
	}
	a.Held, a.Retry = held.why, held.retry
	a.Result = string(fleet.ThreadDismissed)
	if a.Held != "" {
		a.Action, a.Result = "recommend-dismiss", "recorded"
	}
	if err := recordOps(ctx, tx, a); err != nil {
		return err
	}
	if a.Held == "" {
		if err := closeForOps(ctx, tx, cur, a); err != nil {
			return err
		}
	}
	if err := finishOps(ctx, tx, a); err != nil {
		return err
	}
	return sqlErr(tx.Commit())
}

// closeForOps keeps what undoing it needs.
func closeForOps(ctx context.Context, tx *sql.Tx, cur fleet.ThreadRecord, a *fleet.OpsDecision) error {
	var report sql.NullInt64
	var healthy sql.NullString
	if cur.Key != nil {
		err := tx.QueryRowContext(ctx, `SELECT report_id,last_healthy_at FROM work_items WHERE agent_id=? AND kind='work' AND key=?`, cur.AgentID, *cur.Key).Scan(&report, &healthy)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return sqlErr(err)
		}
	}
	dismissed := fleet.ThreadDismissed
	_, post, err := closeThreadTx(ctx, tx, NewThreadPost{
		ThreadID: cur.ID, SessionID: &a.Session, AuthorKind: fleet.AuthorAgent, AuthorID: a.Actor,
		Disposition: &dismissed, Body: fmt.Sprintf("Ops #%d dismissed this: %s", a.ID, a.Reason), ExpectedRevision: a.Revision,
	}, a.At)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO ops_closures(decision,closed_at,post_id,was,work_report,work_healthy_at,closing_report)
 VALUES(?,?,?,?,?,?,(SELECT coalesce(max(id),0) FROM reports))`, a.ID, a.At, post.ID, cur.Disposition, report, healthy)
	return sqlErr(err)
}

// UndoOps records that a closure was wrong, reopens what it closed, and turns closing off. Whatever was reported or
// decided since stays as it is. It returns the thread as it now stands.
func (d *Database) UndoOps(ctx context.Context, a *fleet.OpsDecision, reason string) (fleet.ThreadRecord, error) {
	var none fleet.ThreadRecord
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return none, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := recordOps(ctx, tx, a); err != nil {
		return none, err
	}
	cur, found, err := fetchThreadQuery(ctx, tx, "SELECT "+threadColumns+" FROM threads WHERE id=?", string(a.Thread))
	if err != nil {
		return none, err
	}
	if !found {
		return none, fleet.NotFound("thread", string(a.Thread))
	}
	if a.Revision > 0 && a.Revision != cur.Revision {
		return none, fleet.Conflict("the thread has changed since you read it")
	}
	var was fleet.ThreadDisposition
	var moved bool
	if err := tx.QueryRowContext(ctx, `SELECT was,EXISTS(SELECT 1 FROM thread_posts p WHERE p.thread_id=? AND p.id>c.post_id AND p.disposition IS NOT NULL)
 FROM ops_closures c WHERE c.decision=?`, a.Thread, a.Parent).Scan(&was, &moved); err != nil {
		return none, sqlErr(err)
	}
	post := NewThreadPost{ThreadID: cur.ID, AuthorKind: fleet.AuthorOperator, AuthorID: "operator", Kind: fleet.PostDecision, Body: reason}
	a.Result = "left the thread as it is now"
	if !moved {
		post.Disposition = &was
		a.Result = "reopened"
	}
	a.Result += "; Ops can no longer close threads"
	cur, _, err = appendThreadPostTx(ctx, tx, post, a.At)
	if err != nil {
		return none, err
	}
	// If the thread was closed again since, its work stays closed too.
	if !cur.Disposition.IsTerminal() {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO work_items(agent_id,kind,key,report_id,last_healthy_at)
 SELECT w.agent_id,w.kind,w.key,w.id,c.work_healthy_at FROM ops_closures c JOIN reports w ON w.id=c.work_report
 WHERE c.decision=? AND NOT EXISTS(SELECT 1 FROM reports n WHERE n.agent_id=w.agent_id AND n.kind=w.kind AND n.key=w.key AND n.id>c.closing_report)`, a.Parent); err != nil {
			return none, sqlErr(err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE threads SET reopened_at=? WHERE id=?`, a.At, a.Thread); err != nil {
		return none, sqlErr(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE ops_policy SET level='off',revision=revision+1,changed_at=?,stopped_by=?`, a.At, a.Parent); err != nil {
		return none, sqlErr(err)
	}
	if err := finishOps(ctx, tx, a); err != nil {
		return none, err
	}
	return cur, sqlErr(tx.Commit())
}

// ClosedByOps returns the decision that closed a thread, or nil if something else decided how it stands now.
func (d *Database) ClosedByOps(ctx context.Context, thread fleet.ThreadID) (*fleet.OpsDecision, error) {
	a, err := scanDecision(d.db.QueryRowContext(ctx, decisionQuery+` JOIN ops_closures c ON c.decision=a.id
 WHERE c.post_id=(SELECT max(p.id) FROM thread_posts p WHERE p.thread_id=? AND p.disposition IS NOT NULL)`, thread))
	if fleet.IsKind(err, fleet.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// ClosedLately returns the threads Ops closed since a time, along with any that no summary has named or that the
// latest was the first to, newest first. There's no limit, since one left out would never be named.
func (d *Database) ClosedLately(ctx context.Context, since fleet.Timestamp) ([]fleet.OpsDecision, error) {
	return d.decisions(ctx, decisionQuery+` JOIN ops_closures c ON c.decision=a.id
 WHERE c.closed_at>=? OR c.named_in='' OR c.named_in=(SELECT max(day) FROM daily_summaries) ORDER BY a.id DESC`, since)
}

// nameClosures records that a day's summary reached the operator with every closure up to last.
func nameClosures(ctx context.Context, tx *sql.Tx, day string, last int64) error {
	_, err := tx.ExecContext(ctx, "UPDATE ops_closures SET named_in=? WHERE named_in='' AND decision<=?", day, last)
	return sqlErr(err)
}
