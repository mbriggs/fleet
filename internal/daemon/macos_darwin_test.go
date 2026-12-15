//go:build darwin

package daemon

import (
	"context"
	"testing"
)

func init() {
	// Never pop real macOS Notification Center banners during go test runs.
	runMacOSNotificationScript = func(context.Context, string) {}
}

func TestBuildMacOSNotificationScriptAndDisableEnv(t *testing.T) {
	got := buildMacOSNotificationScript("fleet · ops", "line1\n\"quoted\" \\path\x07")
	want := `display notification "line1 \"quoted\" \\path" with title "fleet · ops"`
	if got != want {
		t.Fatalf("buildMacOSNotificationScript = %q, want %q", got, want)
	}

	if shouldSkipMacOSNotification() {
		t.Fatal("expected macOS notifications enabled when FLEET_DISABLE_MACOS_NOTIFICATIONS is unset")
	}
	t.Setenv("FLEET_DISABLE_MACOS_NOTIFICATIONS", "1")
	if !shouldSkipMacOSNotification() {
		t.Fatal("expected FLEET_DISABLE_MACOS_NOTIFICATIONS=1 to suppress macOS notifications")
	}
	SendMacOSNotification(context.Background(), "title", "body")
}
