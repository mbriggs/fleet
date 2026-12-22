package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/ipc"
	"github.com/mbriggs/fleet/internal/store"
)

const noOptSentinel = "__fleet_no_opt__"

func enc(s string) string {
	return url.PathEscape(s)
}

func encQuery(s string) string {
	return url.QueryEscape(s)
}

func printJSON(val any) error {
	raw, err := json.MarshalIndent(val, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(raw))
	return nil
}

func cmdCtx(cmd *cobra.Command) context.Context {
	if cmd != nil && cmd.Context() != nil {
		return cmd.Context()
	}
	return context.Background()
}

func bindAgentAndJobFlag(cmd *cobra.Command, dst *string, usage string) {
	cmd.Flags().StringVar(dst, "agent", "", usage)
	cmd.Flags().StringVar(dst, "job", "", usage)
	_ = cmd.Flags().MarkHidden("job")
}

func newStatusCmd(client *ipc.Client) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show daemon status, dashboard URL, and active counts",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var h api.HealthResponse
			if err := client.Get(cmdCtx(cmd), "/api/health", &h); err != nil {
				return err
			}
			if asJSON {
				return printJSON(h)
			}
			fmt.Printf("fleet v%s (running · uptime %s)\n", h.Version, formatUptime(h.UptimeSecs))
			fmt.Printf("  dashboard:  %s\n", h.DashboardURL)
			fmt.Printf("  agents:     %d\n", h.AgentsCount)
			fmt.Printf("  running:    %d\n", h.RunningSessions)
			fmt.Printf("  parked:     %d\n", h.ParkedSessions)
			fmt.Printf("  questions:  %d\n", h.PendingQuestions)
			fmt.Printf("  telegram:   %s\n", formatTelegramHealth(h.Telegram))
			if h.TrippedCircuits > 0 || h.FailedNotifications > 0 {
				fmt.Printf("  alerts:     %d tripped · %d failed deliver(ies)\n", h.TrippedCircuits, h.FailedNotifications)
			}
			if h.OpsWatchdog != nil && h.OpsWatchdog.ConsecutiveAlerts > 0 {
				reason := "ops overdue"
				if h.OpsWatchdog.LastReason != nil && *h.OpsWatchdog.LastReason != "" {
					reason = *h.OpsWatchdog.LastReason
				}
				fmt.Printf("  watchdog:   ALERT #%d (%s)\n", h.OpsWatchdog.ConsecutiveAlerts, reason)
			}
			for _, c := range h.OpsChecks {
				fmt.Printf("  ops check:  %s\n", c.Detail)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func formatUptime(secs uint64) string {
	switch {
	case secs < 60:
		return fmt.Sprintf("%ds", secs)
	case secs < 3600:
		return fmt.Sprintf("%dm", secs/60)
	case secs < 86400:
		return fmt.Sprintf("%dh %dm", secs/3600, (secs%3600)/60)
	default:
		return fmt.Sprintf("%dd %dh", secs/86400, (secs%86400)/3600)
	}
}

func formatTelegramHealth(tg fleet.TelegramHealthState) string {
	switch tg.State {
	case "disabled", "":
		return "disabled"
	case "connected":
		if tg.FailedDeliveries == 0 {
			return "connected"
		}
		return fmt.Sprintf("connected (%d failed deliver(ies))", tg.FailedDeliveries)
	case "degraded":
		return fmt.Sprintf("DEGRADED (%d failed): %s", tg.FailedDeliveries, tg.LastError)
	default:
		return string(tg.State)
	}
}

func newNotificationsCmd(client *ipc.Client) *cobra.Command {
	var agent, since string
	var limit int
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "notifications",
		Short: "List persisted notifications (deterministic daemon alerts and agent notices)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			parts := []string{fmt.Sprintf("limit=%d", limit)}
			if agent != "" {
				parts = append(parts, "agent="+encQuery(agent))
			}
			if since != "" {
				ts, err := parseSinceParam(since, time.Now().UTC())
				if err != nil {
					return err
				}
				parts = append(parts, "since="+encQuery(ts.Format(time.RFC3339)))
			}
			var items []api.NotificationDTO
			if err := client.Get(cmdCtx(cmd), "/api/notifications?"+strings.Join(parts, "&"), &items); err != nil {
				return err
			}
			if asJSON {
				return printJSON(items)
			}
			if len(items) == 0 {
				fmt.Println("No notifications.")
				return nil
			}
			for _, n := range items {
				who := "fleet"
				if n.AgentID != nil {
					who = n.AgentID.String()
				}
				errTag := ""
				if n.DeliveryError != nil && *n.DeliveryError != "" {
					errTag = " (" + *n.DeliveryError + ")"
				}
				fmt.Printf("%s  %-8s  %-10s  %-12s  %s%s\n",
					n.CreatedAt.Time.UTC().Format("2006-01-02 15:04"),
					n.Source,
					n.DeliveryStatus,
					who,
					strings.ReplaceAll(n.Body, "\n", " "),
					errTag,
				)
			}
			return nil
		},
	}
	bindAgentAndJobFlag(cmd, &agent, "Filter by agent name")
	cmd.Flags().StringVar(&since, "since", "", "RFC3339 timestamp or duration (e.g. 24h)")
	cmd.Flags().IntVar(&limit, "limit", 30, "Maximum notifications to show")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func parseSinceParam(raw string, now time.Time) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if parsed, err := fleet.ParseTimestamp(trimmed); err == nil {
		return parsed.Time.UTC(), nil
	}
	secs, err := fleet.ParseDurationSecs(trimmed)
	if err != nil {
		return time.Time{}, err
	}
	if secs > uint64(100*365*86400) {
		return time.Time{}, fmt.Errorf("duration '%s' is out of range", raw)
	}
	return now.UTC().Add(-time.Duration(secs) * time.Second), nil
}

