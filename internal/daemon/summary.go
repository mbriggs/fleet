package daemon

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
)

const (
	// How long the operator has to open the summary before Fleet sends it.
	summaryGrace = 2 * time.Hour
	// Older than this it's no longer news, such as after the computer was off.
	summaryStale = 20 * time.Hour
	// An update goes into the latest summary until it's this old. Then the routine that starts a new one has
	// missed its turn, so the update starts it.
	summaryDay = 25 * time.Hour
)

// WriteSummary saves today's summary. Only an agent that directs the others can write it.
func (d *Daemon) WriteSummary(ctx context.Context, caller fleet.Caller, body string) (fleet.DailySummary, error) {
	return d.saveSummary(ctx, caller, body, d.db.SaveSummary)
}

// UpdateSummary replaces the text of the latest summary, whichever day it's for. A patrol just after midnight would
// otherwise start a new day with nothing in it, and Fleet would send that in place of the real one.
func (d *Daemon) UpdateSummary(ctx context.Context, caller fleet.Caller, body string) (fleet.DailySummary, error) {
	return d.saveSummary(ctx, caller, body, func(ctx context.Context, s fleet.DailySummary) error {
		updated, err := d.db.UpdateSummary(ctx, s, fleet.NewTimestamp(s.UpdatedAt.Time.Add(-summaryDay)))
		if err != nil || updated {
			return err
		}
		return d.db.SaveSummary(ctx, s)
	})
}

func (d *Daemon) saveSummary(ctx context.Context, caller fleet.Caller, body string, save func(context.Context, fleet.DailySummary) error) (fleet.DailySummary, error) {
	auth, ok := caller.AgentAuth()
	if !ok {
		return fleet.DailySummary{}, fleet.InvalidInput("the daily summary is written by Ops, from one of its runs")
	}
	if err := caller.RequireDispatch(); err != nil {
		return fleet.DailySummary{}, err
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return fleet.DailySummary{}, fleet.InvalidInput("the summary cannot be empty")
	}
	if len(body) > maxMessageBytes {
		return fleet.DailySummary{}, fleet.InvalidInput(fmt.Sprintf("the summary exceeds the maximum length of %d bytes", maxMessageBytes))
	}
	if err := d.reg.checkQuota(auth.SessionID, quotaReport); err != nil {
		return fleet.DailySummary{}, err
	}
	now := time.Now()
	at := fleet.NewTimestamp(now)
	s := fleet.DailySummary{Day: now.Format(time.DateOnly), AgentID: auth.AgentID, SessionID: auth.SessionID, Body: body, CreatedAt: at, UpdatedAt: at}
	if err := save(ctx, s); err != nil {
		return fleet.DailySummary{}, err
	}
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeHealth})
	latest, err := d.db.LatestSummary(ctx)
	if err != nil || latest == nil {
		return s, err
	}
	return *latest, nil
}

// LatestSummary returns nil if Ops has never written one.
func (d *Daemon) LatestSummary(ctx context.Context, caller fleet.Caller) (*fleet.DailySummary, error) {
	if err := caller.RequireDispatch(); err != nil {
		return nil, err
	}
	return d.db.LatestSummary(ctx)
}

// MarkSummarySeen records that the operator has read a day's summary, so Fleet needn't send it. closed is the last
// closure by Ops that was listed with it, or 0.
func (d *Daemon) MarkSummarySeen(ctx context.Context, caller fleet.Caller, day string, closed int64) error {
	if caller.IsAgent() {
		return fleet.Forbidden("only the operator can mark the summary as read")
	}
	if err := caller.Validate(); err != nil {
		return err
	}
	first, err := d.db.MarkSummarySeen(ctx, day, closed, fleet.Now())
	if err != nil {
		return err
	}
	if first {
		d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeHealth})
	}
	return nil
}

// DeliverSummaryAt sends the latest summary once, if the operator still hasn't read it.
func (d *Daemon) DeliverSummaryAt(ctx context.Context, now time.Time) error {
	s, err := d.db.LatestSummary(ctx)
	if err != nil || s == nil || s.SeenAt != nil || s.QueuedAt != nil {
		return err
	}
	// Wall time: the monotonic clock stops while the computer sleeps.
	if age := now.Round(0).Sub(s.CreatedAt.Time); age < summaryGrace || age > summaryStale {
		return nil
	}
	// Fleet lists these itself, so that it doesn't rest on Ops to say what it closed.
	closed, err := d.closedLately(ctx, now)
	if err != nil {
		return err
	}
	body := fleet.WithClosed(s.Body, closed)
	notif, queued, err := d.db.QueueSummary(ctx, *s, fleet.LastClosed(closed), fleet.NewTimestamp(now), newNotification(nil, &s.AgentID, fleet.NotifySourceSummary, body))
	if err != nil || !queued {
		return err
	}
	d.announceNotification(ctx, notif)
	d.emit(fleet.DomainEvent{Type: fleet.DomainChanged, Scope: fleet.ScopeHealth})
	return nil
}
