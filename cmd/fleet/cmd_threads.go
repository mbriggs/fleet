package main

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/ipc"
	"github.com/spf13/cobra"
)

func newThreadCmd(client *ipc.Client) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "thread",
		Aliases: []string{"threads"},
		Short:   "List, inspect, start, reply to, and resolve threads",
	}
	cmd.AddCommand(
		newReviewCmd(client), newThreadListCmd(client),
		newThreadShowCmd(client),
		newThreadStartCmd(client),
		newThreadReplyCmd(client),
		newThreadResolveCmd(client, fleet.ThreadVerified),
		newThreadResolveCmd(client, fleet.ThreadDismissed),
	)
	return cmd
}

func newThreadListCmd(client *ipc.Client) *cobra.Command {
	var agent, disposition string
	var includeAll, asJSON, needsReview bool
	var limit int
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List threads",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			q := url.Values{}
			if strings.TrimSpace(agent) != "" {
				q.Set("agent", strings.TrimSpace(agent))
			}
			if strings.TrimSpace(disposition) != "" {
				q.Set("disposition", strings.TrimSpace(disposition))
			}
			if needsReview {
				q.Set("needs_review", "true")
			}
			if includeAll {
				q.Set("include_closed", "true")
			}
			if limit > 0 {
				q.Set("limit", strconv.Itoa(limit))
			}
			path := "/api/threads"
			if len(q) > 0 {
				path += "?" + q.Encode()
			}
			var list []fleet.ThreadSummary
			if err := client.Get(cmdCtx(cmd), path, &list); err != nil {
				return err
			}
			if asJSON {
				return printJSON(list)
			}
			if len(list) == 0 {
				fmt.Println("No threads.")
				return nil
			}
			for _, t := range list {
				fmt.Println(formatThreadSummaryLine(t))
			}
			return nil
		},
	}
	bindAgentAndJobFlag(cmd, &agent, "Filter by owning agent")
	cmd.Flags().StringVar(&disposition, "disposition", "", "Filter by disposition (open|blocked|delivered|verified|dismissed)")
	cmd.Flags().BoolVar(&needsReview, "needs-review", false, "Only changed threads awaiting Ops review")
	cmd.Flags().BoolVar(&includeAll, "all", false, "Include verified and dismissed threads")
	cmd.Flags().IntVar(&limit, "limit", 100, "Maximum threads to list")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func formatThreadSummaryLine(t fleet.ThreadSummary) string {
	ref := t.ID.Short()
	if t.Key != nil && *t.Key != "" {
		ref = fmt.Sprintf("%s:%s", t.AgentID, *t.Key)
	}
	var flags []string
	flags = append(flags, string(t.Disposition))
	if t.Working {
		flags = append(flags, "working")
	}
	if t.NeedsYou {
		flags = append(flags, "needs-you")
	}
	if t.LastFailed {
		flags = append(flags, "failed")
	}
	return fmt.Sprintf("%s  %-10s  [%s]  %s", ref, t.AgentID, strings.Join(flags, ","), t.Title)
}

func newThreadShowCmd(client *ipc.Client) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "show <ref>",
		Short: "Show a thread and its posts (ID, prefix, or agent:key)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var detail api.ThreadDetailDTO
			if err := client.Get(cmdCtx(cmd), "/api/threads/"+enc(args[0]), &detail); err != nil {
				return err
			}
			if asJSON {
				return printJSON(detail)
			}
			fmt.Println(formatThreadSummaryLine(detail.Thread))
			for _, p := range detail.Posts {
				fmt.Printf("  [%s %s] %s\n", p.AuthorKind, p.CreatedAt.Time.UTC().Format("2006-01-02 15:04"), p.Body)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func newThreadStartCmd(client *ipc.Client) *cobra.Command {
	var key, title, mode string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "start <agent> <message>",
		Short: "Start a new thread for an agent",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			aid, err := fleet.ParseAgentID(args[0])
			if err != nil {
				return err
			}
			var modePtr *fleet.HandoffMode
			if strings.TrimSpace(mode) != "" {
				parsed, err := fleet.ParseHandoffMode(mode)
				if err != nil {
					return err
				}
				modePtr = &parsed
			}
			var keyPtr *string
			if strings.TrimSpace(key) != "" {
				k := strings.TrimSpace(key)
				keyPtr = &k
			}
			var resp api.StartThreadResponse
			if err := client.Post(cmdCtx(cmd), "/api/threads", api.StartThreadRequest{
				AgentID: aid,
				Key:     keyPtr,
				Title:   title,
				Body:    strings.Join(args[1:], " "),
				Mode:    modePtr,
			}, &resp); err != nil {
				return err
			}
			if asJSON {
				return printJSON(resp)
			}
			fmt.Printf("Started thread %s (session %s)\n", resp.Thread.ID, resp.Session.ID)
			return nil
		},
	}
	cmd.Flags().StringVar(&key, "key", "", "Optional stable dedupe slug for this thread")
	cmd.Flags().StringVar(&title, "title", "", "Optional thread title")
	cmd.Flags().StringVar(&mode, "mode", "", "Handoff mode (send|ask|design)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func newThreadReplyCmd(client *ipc.Client) *cobra.Command {
	var mode string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "reply <ref> <message>",
		Short: "Post a reply to a thread and trigger or queue its next turn",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var modePtr *fleet.HandoffMode
			if strings.TrimSpace(mode) != "" {
				parsed, err := fleet.ParseHandoffMode(mode)
				if err != nil {
					return err
				}
				modePtr = &parsed
			}
			var resp api.ReplyThreadResponse
			if err := client.Post(cmdCtx(cmd), "/api/threads/"+enc(args[0])+"/replies", api.ReplyThreadRequest{
				Body: strings.Join(args[1:], " "),
				Mode: modePtr,
			}, &resp); err != nil {
				return err
			}
			if asJSON {
				return printJSON(resp)
			}
			fmt.Printf("Posted reply #%d on %s (session %s)\n", resp.Post.ID, args[0], resp.Session.ID)
			return nil
		},
	}
	cmd.Flags().StringVar(&mode, "mode", "", "Optional handoff mode override (send|ask|design)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func newThreadResolveCmd(client *ipc.Client, disp fleet.ThreadDisposition) *cobra.Command {
	var revision int64
	var asJSON bool
	verb := string(disp)
	switch disp {
	case fleet.ThreadVerified:
		verb = "verify"
	case fleet.ThreadDismissed:
		verb = "dismiss"
	case fleet.ThreadOpen, fleet.ThreadBlocked, fleet.ThreadDelivered:
	}
	cmd := &cobra.Command{
		Use:   verb + " <ref> <reason>",
		Short: fmt.Sprintf("Mark a thread %s with a reason", disp),
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var resp api.ResolveThreadResponse
			if err := client.Post(cmdCtx(cmd), "/api/threads/"+enc(args[0])+"/resolve", api.ResolveThreadRequest{
				Disposition: disp,
				Reason:      strings.Join(args[1:], " "),
				Revision:    revision,
			}, &resp); err != nil {
				return err
			}
			if asJSON {
				return printJSON(resp)
			}
			fmt.Printf("Marked thread %s %s (rev %d)\n", resp.Thread.ID, resp.Thread.Disposition, resp.Thread.Revision)
			return nil
		},
	}
	cmd.Flags().Int64Var(&revision, "revision", 0, "Expected thread revision for optimistic concurrency")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}
