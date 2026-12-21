package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/telegram"
)

// A Keychain prompt blocks the secret lookup until someone answers it.
func TestDaemonServesAndStopsWhileTelegramSecretsBlock(t *testing.T) {
	t.Setenv("FLEET_DISABLE_MACOS_NOTIFICATIONS", "1")
	h := startLiveTestHarness(t)
	prompt := make(chan struct{})
	defer close(prompt)

	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() {
		runTelegram(ctx, h.daemon, func() *telegram.Client { <-prompt; return nil }, time.Millisecond)
	})

	var health api.HealthResponse
	if err := h.adminClient.GetWithTimeout("/api/health", 2*time.Second, &health); err != nil {
		t.Fatalf("daemon not serving while secrets block: %v", err)
	}
	cancel()
	stopped := make(chan struct{})
	go func() { wg.Wait(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown waited for the blocked secret lookup")
	}
}
