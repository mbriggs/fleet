package fleet

import (
	"strings"
	"testing"
)

func TestThreadDomainValidationAndMapping(t *testing.T) {
	id := NewThreadID()
	if !strings.HasPrefix(id.String(), "thr_") || len(id.Short()) != 8 {
		t.Fatalf("unexpected thread id %q", id)
	}
	var unmarshaled ThreadID
	if err := unmarshaled.UnmarshalText([]byte(id.String())); err != nil || unmarshaled != id {
		t.Fatalf("UnmarshalText(%q) = %q, %v", id, unmarshaled, err)
	}
	if err := unmarshaled.UnmarshalText([]byte("bad/id")); !IsKind(err, ErrInvalidInput) {
		t.Fatalf("expected invalid input for bad thread id, got %v", err)
	}

	for _, disp := range []ThreadDisposition{ThreadOpen, ThreadBlocked, ThreadDelivered, ThreadVerified, ThreadDismissed} {
		parsed, err := ParseThreadDisposition(strings.ToUpper(string(disp)))
		if err != nil || parsed != disp {
			t.Fatalf("ParseThreadDisposition(%q) = %q, %v", disp, parsed, err)
		}
		if disp.IsTerminal() != (disp == ThreadVerified || disp == ThreadDismissed) {
			t.Fatalf("IsTerminal(%q) mismatch", disp)
		}
		if disp.IsAttention() != (disp == ThreadBlocked) {
			t.Fatalf("IsAttention(%q) mismatch", disp)
		}
	}
	if _, err := ParseThreadDisposition("working"); !IsKind(err, ErrInvalidInput) {
		t.Fatalf("live state 'working' must not parse as durable disposition, got %v", err)
	}

	reportMap := map[ReportState]ThreadDisposition{
		StateFinding:    ThreadOpen,
		StateReady:      ThreadOpen,
		StateInProgress: ThreadOpen,
		StateReview:     ThreadOpen,
		StateBlocked:    ThreadBlocked,
		StateDelivered:  ThreadDelivered,
		StateVerified:   ThreadVerified,
		StateDismissed:  ThreadDismissed,
	}
	for rs, want := range reportMap {
		got, ok := ThreadDispositionFromReport(rs)
		if !ok || got != want {
			t.Fatalf("ThreadDispositionFromReport(%q) = %q, %v; want %q", rs, got, ok, want)
		}
	}
	for _, nonWork := range []ReportState{StateHealthy, StateNoWork, StatePartial, StateFailed, StateStale, StateRetired, StateAcknowledged} {
		if _, ok := ThreadDispositionFromReport(nonWork); ok {
			t.Fatalf("expected non-work report state %q not to map to thread disposition", nonWork)
		}
	}

	for _, ak := range []ThreadAuthorKind{AuthorOperator, AuthorAgent, AuthorMonitor, AuthorSystem} {
		if got, err := ParseThreadAuthorKind(string(ak)); err != nil || got != ak {
			t.Fatalf("ParseThreadAuthorKind(%q) = %q, %v", ak, got, err)
		}
	}
	if _, err := ParseThreadAuthorKind("nobody"); !IsKind(err, ErrInvalidInput) {
		t.Fatalf("expected invalid author kind, got %v", err)
	}

	for _, pk := range []ThreadPostKind{PostMessage, PostUpdate, PostDecision, PostArtifact, PostResolution, PostSystem} {
		if got, err := ParseThreadPostKind(string(pk)); err != nil || got != pk {
			t.Fatalf("ParseThreadPostKind(%q) = %q, %v", pk, got, err)
		}
	}
	if _, err := ParseThreadPostKind("unknown"); !IsKind(err, ErrInvalidInput) {
		t.Fatalf("expected invalid post kind, got %v", err)
	}

	for _, tk := range []TelegramMessageKind{TelegramMsgQuestion, TelegramMsgApproval, TelegramMsgThreadReply, TelegramMsgNotification} {
		if got, err := ParseTelegramMessageKind(string(tk)); err != nil || got != tk {
			t.Fatalf("ParseTelegramMessageKind(%q) = %q, %v", tk, got, err)
		}
	}
	if _, err := ParseTelegramMessageKind("bogus"); !IsKind(err, ErrInvalidInput) {
		t.Fatalf("expected invalid telegram message kind, got %v", err)
	}

	if got := DeriveThreadTitle("", "issue-565", "\n  Fix\tuploads  \nsecond line"); got != "Fix uploads" {
		t.Fatalf("DeriveThreadTitle from body = %q", got)
	}
	if got := DeriveThreadTitle("", "issue-565", "   "); got != "issue-565" {
		t.Fatalf("DeriveThreadTitle fallback key = %q", got)
	}
	if got := DeriveThreadTitle("", "", ""); got != "Untitled thread" {
		t.Fatalf("DeriveThreadTitle empty = %q", got)
	}
	if _, err := ValidateThreadBody("  \n\t "); !IsKind(err, ErrInvalidInput) {
		t.Fatalf("expected empty body error, got %v", err)
	}
	if _, err := ValidateThreadBody(strings.Repeat("a", maxThreadBodyBytes+1)); !IsKind(err, ErrInvalidInput) {
		t.Fatalf("expected oversized body error, got %v", err)
	}

	if err := (Report{Kind: ReportWork, Key: "issue-565", Title: "Fix upload (#565)", State: StateBlocked, Detail: "Waiting on CI"}).Validate(); err != nil {
		t.Fatalf("valid work report with title failed: %v", err)
	}
	if err := (Report{Kind: ReportCoverage, Key: "web", Title: "Nope", State: StateHealthy, Detail: "OK"}).Validate(); !IsKind(err, ErrInvalidInput) {
		t.Fatalf("expected title rejected on non-work report, got %v", err)
	}
	if err := (Report{Kind: ReportWork, Key: "issue-565", Title: strings.Repeat("x", maxThreadTitleChars+1), State: StateBlocked, Detail: "Waiting"}).Validate(); !IsKind(err, ErrInvalidInput) {
		t.Fatalf("expected oversized report title error, got %v", err)
	}
}
