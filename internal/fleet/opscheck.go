package fleet

// OpsCheck is an open problem with how Ops is doing its job. Fleet tells Ops
// first and alerts the operator only if the condition outlives the deadline.
type OpsCheck struct {
	Key            string     `json:"key"`
	Detail         string     `json:"detail"`
	OpenedAt       Timestamp  `json:"opened_at"`
	OpsToldAt      *Timestamp `json:"ops_told_at"`
	OperatorToldAt *Timestamp `json:"operator_told_at"`
}

// WaitingThread is an unreviewed thread that Ops could review now.
type WaitingThread struct {
	ID    ThreadID
	Title string
	// Since is the first update that Ops has not reviewed.
	Since Timestamp
	// IdleSince is when the thread's latest session finished, if it had one.
	IdleSince *Timestamp
}

// RoutineRun is a finished run as the Ops checks see it.
type RoutineRun struct {
	Status    SessionStatus
	CreatedAt Timestamp
	Finished  Timestamp
	Decided   bool // recorded at least one review decision
}

// ParkedThread is an idle thread that Ops set aside, or that was delivered and
// never verified.
type ParkedThread struct {
	ID          ThreadID
	Revision    int64
	Disposition ThreadDisposition
	Since       Timestamp
	Decision    int64  // the Ops decision that parked it, if any
	Verdict     string // that decision's verdict
}
