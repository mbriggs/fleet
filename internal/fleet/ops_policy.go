package fleet

import (
	"fmt"
	"regexp"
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
	// Recent are the threads Ops closed lately, newest first.
	Recent []OpsDecision `json:"recent"`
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

// ClosedByOps lists the threads Ops closed, and how to undo each. It's empty if there are none.
func ClosedByOps(closed []OpsDecision) string {
	if len(closed) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Closed by Ops\n")
	for _, a := range closed {
		fmt.Fprintf(&b, "\n- %s (%s): %s", strings.Join(strings.Fields(a.Target), " "), a.Agent, sentence(a.Reason))
		if a.Evidence != "" {
			fmt.Fprintf(&b, " Evidence: %s", sentence(a.Evidence))
		}
		if a.Corrected {
			b.WriteString(" You undid this.")
		} else {
			fmt.Fprintf(&b, " To undo: fleet ops undo %d", a.ID)
		}
	}
	return b.String()
}

// LastClosed is the latest of the closures listed, or 0.
func LastClosed(closed []OpsDecision) int64 {
	var last int64
	for _, a := range closed {
		last = max(last, a.ID)
	}
	return last
}

var (
	address     = regexp.MustCompile("https?://\\S*[^\\s`*\\[\\]().,;]")
	inAddress   = strings.NewReplacer("`", "%60", "*", "%2A", "[", "%5B", "]", "%5D")
	unformatted = strings.NewReplacer("`", "'", "*", "\u2217", "](", "] (")
)

// literal is text that reads the same in Markdown, with its addresses still leading to the same place.
func literal(s string) string {
	return unformatted.Replace(address.ReplaceAllStringFunc(s, inAddress.Replace))
}

// WithClosed adds that list to a summary written in Markdown. What agents wrote loses its formatting there, so it
// can't pass for Fleet's. The summary loses the marks around blocks of code: readers differ on where one ends, and
// one left open would take in the list.
func WithClosed(summary string, closed []OpsDecision) string {
	list := ClosedByOps(closed)
	if list == "" {
		return summary
	}
	var b strings.Builder
	for line := range strings.Lines(summary) {
		if t := strings.TrimSpace(line); !strings.HasPrefix(t, "```") && !strings.HasPrefix(t, "~~~") {
			b.WriteString(line)
		}
	}
	return strings.TrimSpace(b.String()) + "\n\n" + literal(list)
}

func sentence(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if s != "" && !strings.ContainsAny(s[len(s)-1:], ".!?") {
		s += "."
	}
	return s
}