func newOpenCmd(client *ipc.Client, paths fleet.Paths) *cobra.Command {
	var remote bool
	cmd := &cobra.Command{
		Use:   "open",
		Short: "Open the authenticated web dashboard in the default browser",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			if remote {
				loginURL, err := buildRemoteLoginURL(cmdCtx(cmd), client, paths)
				if err != nil {
					return err
				}
				fmt.Println(loginURL)
				return nil
			}
			dashURL, err := buildAuthenticatedDashboardURL(cmdCtx(cmd), client, paths)
			if err != nil {
				return err
			}
			if runtime.GOOS == "darwin" {
				if err := exec.CommandContext(cmdCtx(cmd), "/usr/bin/open", dashURL).Run(); err != nil {
					return fmt.Errorf("failed to launch default browser for fleet dashboard: %w", err)
				}
			} else {
				fmt.Println(dashURL)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&remote, "remote", false, "Print a login link for the first allowed_hosts name (one use, expires in 30 seconds)")
	return cmd
}

// buildRemoteLoginURL never falls back to web.token, which would outlive the link.
func buildRemoteLoginURL(ctx context.Context, client *ipc.Client, paths fleet.Paths) (string, error) {
	cfg, err := store.LoadConfig(paths.ConfigFile)
	if err != nil {
		return "", err
	}
	if len(cfg.AllowedHosts) == 0 {
		return "", fmt.Errorf("set allowed_hosts in %s to this Mac's HTTPS proxy name, then run `fleet restart`", paths.ConfigFile)
	}
	var resp api.AuthNonceResponse
	if err := client.PostEmpty(ctx, "/api/auth/nonce", &resp); err != nil {
		return "", err
	}
	if resp.Nonce == "" {
		return "", errors.New("daemon returned an empty login nonce")
	}
	return "https://" + cfg.AllowedHosts[0] + "/auth?nonce=" + encQuery(resp.Nonce), nil
}

func buildAuthenticatedDashboardURL(ctx context.Context, client *ipc.Client, paths fleet.Paths) (string, error) {
	cfg, err := store.LoadConfig(paths.ConfigFile)
	if err != nil {
		return "", err
	}
	if err := cfg.ValidateBindHost(); err != nil {
		return "", err
	}
	if !fleet.IsLoopbackHost(cfg.BindHost) {
		return "", fmt.Errorf("refusing to open plaintext HTTP auth URL for non-loopback bind_host '%s'", cfg.BindHost)
	}
	port := paths.EffectivePort(cfg)
	urlHost := fleet.FormatURLHost(cfg.BindHost)

	var nonceResp api.AuthNonceResponse
	if err := client.PostEmpty(ctx, "/api/auth/nonce", &nonceResp); err == nil && nonceResp.Nonce != "" {
		return fmt.Sprintf("http://%s:%d/auth?nonce=%s", urlHost, port, encQuery(nonceResp.Nonce)), nil
	}
	token, err := store.LoadOrCreateWebToken(paths.WebTokenPath)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("http://%s:%d/auth?token=%s", urlHost, port, encQuery(token)), nil
}

func newSecretCmd(paths fleet.Paths) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "secret",
		Short: "Manage local secrets (secrets.toml + macOS Keychain sync)",
	}
	cmd.AddCommand(
		newSecretListCmd(paths),
		newSecretSetCmd(paths),
		newSecretDeleteCmd(paths),
		newSecretSyncCmd(paths),
	)
	return cmd
}

