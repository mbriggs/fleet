package api

import "github.com/mbriggs/fleet/internal/fleet"

// SnapshotSessions is the most runs a snapshot lists.
const SnapshotSessions = 500

// SnapshotUpdates is the most messages a snapshot lists.
const SnapshotUpdates = 50

// SnapshotResponse is everything on an app's main screen. It holds nothing that changes by itself, such as
// an uptime, so an unchanged Fleet answers with the same bytes.
type SnapshotResponse struct {
	Health    SnapshotHealth        `json:"health"`
	Questions []QuestionDTO         `json:"questions"`
	Threads   []fleet.ThreadSummary `json:"threads"`
	Agents    []AgentSummaryDTO     `json:"agents"`
	Sessions  []SessionSummaryDTO   `json:"sessions"`
	// SessionsPartial says that there are runs older than those listed.
	SessionsPartial bool                `json:"sessions_partial"`
	Work            []fleet.WorkItem    `json:"work"`
	Summary         *fleet.DailySummary `json:"summary"`
	// Closing is what Ops may close by itself, and what it closed lately.
	Closing fleet.OpsPolicy `json:"closing"`
	// Updates are what agents and Fleet told the operator in the last day, newest first.
	Updates []NotificationDTO `json:"updates"`
}

// SnapshotHealth leaves out what HealthResponse has that moves with the clock.
type SnapshotHealth struct {
	Version            string           `json:"version"`
	TrippedCircuits    int              `json:"tripped_circuits"`
	OpsWatchdog        SnapshotWatchdog `json:"ops_watchdog"`
	OpsChecks          []fleet.OpsCheck `json:"ops_checks"`
	MacOSNotifications bool             `json:"macos_notifications"`
}

type SnapshotWatchdog struct {
	ConsecutiveAlerts uint32 `json:"consecutive_alerts"`
}
