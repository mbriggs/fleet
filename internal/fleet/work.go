package fleet

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

type ReportKind string
type ReportState string
type SessionOutcome string

const (
	ReportWork     ReportKind = "work"
	ReportCoverage ReportKind = "coverage"
	ReportOutcome  ReportKind = "outcome"

	StateAcknowledged ReportState = "acknowledged"
	StateFinding      ReportState = "finding"
	StateReady        ReportState = "ready"
	StateInProgress   ReportState = "in_progress"
	StateReview       ReportState = "review"
	StateVerified     ReportState = "verified"
	StateDismissed    ReportState = "dismissed"
	StateRetired      ReportState = "retired"
	StateStale        ReportState = "stale"
	StateHealthy      ReportState = "healthy"
	StateNoWork       ReportState = "no_work"
	StateDelivered    ReportState = "delivered"
	StatePartial      ReportState = "partial"
	StateBlocked      ReportState = "blocked"
	StateFailed       ReportState = "failed"

	OutcomeHealthy    SessionOutcome = SessionOutcome(StateHealthy)
	OutcomeNoWork     SessionOutcome = SessionOutcome(StateNoWork)
	OutcomeDelivered  SessionOutcome = SessionOutcome(StateDelivered)
	OutcomePartial    SessionOutcome = SessionOutcome(StatePartial)
	OutcomeBlocked    SessionOutcome = SessionOutcome(StateBlocked)
	OutcomeFailed     SessionOutcome = SessionOutcome(StateFailed)
	OutcomeUnreported SessionOutcome = "unreported"
)

// Report is a session-scoped observation. The daemon supplies ownership and time.
type Report struct {
	Kind   ReportKind  `json:"kind"`
	Key    string      `json:"key"`
	Title  string      `json:"title,omitempty"`
	State  ReportState `json:"state"`
	Detail string      `json:"detail"`
}

type WorkItem struct {
	Revision  int64 `json:"revision"`
	Attention bool  `json:"attention"`
	Report
	Agent       AgentID    `json:"agent"`
	Routine     string     `json:"routine"`
	Session     SessionID  `json:"session"`
	Updated     Timestamp  `json:"updated"`
	LastHealthy *Timestamp `json:"last_healthy,omitempty"`
}

var reportStates = map[ReportKind][]ReportState{
	ReportWork:     {StateFinding, StateReady, StateInProgress, StateBlocked, StateReview, StateDelivered, StateVerified, StateDismissed},
	ReportCoverage: {StateHealthy, StatePartial, StateBlocked, StateRetired},
	ReportOutcome:  {StateHealthy, StateNoWork, StateDelivered, StatePartial, StateBlocked, StateFailed},
}

func (k ReportKind) States() []ReportState { return slices.Clone(reportStates[k]) }

func (r Report) Validate() error {
	if !slices.Contains(reportStates[r.Kind], r.State) {
		return InvalidInput("invalid report kind or state")
	}
	if r.Kind == ReportOutcome {
		if r.Key != "" {
			return InvalidInput("outcome takes no key")
		}
	} else if key, err := ValidateSlug(r.Key, "report key"); err != nil || key != r.Key {
		return InvalidInput("use a lowercase slug for the report key")
	}
	if strings.TrimSpace(r.Title) != "" {
		if r.Kind != ReportWork {
			return InvalidInput("title is only supported for work reports")
		}
		if len([]rune(strings.TrimSpace(r.Title))) > maxThreadTitleChars {
			return InvalidInput(fmt.Sprintf("report title must be %d characters or fewer", maxThreadTitleChars))
		}
	}
	return validateDetail(r.Detail)
}

func (r Report) ValidateResolution() error {
	if r.Kind == ReportOutcome && r.State == StateAcknowledged {
		if _, err := ParseSessionID(r.Key); err != nil {
			return err
		}
		return validateDetail(r.Detail)
	}
	if !r.State.IsTerminal() || r.State == StateAcknowledged {
		return InvalidInput("expected verified, dismissed, retired or acknowledged")
	}
	return r.Validate()
}

func (s ReportState) IsTerminal() bool {
	return s == StateVerified || s == StateDismissed || s == StateRetired || s == StateAcknowledged
}

func (s ReportState) IsAttention() bool {
	return s == StateBlocked || s == StateFailed || s == StatePartial || s == StateStale
}

func (s ReportState) AsOutcome() SessionOutcome {
	if s == StateInProgress || s == StateReview {
		return OutcomePartial
	}
	if slices.Contains(reportStates[ReportOutcome], s) {
		return SessionOutcome(s)
	}
	return ""
}

// MaxReportDetail is in bytes.
const MaxReportDetail = 512

func validateDetail(detail string) error {
	if strings.TrimSpace(detail) == "" || len(detail) > MaxReportDetail || strings.IndexFunc(detail, unicode.IsControl) >= 0 {
		return InvalidInput("provide a single line of evidence or next action (1–512 bytes)")
	}
	return nil
}

// CheckResult lets a trusted pre_check finish a quiet run before any lane or
// harness is started. Other output retains the original pre_check semantics.
type CheckResult struct {
	State    SessionOutcome `json:"state"`
	Coverage []string       `json:"coverage"`
	Detail   string         `json:"detail"`
}

func ParseCheckResult(output string, code int32) (*CheckResult, error) {
	output = strings.TrimSpace(output)
	const marker = "FLEET_CHECK="
	raw, ok := strings.CutPrefix(output, marker)
	if strings.Contains(output, "\n"+marker) {
		return nil, InvalidInput("FLEET_CHECK must be the sole stdout line")
	}
	if !ok {
		return nil, nil
	}
	var c CheckResult
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if code != 0 || strings.ContainsAny(raw, "\r\n") || !json.Valid([]byte(raw)) || decoder.Decode(&c) != nil || len(c.Coverage) > 32 {
		return nil, InvalidInput("invalid FLEET_CHECK output or nonzero exit")
	}
	valid := c.State == OutcomeHealthy && len(c.Coverage) > 0 || c.State == OutcomeNoWork && len(c.Coverage) == 0
	if !valid {
		return nil, InvalidInput("expected healthy with coverage or no_work without coverage")
	}
	if err := (Report{Kind: ReportOutcome, State: ReportState(c.State), Detail: c.Detail}).Validate(); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, key := range c.Coverage {
		if seen[key] {
			return nil, InvalidInput("duplicate coverage key")
		}
		seen[key] = true
		if err := (Report{Kind: ReportCoverage, State: StateHealthy, Key: key, Detail: c.Detail}).Validate(); err != nil {
			return nil, err
		}
	}
	return &c, nil
}