func newSecretListCmd(paths fleet.Paths) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List secret keys",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			secrets, err := store.LoadSecrets(paths.SecretsFile)
			if err != nil {
				return err
			}
			keys := make([]string, 0, len(secrets.Values))
			for k := range secrets.Values {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				fmt.Println(k)
			}
			return nil
		},
	}
}

func newSecretSetCmd(paths fleet.Paths) *cobra.Command {
	var useStdin bool
	cmd := &cobra.Command{
		Use:   "set <key> [value]",
		Short: "Save a secret in secrets.toml",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(_ *cobra.Command, args []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			var val string
			var err error
			if useStdin {
				val, err = readSecretStdin("secret value")
				if err != nil {
					return err
				}
			} else if len(args) == 2 {
				val = args[1]
			} else {
				return errors.New("provide secret value as an argument or pass --stdin")
			}
			validKey, err := fleet.ParseSecretKey(args[0])
			if err != nil {
				return err
			}
			secrets, err := store.LoadSecrets(paths.SecretsFile)
			if err != nil {
				return err
			}
			secrets.Values[validKey.String()] = val
			if err := secrets.Save(paths.SecretsFile); err != nil {
				return err
			}
			fmt.Printf("Saved secret '%s'.\n", validKey)
			return nil
		},
	}
	cmd.Flags().BoolVar(&useStdin, "stdin", false, "Read secret value from stdin")
	return cmd
}

func newSecretDeleteCmd(paths fleet.Paths) *cobra.Command {
	return &cobra.Command{
		Use:   "delete <key>",
		Short: "Delete a secret from secrets.toml and macOS Keychain",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			key := args[0]
			secrets, err := store.LoadSecrets(paths.SecretsFile)
			if err != nil {
				return err
			}
			prev, ok := secrets.Values[key]
			if !ok {
				fmt.Printf("Secret '%s' not found.\n", key)
				return nil
			}
			delete(secrets.Values, key)
			if err := secrets.Save(paths.SecretsFile); err != nil {
				return err
			}
			var opRef *string
			if strings.HasPrefix(prev, "op://") {
				opRef = &prev
			}
			secrets.DeleteKeychainEntry(key, opRef)
			fmt.Printf("Deleted secret '%s'.\n", key)
			return nil
		},
	}
}

