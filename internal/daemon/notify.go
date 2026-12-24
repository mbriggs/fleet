package daemon

import (
	"context"
	"fmt"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/store"
)

func (d *Daemon) sendNotificationInternal(
	ctx context.Context,
	sessionID *fleet.SessionID,
	agentID *fleet.AgentID,
	source fleet.NotificationSource,
	body string,
) (fleet.NotificationID, error) {
	notif, err := d.db.CreateNotification(ctx, newNotification(sessionID, agentID, source, body))
	if err != nil {
		return "", err
	}
	d.announceNotification(ctx, notif)
	return notif.ID, nil
}

func newNotification(sessionID *fleet.SessionID, agentID *fleet.AgentID, source fleet.NotificationSource, body string) store.NewNotification {
	return store.NewNotification{ID: fleet.NewNotificationID(), SessionID: sessionID, AgentID: agentID, Source: source, Body: body}
}

// announceNotification tells the apps about a saved notification, and shows it on this Mac if Fleet does that itself.
func (d *Daemon) announceNotification(ctx context.Context, notif fleet.NotificationRecord) {
	d.alert(ctx, "fleet", notif.AgentID, notif.Body)
	d.emit(fleet.DomainEvent{Type: fleet.DomainNotificationCreated, Notification: &notif})
}

// alert shows a macOS notification. By default the Mac app does that, so it's off here.
func (d *Daemon) alert(ctx context.Context, title string, agentID *fleet.AgentID, body string) {
	if !d.Config().MacOSNotifications {
		return
	}
	if agentID != nil {
		title = fmt.Sprintf("fleet · %s", *agentID)
	}
	SendMacOSNotification(ctx, title, body)
}
