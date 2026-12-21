package fleet

import (
	"encoding/json"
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

type TelegramHealthKind string

const (
	TelegramDisabled  TelegramHealthKind = "disabled"
	TelegramConnected TelegramHealthKind = "connected"
	TelegramDegraded  TelegramHealthKind = "degraded"
)

// TelegramHealthState tracks inbound polling and outbound delivery errors independently
// so healthy getUpdates polling cannot mask a broken outbound sendMessage path.
type TelegramHealthState struct {
	State             TelegramHealthKind
	LastPollOKAt      *Timestamp
	LastError         string
	ConsecutiveErrors uint32
	FailedDeliveries  uint64
	PollError         *string
	DeliveryError     *string
}

func TelegramHealthDisabled() TelegramHealthState {
	return TelegramHealthState{State: TelegramDisabled}
}

func TelegramHealthConnected(lastPollOK *Timestamp, failed uint64) TelegramHealthState {
	return TelegramHealthState{
		State:            TelegramConnected,
		LastPollOKAt:     lastPollOK,
		FailedDeliveries: failed,
	}
}

func TelegramHealthInitFailed(errMsg string) TelegramHealthState {
	p := errMsg
	d := errMsg
	return TelegramHealthState{
		State:             TelegramDegraded,
		LastError:         errMsg,
		ConsecutiveErrors: 1,
		PollError:         &p,
		DeliveryError:     &d,
	}
}

func (s TelegramHealthState) IsDegraded() bool {
	return s.State == TelegramDegraded
}

func (s *TelegramHealthState) RecordPollOK(now Timestamp) {
	s.LastPollOKAt = &now
	s.PollError = nil
	if s.DeliveryError != nil {
		s.State = TelegramDegraded
		s.LastError = *s.DeliveryError
		if s.ConsecutiveErrors < 1 {
			s.ConsecutiveErrors = 1
		}
		return
	}
	s.State = TelegramConnected
	s.LastError = ""
	s.ConsecutiveErrors = 0
}

func (s *TelegramHealthState) RecordPollError(errMsg string) {
	e := errMsg
	s.State = TelegramDegraded
	s.LastError = errMsg
	s.PollError = &e
	if s.ConsecutiveErrors < math.MaxUint32 {
		s.ConsecutiveErrors++
	}
}

func (s *TelegramHealthState) RecordDeliveryOK() {
	if s.State != TelegramDegraded {
		return
	}
	s.DeliveryError = nil
	if s.PollError != nil {
		s.LastError = *s.PollError
		if s.ConsecutiveErrors < 1 {
			s.ConsecutiveErrors = 1
		}
		return
	}
	s.State = TelegramConnected
	s.LastError = ""
	s.ConsecutiveErrors = 0
}

func (s *TelegramHealthState) RecordDeliveryFailure(errMsg string) {
	e := errMsg
	s.State = TelegramDegraded
	s.LastError = errMsg
	s.DeliveryError = &e
	if s.ConsecutiveErrors < math.MaxUint32 {
		s.ConsecutiveErrors++
	}
	s.FailedDeliveries++
}

func (s TelegramHealthState) MarshalJSON() ([]byte, error) {
	st := s.State
	if st == "" {
		st = TelegramDisabled
	}
	switch st {
	case TelegramConnected:
		return json.Marshal(struct {
			State            TelegramHealthKind `json:"state"`
			LastPollOKAt     *Timestamp         `json:"last_poll_ok_at"`
			FailedDeliveries uint64             `json:"failed_deliveries"`
		}{st, s.LastPollOKAt, s.FailedDeliveries})
	case TelegramDegraded:
		return json.Marshal(struct {
			State             TelegramHealthKind `json:"state"`
			LastPollOKAt      *Timestamp         `json:"last_poll_ok_at"`
			LastError         string             `json:"last_error"`
			ConsecutiveErrors uint32             `json:"consecutive_errors"`
			FailedDeliveries  uint64             `json:"failed_deliveries"`
			PollError         *string            `json:"poll_error,omitempty"`
			DeliveryError     *string            `json:"delivery_error,omitempty"`
		}{st, s.LastPollOKAt, s.LastError, s.ConsecutiveErrors, s.FailedDeliveries, s.PollError, s.DeliveryError})
	default:
		return json.Marshal(struct {
			State TelegramHealthKind `json:"state"`
		}{TelegramDisabled})
	}
}

func (s *TelegramHealthState) UnmarshalJSON(data []byte) error {
	var raw struct {
		State             TelegramHealthKind `json:"state"`
		LastPollOKAt      *Timestamp         `json:"last_poll_ok_at"`
		LastError         string             `json:"last_error"`
		ConsecutiveErrors uint32             `json:"consecutive_errors"`
		FailedDeliveries  uint64             `json:"failed_deliveries"`
		PollError         *string            `json:"poll_error"`
		DeliveryError     *string            `json:"delivery_error"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.State == "" {
		raw.State = TelegramDisabled
	}
	*s = TelegramHealthState{
		State:             raw.State,
		LastPollOKAt:      raw.LastPollOKAt,
		LastError:         raw.LastError,
		ConsecutiveErrors: raw.ConsecutiveErrors,
		FailedDeliveries:  raw.FailedDeliveries,
		PollError:         raw.PollError,
		DeliveryError:     raw.DeliveryError,
	}
	return nil
}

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