func newSecretSyncCmd(paths fleet.Paths) *cobra.Command {
	return &cobra.Command{
		Use:   "sync",
		Short: "Mirror op:// secrets from 1Password into macOS Keychain",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			cfg, err := store.LoadConfig(paths.ConfigFile)
			if err != nil {
				return err
			}
			secrets, err := store.LoadSecrets(paths.SecretsFile)
			if err != nil {
				return err
			}
			synced, err := secrets.SyncOpToKeychain(cmdCtx(cmd), cfg.DaemonPath)
			if err != nil {
				return err
			}
			fmt.Printf("Synced %d secret(s) to macOS Keychain.\n", len(synced))
			return nil
		},
	}
}

func newTelegramCmd(paths fleet.Paths) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "telegram",
		Short: "Configure Telegram bot integration",
	}
	cmd.AddCommand(newTelegramSetupCmd(paths), newTelegramDisableCmd(paths))
	return cmd
}

func newTelegramSetupCmd(paths fleet.Paths) *cobra.Command {
	var token string
	var tokenStdin bool
	var userID int64
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Save Telegram bot token and allowlisted numeric user ID",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			resolvedToken := token
			if tokenStdin {
				var err error
				resolvedToken, err = readSecretStdin("Telegram bot token")
				if err != nil {
					return err
				}
			} else if resolvedToken == "" {
				return errors.New("provide Telegram bot token via --token or --token-stdin")
			}
			return telegramSetup(paths, resolvedToken, userID)
		},
	}
	cmd.Flags().StringVar(&token, "token", "", "Telegram bot token")
	cmd.Flags().BoolVar(&tokenStdin, "token-stdin", false, "Read bot token from stdin")
	cmd.Flags().Int64Var(&userID, "user-id", 0, "Allowlisted numeric Telegram user ID")
	_ = cmd.MarkFlagRequired("user-id")
	return cmd
}

func telegramSetup(paths fleet.Paths, token string, userID int64) error {
	if userID <= 0 {
		return errors.New("--user-id must be a positive numeric Telegram user ID")
	}
	cfg, err := store.LoadConfig(paths.ConfigFile)
	if err != nil {
		return err
	}
	secrets, err := store.LoadSecrets(paths.SecretsFile)
	if err != nil {
		return err
	}
	secrets.Values[cfg.Telegram.TokenSecret] = token
	if err := secrets.Save(paths.SecretsFile); err != nil {
		return err
	}
	cfg.Telegram.Enabled = true
	cfg.Telegram.AllowedUserID = &userID
	if err := store.SaveConfig(paths.ConfigFile, cfg); err != nil {
		return err
	}
	fmt.Printf("Configured Telegram bot for user %d. Run `fleet restart` to apply.\n", userID)
	return nil
}

func newTelegramDisableCmd(paths fleet.Paths) *cobra.Command {
	return &cobra.Command{
		Use:   "disable",
		Short: "Disable Telegram bot integration",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			cfg, err := store.LoadConfig(paths.ConfigFile)
			if err != nil {
				return err
			}
			cfg.Telegram.Enabled = false
			if err := store.SaveConfig(paths.ConfigFile, cfg); err != nil {
				return err
			}
			fmt.Println("Disabled Telegram bot. Run `fleet restart` to apply.")
			return nil
		},
	}
}

func optStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func readStdinText(label string, limit int64) (string, error) {
	return readTextFrom(os.Stdin, label, limit)
}

func readTextFrom(r io.Reader, label string, limit int64) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit))
	if err != nil {
		return "", fmt.Errorf("reading %s from stdin: %w", label, err)
	}
	text := string(data)
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("%s read from stdin was empty", label)
	}
	return text, nil
}

func readSecretStdin(label string) (string, error) {
	data, err := io.ReadAll(io.LimitReader(os.Stdin, 64*1024))
	if err != nil {
		return "", fmt.Errorf("reading %s from stdin: %w", label, err)
	}
	trimmed := strings.TrimRight(string(data), "\r\n")
	if trimmed == "" {
		return "", fmt.Errorf("%s read from stdin was empty", label)
	}
	return trimmed, nil
}
