package fleet

// DailySummary is what Ops wrote about the last day. There's one for each local day.
type DailySummary struct {
	Day       string    `json:"day"`
	AgentID   AgentID   `json:"agent_id"`
	SessionID SessionID `json:"session_id"`
	Body      string    `json:"body"`
	CreatedAt Timestamp `json:"created_at"`
	// UpdatedAt is when Ops last rewrote it. Rewriting doesn't make it news again.
	UpdatedAt Timestamp `json:"updated_at"`
	// SeenAt is when the operator first read it.
	SeenAt *Timestamp `json:"seen_at"`
	// QueuedAt is when Fleet decided to send it, because the operator hadn't read it by then.
	QueuedAt *Timestamp `json:"queued_at"`
	// DeliveredAt is the same moment, but only once it has reached the operator.
	DeliveredAt *Timestamp `json:"delivered_at"`
}
