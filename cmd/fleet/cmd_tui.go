package main

import (
	"context"
	"errors"
	"os"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/spf13/cobra"

	"github.com/mbriggs/fleet/internal/ipc"
	"github.com/mbriggs/fleet/internal/tui"
)

const tuiReconnectDelay = 2 * time.Second

func newTUICmd(client *ipc.Client) *cobra.Command {
	return &cobra.Command{
		Use:   "tui",
		Short: "Answer questions and follow threads in the terminal",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			if info, err := os.Stdout.Stat(); err != nil || info.Mode()&os.ModeCharDevice == 0 {
				return errors.New("fleet tui needs a terminal; use `fleet questions` or `fleet thread list` in scripts")
			}
			return runTUI(cmdCtx(cmd), client)
		},
	}
}

func runTUI(parent context.Context, client *ipc.Client, opts ...tea.ProgramOption) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	program := tea.NewProgram(tui.New(ctx, client), opts...)
	go watchDaemon(ctx, client, program)
	_, err := program.Run()
	return err
}

func watchDaemon(ctx context.Context, client *ipc.Client, program *tea.Program) {
	for ctx.Err() == nil {
		err := client.Watch(ctx, func() { program.Send(tui.Changed{}) })
		if ctx.Err() != nil {
			return
		}
		program.Send(tui.Disconnected{Err: err})
		select {
		case <-ctx.Done():
		case <-time.After(tuiReconnectDelay):
		}
	}
}
