//go:build darwin

package daemon

import (
	"bytes"
	"context"
	"log/slog"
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

// SendMacOSNotification displays a best-effort native macOS Notification Center banner.
func SendMacOSNotification(ctx context.Context, title, body string) {
	clippedTitle := fleet.ClipChars(title, maxNotifTitle)
	clippedBody := fleet.ClipChars(body, maxNotifBody)
	script := `display notification "` + escapeAppleScript(clippedBody) + `" with title "` + escapeAppleScript(clippedTitle) + `"`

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
