//go:build !darwin

package daemon

import "context"

func SendMacOSNotification(_ context.Context, _, _ string) {}
