package main

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strconv"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/ipc"
)

func newSpendCmd(client *ipc.Client) *cobra.Command {
	var days int
	var asJSON bool
	cmd := &cobra.Command{
		Use: "spend", Short: "Show the tokens and cost of recent runs, by agent and routine", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var s fleet.Spend
			if err := client.Get(cmdCtx(cmd), "/api/spend?days="+strconv.Itoa(days), &s); err != nil {
				return err
			}
			if asJSON {
				return printJSON(s)
			}
			return printSpend(cmd.OutOrStdout(), s.Rows)
		},
	}
	cmd.Flags().IntVar(&days, "days", 7, "Days to add up, counting today")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func printSpend(out io.Writer, rows []fleet.SpendRow) error {
	if len(rows) == 0 {
		_, err := fmt.Fprintln(out, "No run has used any tokens in that time.")
		return err
	}
	total := fleet.SpendRow{AgentID: "total"}
	by := map[[2]string]*fleet.SpendRow{}
	for _, r := range rows {
		key := [2]string{r.AgentID, r.RoutineID}
		if by[key] == nil {
			by[key] = &fleet.SpendRow{AgentID: r.AgentID, RoutineID: r.RoutineID}
		}
		for _, sum := range []*fleet.SpendRow{by[key], &total} {
			sum.Runs += r.Runs
			sum.UnpricedRuns += r.UnpricedRuns
			sum.InputTokens += r.InputTokens
			sum.OutputTokens += r.OutputTokens
			sum.CostUSD += r.CostUSD
		}
	}
	all := make([]*fleet.SpendRow, 0, len(by)+1)
	for _, r := range by {
		all = append(all, r)
	}
	slices.SortFunc(all, func(a, b *fleet.SpendRow) int {
		return cmp.Or(cmp.Compare(b.CostUSD, a.CostUSD), cmp.Compare(b.InputTokens, a.InputTokens), cmp.Compare(a.AgentID+"/"+a.RoutineID, b.AgentID+"/"+b.RoutineID))
	})
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "AGENT\tROUTINE\tRUNS\tTOKENS IN\tTOKENS OUT\tCOST\tRUNS WITHOUT A COST")
	for _, r := range append(all, &total) {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%d\t$%.2f\t%d\n", r.AgentID, cmp.Or(r.RoutineID, "-"), r.Runs, r.InputTokens, r.OutputTokens, r.CostUSD, r.UnpricedRuns)
	}
	return w.Flush()
}
