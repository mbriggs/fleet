package api

import (
	"encoding/json"

	"github.com/mbriggs/fleet/internal/fleet"
)

// MarshalLiveEvent projects an internal fleet.DomainEvent into the exact allow-listed JSON
// schema expected by /api/live WebSocket clients, stripping internal fields like external_id.
func MarshalLiveEvent(ev fleet.DomainEvent) ([]byte, error) {
	switch ev.Type {
	case fleet.DomainSessionUpdated:
		return json.Marshal(struct {
			Type      fleet.DomainEventType `json:"type"`
			SessionID fleet.SessionID       `json:"session_id"`
			AgentID   fleet.AgentID         `json:"agent_id"`
			Status    fleet.SessionStatus   `json:"status"`
		}{
			Type:      ev.Type,
			SessionID: ev.SessionID,
			AgentID:   ev.AgentID,
			Status:    ev.Status,
		})
	case fleet.DomainSessionOutput:
		return json.Marshal(struct {
			Type      fleet.DomainEventType   `json:"type"`
			SessionID fleet.SessionID         `json:"session_id"`
			AgentID   fleet.AgentID           `json:"agent_id"`
			Event     *fleet.SessionEventKind `json:"event"`
		}{
			Type:      ev.Type,
			SessionID: ev.SessionID,
			AgentID:   ev.AgentID,
			Event:     ev.Event,
		})
	case fleet.DomainQuestionCreated:
		var q *QuestionDTO
		if ev.Question != nil {
			dto := ToQuestionDTO(*ev.Question)
			q = &dto
		}
		return json.Marshal(struct {
			Type     fleet.DomainEventType `json:"type"`
			Question *QuestionDTO          `json:"question"`
		}{
			Type:     ev.Type,
			Question: q,
		})
	case fleet.DomainQuestionAnswered:
		return json.Marshal(struct {
			Type       fleet.DomainEventType `json:"type"`
			QuestionID fleet.QuestionID      `json:"question_id"`
			Answer     string                `json:"answer"`
		}{
			Type:       ev.Type,
			QuestionID: ev.QuestionID,
			Answer:     ev.Answer,
		})
	case fleet.DomainNotificationCreated:
		var n *NotificationDTO
		if ev.Notification != nil {
			dto := ToNotificationDTO(*ev.Notification)
			n = &dto
		}
		return json.Marshal(struct {
			Type         fleet.DomainEventType `json:"type"`
			Notification *NotificationDTO      `json:"notification"`
		}{
			Type:         ev.Type,
			Notification: n,
		})
	case fleet.DomainMetricRecorded:
		return json.Marshal(struct {
			Type   fleet.DomainEventType `json:"type"`
			Metric *fleet.MetricPoint    `json:"metric"`
		}{
			Type:   ev.Type,
			Metric: ev.Metric,
		})
	default:
		return json.Marshal(struct {
			Type  fleet.DomainEventType `json:"type"`
			Scope fleet.ChangeScope     `json:"scope"`
		}{
			Type:  fleet.DomainChanged,
			Scope: ev.Scope,
		})
	}
}
