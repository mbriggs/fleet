package fleet

import (
	"fmt"
	"slices"
	"strings"
)

// OpsLevel is how far you let Ops close threads by itself.
type OpsLevel string

const (
	OpsLevelOff     OpsLevel = "off"
	OpsLevelDismiss OpsLevel = "dismiss"
)

// OpsDailyLimit is the most threads Ops may close in a day. One you reopen still counts.
const OpsDailyLimit = 10

// OpsPolicy is what you let Ops close. Only you can change it.
type OpsPolicy struct {
	Level OpsLevel `json:"level"`
	// Revision guards against turning closing back on without having seen what turned it off.
	Revision  int64     `json:"revision"`
	ChangedAt Timestamp `json:"changed_at"`
	// StoppedBy is the closure you undid or corrected, if that's what turned closing off.
	StoppedBy   int64          `json:"stopped_by,omitempty"`
	ClosedToday int            `json:"closed_today"`
	DailyLimit  int            `json:"daily_limit"`
	HumanOnly   []OpsHumanOnly `json:"human_only"`
}

// OpsHumanOnly names an agent or a single thread that only you close.
type OpsHumanOnly struct {
	Agent  AgentID  `json:"agent,omitempty"`
	Thread ThreadID `json:"thread,omitempty"`
	Title  string   `json:"title,omitempty"`
}

// HumanOnlyChange names either an agent or a thread, in any form that finds one.
type HumanOnlyChange struct {
	Agent  AgentID `json:"agent,omitempty"`
	Thread string  `json:"thread,omitempty"`
	On     bool    `json:"on"`
}

func ParseOpsLevel(raw string) (OpsLevel, error) {
	switch level := OpsLevel(strings.ToLower(strings.TrimSpace(raw))); level {
	case OpsLevelOff, OpsLevelDismiss:
		return level, nil
	}
	return "", InvalidInput(fmt.Sprintf("unknown level '%s': use off or dismiss", raw))
}

// OpsGround is why a thread can be dismissed. Delivered work isn't one: that has to be verified.
type OpsGround string

const (
	GroundCleared   OpsGround = "cleared"   // its monitor reported the alarm clear
	GroundAnswered  OpsGround = "answered"  // an errand or question with nothing left to do
	GroundDuplicate OpsGround = "duplicate" // another open thread covers it
)

// OpsRisks are what Ops has to rule out by name before it closes a thread. Leaving one out means it doesn't know.
var OpsRisks = []string{
	"deletion", // irreversible deletion, migrations, production data
	"access",   // auth, secrets, permissions, billing, infrastructure
	"customer", // customer data or messages to customers
	"choice",   // a choice, approval or promise that is yours
	"check",    // a missing or failed check, or a silent monitor
	"event",    // something that hasn't happened yet
}

// ValidateDismissal checks that a dismissal is complete, not whether it's allowed.
func (r OpsReview) ValidateDismissal() error {
	if strings.TrimSpace(r.Evidence) == "" {
		return InvalidInput("dismiss requires --evidence")
	}
	switch r.Ground {
	case GroundCleared, GroundAnswered:
		if r.DuplicateOf != "" {
			return InvalidInput("only a duplicate takes --duplicate-of")
		}
	case GroundDuplicate:
		if r.DuplicateOf == "" {
			return InvalidInput("a duplicate requires --duplicate-of with the other open thread")
		}
	default:
		return InvalidInput("dismiss requires --ground cleared, answered or duplicate")
	}
	for _, risk := range r.RuledOut {
		if !slices.Contains(OpsRisks, risk) {
			return InvalidInput(fmt.Sprintf("unknown risk '%s': rule out %s", risk, strings.Join(OpsRisks, ", ")))
		}
	}
	return nil
}

// Unknowns are the risks it hasn't ruled out.
func (r OpsReview) Unknowns() []string {
	return slices.DeleteFunc(slices.Clone(OpsRisks), func(risk string) bool { return slices.Contains(r.RuledOut, risk) })
}
