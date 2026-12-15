//go:build darwin

package daemon

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode"

	"github.com/mbriggs/fleet/internal/fleet"
)

const (
	osascriptTimeout = 5 * time.Second
	maxNotifTitle    = 100
	maxNotifBody     = 256
)

var runMacOSNotificationScript = executeMacOSNotificationScript

// SendMacOSNotification displays a best-effort native macOS Notification Center banner.
func SendMacOSNotification(ctx context.Context, title, body string) {
	script := buildMacOSNotificationScript(title, body)
	if shouldSkipMacOSNotification() {
		return
	}
	runMacOSNotificationScript(ctx, script)
}

func shouldSkipMacOSNotification() bool {
	return os.Getenv("FLEET_DISABLE_MACOS_NOTIFICATIONS") == "1"
}

func buildMacOSNotificationScript(title, body string) string {
	clippedTitle := fleet.ClipChars(title, maxNotifTitle)
	clippedBody := fleet.ClipChars(body, maxNotifBody)
	return `display notification "` + escapeAppleScript(clippedBody) + `" with title "` + escapeAppleScript(clippedTitle) + `"`
}

func executeMacOSNotificationScript(ctx context.Context, script string) {
	tctx, cancel := context.WithTimeout(ctx, osascriptTimeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, "/usr/bin/osascript", "-e", script)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		slog.Debug("osascript notification failed", "stderr", strings.TrimSpace(stderr.String()), "error", err)
	}
}

func escapeAppleScript(input string) string {
	var out strings.Builder
	out.Grow(len(input))
	for _, r := range input {
		switch {
		case r == '\\':
			out.WriteString(`\\`)
		case r == '"':
			out.WriteString(`\"`)
		case r == '\r' || r == '\n':
			out.WriteByte(' ')
		case unicode.IsControl(r):
		default:
			out.WriteRune(r)
		}
	}
	return out.String()
}
