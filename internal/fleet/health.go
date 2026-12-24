package fleet

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultWatchdogMaxSilenceSecs  uint64 = 50_400       // 14 hours
	DefaultWatchdogBaseBackoffSecs uint64 = 1_800        // 30 minutes
	DefaultWatchdogMaxBackoffSecs  uint64 = 86_400       // 24 hours
	MaxWatchdogBackoffSecs         uint64 = 365 * 86_400 // 1 year cap
	DefaultThreadWaitSecs          uint64 = 7_200        // 2 hours
	DefaultEmptyReviews            uint32 = 3
	DefaultFollowUpSecs            uint64 = 86_400  // 1 day
	DefaultParkedSecs              uint64 = 604_800 // 7 days
	DefaultOpsDeadlineSecs         uint64 = 3_600   // 1 hour
	DefaultOpsBrokenDeadlineSecs   uint64 = 900     // 15 minutes
	MaxDurationSecs                uint64 = 100 * 365 * 86_400
)

type SchedulerHealth struct {
	LastTickAt *Timestamp `json:"last_tick_at"`
	TickErrors uint64     `json:"tick_errors"`
	LastError  *string    `json:"last_error"`
}

type OpsWatchdogState struct {
	ConsecutiveAlerts uint32     `json:"consecutive_alerts"`
	LastAlertAt       *Timestamp `json:"last_alert_at"`
	NextAlertAt       *Timestamp `json:"next_alert_at"`
	LastReason        *string    `json:"last_reason"`
	LastOKAt          *Timestamp `json:"last_ok_at"`
	UpdatedAt         Timestamp  `json:"updated_at"`
}

// WatchdogBackoffSecs computes exponential backoff (base * 2^(n-1)), clamped to maxSecs and 1 year.
func WatchdogBackoffSecs(consecutiveAlerts uint32, baseSecs, maxSecs uint64) uint64 {
	base := clampUint64(baseSecs, 1, MaxWatchdogBackoffSecs)
	capVal := clampUint64(maxSecs, base, MaxWatchdogBackoffSecs)
	var shift uint32
	if consecutiveAlerts > 1 {
		shift = consecutiveAlerts - 1
	}
	if shift > 30 {
		shift = 30
	}
	mult := uint64(1) << shift
	if base > capVal/mult {
		return capVal
	}
	return min(base*mult, capVal)
}

func clampUint64(v, lo, hi uint64) uint64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// ParseOptionalRFC3339 parses an optional RFC 3339 string into UTC Timestamp.
func ParseOptionalRFC3339(raw *string) (*Timestamp, error) {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil, nil
	}
	ts, err := ParseTimestamp(*raw)
	if err != nil {
		return nil, err
	}
	return &ts, nil
}

// ParseDurationSecs parses compact durations (30s, 15m, 12h, 2d) into positive seconds.
func ParseDurationSecs(raw string) (uint64, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 2 {
		return 0, InvalidInput(fmt.Sprintf("invalid duration '%s' (expected e.g. 30s, 15m, 12h, 2d)", raw))
	}
	unit := trimmed[len(trimmed)-1]
	numStr := trimmed[:len(trimmed)-1]
	val, err := strconv.ParseUint(numStr, 10, 64)
	if err != nil {
		return 0, InvalidInput(fmt.Sprintf("invalid duration '%s' (expected e.g. 30s, 15m, 12h, 2d)", raw))
	}
	var mult uint64
	switch unit {
	case 's', 'S':
		mult = 1
	case 'm', 'M':
		mult = 60
	case 'h', 'H':
		mult = 3600
	case 'd', 'D':
		mult = 86400
	default:
		return 0, InvalidInput(fmt.Sprintf("invalid duration unit in '%s' (use s, m, h, or d)", raw))
	}
	if val == 0 {
		return 0, InvalidInput(fmt.Sprintf("duration '%s' must be greater than zero", raw))
	}
	if val > MaxDurationSecs/mult {
		return 0, InvalidInput(fmt.Sprintf("duration '%s' exceeds maximum supported range", raw))
	}
	return val * mult, nil
}

const (
	maxSafeDurationSecs = uint64(math.MaxInt64 / int64(time.Second))
	maxSafeDurationMins = uint64(math.MaxInt64 / int64(time.Minute))
)

// SafeSecondsDuration converts an unsigned second count to time.Duration, clamping at math.MaxInt64.
func SafeSecondsDuration(secs uint64) time.Duration {
	if secs >= maxSafeDurationSecs {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(int64(secs)) * time.Second
}

// SafeMinutesDuration converts an unsigned minute count to time.Duration, clamping at math.MaxInt64.
func SafeMinutesDuration(mins uint64) time.Duration {
	if mins >= maxSafeDurationMins {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(int64(mins)) * time.Minute
}

// ParseRelativeOrRFC3339Time parses RFC3339 or "+30m"/"30m" offset from now.
func ParseRelativeOrRFC3339Time(raw string, now time.Time) (Timestamp, error) {
	trimmed := strings.TrimSpace(raw)
	if rest, ok := strings.CutPrefix(trimmed, "+"); ok {
		secs, err := ParseDurationSecs(rest)
		if err != nil {
			return Timestamp{}, err
		}
		return NewTimestamp(now.UTC().Add(SafeSecondsDuration(secs))), nil
	}
	if ts, err := ParseTimestamp(trimmed); err == nil {
		return ts, nil
	}
	if secs, err := ParseDurationSecs(trimmed); err == nil {
		return NewTimestamp(now.UTC().Add(SafeSecondsDuration(secs))), nil
	}
	return Timestamp{}, InvalidInput(fmt.Sprintf("invalid timestamp or offset '%s' (expected RFC3339 or +30m)", raw))
}

type ChangeScope string

const (
	ScopeAgents  ChangeScope = "agents"
	ScopeThreads ChangeScope = "threads"
	ScopeMemory  ChangeScope = "memory"
	ScopeHealth  ChangeScope = "health"
)

type DomainEventType string

const (
	DomainSessionUpdated      DomainEventType = "session_updated"
	DomainSessionOutput       DomainEventType = "session_output"
	DomainQuestionCreated     DomainEventType = "question_created"
	DomainQuestionAnswered    DomainEventType = "question_answered"
	DomainNotificationCreated DomainEventType = "notification_created"
	DomainMetricRecorded      DomainEventType = "metric_recorded"
	DomainChanged             DomainEventType = "changed"
)

// DomainEvent is the internal broadcast event emitted by Daemon after committing state.
// Transports project this into internal/api.LiveEvent so internal fields never leak onto the wire.
type DomainEvent struct {
	Type         DomainEventType
	SessionID    SessionID
	AgentID      AgentID
	Status       SessionStatus
	Event        *SessionEventKind
	Question     *QuestionRecord
	QuestionID   QuestionID
	Answer       string
	Notification *NotificationRecord
	Metric       *MetricPoint
	Scope        ChangeScope
}
