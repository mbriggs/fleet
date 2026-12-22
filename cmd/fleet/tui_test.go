package main

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/mbriggs/fleet/internal/fleet"
)

type terminalOutput struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (o *terminalOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(p)
}

func (o *terminalOutput) waitFor(t *testing.T, want string) {
	t.Helper()
	// Shorter than the poll interval, so later questions must arrive as live events.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		o.mu.Lock()
		seen := strings.Contains(ansi.Strip(o.buf.String()), want)
		o.mu.Unlock()
		if seen {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("terminal never showed %q", want)
}

func TestTUIAnswersLiveQuestions(t *testing.T) {
	h := startLiveTestHarness(t)
	ctx := t.Context()
	input, keys := io.Pipe()
	output := &terminalOutput{}
	done := make(chan error, 1)
	go func() {
		done <- runTUI(ctx, h.adminClient, tea.WithInput(input), tea.WithOutput(output),
			tea.WithWindowSize(120, 30), tea.WithoutSignals())
	}()
	output.waitFor(t, "live")

	for _, step := range []struct{ body, keys, want string }{
		{"Shipquestion?", "2\r", "Later"},
		{"Whichbranch?", "rmain\r", "main"},
	} {
		answer := make(chan fleet.AskOutcome, 1)
		go func() {
			wait := uint64(20)
			out, err := h.daemon.Ask(context.WithoutCancel(ctx), fleet.OperatorCaller(), step.body, []string{"Now", "Later"}, &wait)
			if err != nil {
				t.Errorf("Ask: %v", err)
			}
			answer <- out
		}()
		output.waitFor(t, step.body)
		for _, k := range step.keys {
			if _, err := io.WriteString(keys, string(k)); err != nil {
				t.Fatal(err)
			}
		}
		if out := <-answer; out.Answer == nil || *out.Answer != step.want {
			t.Fatalf("%s: outcome=%+v, want %q", step.body, out, step.want)
		}
	}

	go func() {
		// The first press only warns if the last answer is still on its way.
		_, _ = io.WriteString(keys, "\x03")
		_, _ = io.WriteString(keys, "\x03")
	}()
	defer func() { _ = input.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("fleet tui did not quit")
	}
}
