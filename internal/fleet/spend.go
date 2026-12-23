package fleet

// SpendDays is the longest stretch that spending is added up for.
const SpendDays = 366

// SpendRow is what one agent or routine used in a day on one harness.
type SpendRow struct {
	// Day is in this computer's time zone.
	Day          string  `json:"day"`
	AgentID      string  `json:"agent_id"`
	RoutineID    string  `json:"routine_id"`
	Harness      string  `json:"harness"`
	Runs         int     `json:"runs"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CostUSD      float64 `json:"cost_usd"`
	// UnpricedRuns used tokens but reported no cost, so CostUSD leaves them out.
	UnpricedRuns int `json:"unpriced_runs"`
}

// Add counts one run.
func (r *SpendRow) Add(input, output int64, cost *float64) {
	r.Runs++
	r.InputTokens += input
	r.OutputTokens += output
	if cost != nil && *cost > 0 {
		r.CostUSD += *cost
	} else if input+output > 0 {
		r.UnpricedRuns++
	}
}

// SpendRun is one of the runs that cost the most.
type SpendRun struct {
	SessionID    SessionID `json:"session_id"`
	AgentID      string    `json:"agent_id"`
	RoutineID    string    `json:"routine_id"`
	Title        string    `json:"title"`
	InputTokens  int64     `json:"input_tokens"`
	OutputTokens int64     `json:"output_tokens"`
	CostUSD      float64   `json:"cost_usd"`
	CreatedAt    Timestamp `json:"created_at"`
}

// Spend is what every run used, newest day first.
type Spend struct {
	Rows []SpendRow `json:"rows"`
	Runs []SpendRun `json:"runs"`
}
