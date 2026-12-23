package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/ipc"
)

func newSummaryCmd(client *ipc.Client) *cobra.Command {
	cmd := &cobra.Command{Use: "summary", Short: "Read or write the daily summary from Ops"}
	var asJSON bool
	show := &cobra.Command{
		Use: "show", Short: "Show the latest summary", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var s *fleet.DailySummary
			if err := client.Get(cmdCtx(cmd), "/api/summary", &s); err != nil {
				return err
			}
			if s != nil && !ipc.IsAgentEnv() {
				// Reading it here counts, so Fleet doesn't send it as well.
				var discard map[string]string
				if err := client.Post(cmdCtx(cmd), "/api/summary/"+enc(s.Day)+"/seen", struct{}{}, &discard); err != nil {
					return err
				}
			}
			if asJSON {
				return printJSON(s)
			}
			if s == nil {
				fmt.Println("Ops hasn't written a summary yet.")
				return nil
			}
			fmt.Printf("%s\n\n%s\n", s.Day, s.Body)
			return nil
		},
	}
	show.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	var useStdin bool
	write := &cobra.Command{
		Use: "write [text]", Short: "Save today's summary (Ops only)", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			source := bodyFromArg
			if useStdin {
				source = bodyFromStdin
			}
			body, err := resolveBodyInput(args, source, cmd.InOrStdin(), "summary")
			if err != nil {
				return err
			}
			var s fleet.DailySummary
			if err := client.Post(cmdCtx(cmd), "/api/summary", api.WriteSummaryRequest{Body: body}, &s); err != nil {
				return err
			}
			fmt.Printf("saved the summary for %s\n", s.Day)
			return nil
		},
	}
	write.Flags().BoolVar(&useStdin, "stdin", false, "Read the summary from stdin")
	cmd.AddCommand(show, write)
	return cmd
}
