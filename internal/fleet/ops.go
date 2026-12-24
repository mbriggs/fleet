package fleet

// OpsReview is a decision about one observed version of a thread.
type OpsReview struct {
	Revision int64  `json:"revision"`
	Action   string `json:"action"`
	Reason   string `json:"reason"`
	Evidence string `json:"evidence,omitempty"`
	Expected string `json:"expected,omitempty"`
	Revisit  string `json:"revisit,omitempty"`
	Question string `json:"question,omitempty"`
}

// IsReview is false for what Ops does elsewhere and for what you decide about its reviews.
func (r OpsReview) IsReview() bool {
	switch r.Action {
	case "dispatch", "watching", "escalate":
		return true
	default:
		_, ok := r.Recommends()
		return ok
	}
}

// Recommends returns how a thread closes if you accept this, for a recommendation.
func (r OpsReview) Recommends() (ThreadDisposition, bool) {
	switch r.Action {
	case "recommend-dismiss":
		return ThreadDismissed, true
	case "recommend-verify":
		return ThreadVerified, true
	default:
		return "", false
	}
}

type OpsDecision struct {
	OpsReview
	ID             int64      `json:"id"`
	At             Timestamp  `json:"at"`
	Actor          string     `json:"actor"`
	Session        SessionID  `json:"session,omitempty"`
	Agent          AgentID    `json:"agent,omitempty"`
	Thread         ThreadID   `json:"thread,omitempty"`
	Target         string     `json:"target"`
	Parent         int64      `json:"parent,omitempty"`
	Preference     string     `json:"preference,omitempty"`
	Scope          string     `json:"scope,omitempty"`
	FollowUp       *SessionID `json:"follow_up,omitempty"`
	FollowUpStatus string     `json:"follow_up_status,omitempty"`
	SourceThread   *ThreadID  `json:"source_thread,omitempty"`
	Result         string     `json:"result,omitempty"`
	Corrected      bool       `json:"corrected,omitempty"`
}

type OpsFilter struct {
	Agent, Action, Day, Thread string
	Corrected                  bool
	Before                     int64
	Limit                      int
}

type OpsCorrection struct {
	Reason     string `json:"reason"`
	Preference string `json:"preference"`
	Scope      string `json:"scope"`
	Redirect   string `json:"redirect"`
	Revision   int64  `json:"revision"`
}
