package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/ipc"
	"github.com/spf13/cobra"
)

type exitCodeError struct {
	code int
}

func (e exitCodeError) Error() string {
	return fmt.Sprintf("exit %d", e.code)
}

func main() {
	initLogging()
	paths, err := fleet.ResolvePaths()
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet error: %v\n", err)
		os.Exit(1)
	}
	code, err := executeArgs(os.Args[1:], paths)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet error: %v\n", err)
		os.Exit(1)
	}
	if code != 0 {
		os.Exit(code)
	}
}

func initLogging() {
	level := slog.LevelInfo
	raw := strings.TrimSpace(os.Getenv("FLEET_LOG"))
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("RUST_LOG"))
	}
	switch strings.ToLower(raw) {
	case "debug", "trace":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	handler := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})
	slog.SetDefault(slog.New(handler))
}

func executeArgs(rawArgs []string, paths fleet.Paths) (int, error) {
	root := newRootCommand(paths)
	root.SetArgs(normalizeArgs(rawArgs))
	err := root.Execute()
	if err == nil {
		return 0, nil
	}
	var ec exitCodeError
	if errors.As(err, &ec) {
		return ec.code, nil
	}
	return 1, err
}

func newRootCommand(paths fleet.Paths) *cobra.Command {
	client := ipc.FromEnv(paths)
	root := &cobra.Command{
		Use:           "fleet",
		Short:         "Local harness-agnostic agent daemon and CLI",
		Version:       fleet.Version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&client.Rationale, "why", "", "Rationale for an Ops action")
	root.SetVersionTemplate("fleet {{.Version}}\n")

	root.AddCommand(
		newDaemonCmd(paths),
		newStatusCmd(client),
		newNotificationsCmd(client),
		newOpenCmd(client, paths),
		newTUICmd(client),
		newInstallCmd(paths),
		newRestartCmd(paths),
		newUninstallCmd(paths),
		newSkillsCmd(),
		newDoctorCmd(paths),
		newAgentCmd(client),
		newRoutineCmd(client),
		newRunCmd(client),
		newPauseCmd(client),
		newUnpauseCmd(client),
		newMessageCmd(client),
		newThreadCmd(client),
		newOpsCmd(client),
		newSummaryCmd(client),
		newSpendCmd(client),
		newSessionsCmd(client),
		newLogsCmd(client),
		newResumeCmd(client),
		newAttachCmd(client),
		newCancelCmd(client),
		newRateCmd(client),
		newAskCmd(client),
		newNotifyCmd(client),
		newAnswerCmd(client),
		newQuestionsCmd(client),
		newMemoryCmd(client),
		newMetricCmd(client),
		newArtifactCmd(client), newReportCmd(client), newWorkCmd(client),
		newScheduleCmd(client),
		newSecretCmd(paths),
		newTelegramCmd(paths),
	)
	return root
}

func requireOperatorLocal() error {
	if ipc.IsAgentEnv() {
		return errors.New("this command is operator-only and cannot be executed from inside an active agent session")
	}
	return nil
}

// normalizeArgs bridges two clap behaviors into Cobra/pflag:
//  1. Optional-value flags (`--agent`, `--job`, `--daily`) on `memory show` and `memory append`:
//     pflag requires `--flag=value` when NoOptDefVal is set, so we normalize `--flag val` into `--flag=val`
//     without stealing the required `<note>` positional of `memory append`.
//  2. Negative integer rating arguments (`fleet rate <id> -1 [--note ...]`), which pflag would otherwise
//     reject as an unknown shorthand flag `-1`.
func normalizeArgs(args []string) []string {
	if len(args) == 0 {
		return args
	}
	if args[0] == "memory" && len(args) >= 2 {
		switch args[1] {
		case "show", "write":
			return append([]string{"memory", args[1]}, normalizeOptionalFlags(args[2:], 0, map[string]bool{
				"--agent": true,
				"--job":   true,
			})...)
		case "append":
			return append([]string{"memory", "append"}, normalizeOptionalFlags(args[2:], 1, map[string]bool{
				"--agent": true,
				"--job":   true,
				"--daily": true,
			})...)
		}
	}
	if args[0] == "rate" && len(args) >= 2 {
		return append([]string{"rate"}, normalizeRateArgs(args[1:])...)
	}
	return args
}

func normalizeOptionalFlags(subArgs []string, requiredPositionals int, optFlags map[string]bool) []string {
	// Count non-flag tokens (everything before "--" that does not start with "-").
	nonFlagCount := 0
	for _, tok := range subArgs {
		if tok == "--" {
			break
		}
		if !strings.HasPrefix(tok, "-") {
			nonFlagCount++
		}
	}
	out := make([]string, 0, len(subArgs))
	for i := 0; i < len(subArgs); i++ {
		tok := subArgs[i]
		if tok == "--" {
			out = append(out, subArgs[i:]...)
			break
		}
		if optFlags[tok] && i+1 < len(subArgs) && !strings.HasPrefix(subArgs[i+1], "-") && nonFlagCount > requiredPositionals {
			out = append(out, tok+"="+subArgs[i+1])
			nonFlagCount--
			i++
			continue
		}
		out = append(out, tok)
	}
	return out
}

func normalizeRateArgs(subArgs []string) []string {
	var flags []string
	var positionals []string
	afterDash := false
	for i := 0; i < len(subArgs); i++ {
		tok := subArgs[i]
		if afterDash {
			positionals = append(positionals, tok)
			continue
		}
		if tok == "--" {
			afterDash = true
			continue
		}
		if tok == "--note" && i+1 < len(subArgs) {
			flags = append(flags, tok, subArgs[i+1])
			i++
			continue
		}
		if strings.HasPrefix(tok, "--note=") || tok == "-h" || tok == "--help" {
			flags = append(flags, tok)
			continue
		}
		if isSignedIntToken(tok) || !strings.HasPrefix(tok, "-") {
			positionals = append(positionals, tok)
			continue
		}
		flags = append(flags, tok)
	}
	hasNeg := false
	for _, p := range positionals {
		if strings.HasPrefix(p, "-") {
			hasNeg = true
			break
		}
	}
	if !hasNeg {
		return subArgs
	}
	out := make([]string, 0, len(flags)+1+len(positionals))
	out = append(out, flags...)
	out = append(out, "--")
	out = append(out, positionals...)
	return out
}

func isSignedIntToken(tok string) bool {
	if len(tok) < 2 || tok[0] != '-' {
		return false
	}
	_, err := strconv.Atoi(tok)
	return err == nil
}

func newDaemonCmd(paths fleet.Paths) *cobra.Command {
	return &cobra.Command{
		Use:   "daemon",
		Short: "Run the foreground daemon (admin.sock, agent.sock, web dashboard, scheduler, Telegram)",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			return runDaemonForever(paths)
		},
	}
}

func newInstallCmd(paths fleet.Paths) *cobra.Command {
	var noService bool
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Install binary, skills, PATH config, and macOS LaunchAgent",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			svcMode := installWithLaunchAgent
			if noService {
				svcMode = installSkipLaunchAgent
			}
			return runInstall(cmd.Context(), paths, svcMode)
		},
	}
	cmd.Flags().BoolVar(&noService, "no-service", false, "Skip loading the macOS LaunchAgent")
	return cmd
}

func newRestartCmd(paths fleet.Paths) *cobra.Command {
	return &cobra.Command{
		Use:   "restart",
		Short: "Restart the macOS LaunchAgent and wait until ready",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			return runRestart(cmd.Context(), paths)
		},
	}
}

func newUninstallCmd(paths fleet.Paths) *cobra.Command {
	var purge bool
	cmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Uninstall LaunchAgent, skills, binary, and optionally purge $FLEET_HOME",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			cleanup := uninstallKeepData
			if purge {
				cleanup = uninstallPurgeData
			}
			return runUninstall(cmd.Context(), paths, cleanup)
		},
	}
	cmd.Flags().BoolVar(&purge, "purge", false, "Delete $FLEET_HOME data directory")
	return cmd
}

func newSkillsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "skills",
		Short: "Reinstall/sync embedded agent skills into local skill directories",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if err := requireOperatorLocal(); err != nil {
				return err
			}
			home, err := os.UserHomeDir()
			if err != nil {
				return fmt.Errorf("could not resolve home directory: %w", err)
			}
			for _, dir := range detectSkillDirs(home) {
				added, err := installSkillsInto(dir)
				if err != nil {
					return err
				}
				fmt.Printf("Synced skills (%s) into %s\n", strings.Join(added, ", "), dir)
			}
			return nil
		},
	}
}

func newDoctorCmd(paths fleet.Paths) *cobra.Command {
	var verbose, asJSON bool
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check local install, skills, daemon PATH, harnesses, and hallpass",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			verbosity := doctorSummary
			if verbose {
				verbosity = doctorVerbose
			}
			items, err := runDoctor(ctx, paths, verbosity)
			if err != nil {
				return err
			}
			allOK := true
			for _, it := range items {
				if !it.OK {
					allOK = false
				}
			}
			if asJSON {
				if err := printJSON(items); err != nil {
					return err
				}
			} else {
				for _, it := range items {
					mark := "ok"
					if !it.OK {
						mark = "FAIL"
					}
					fmt.Printf("[%-4s] %-24s %s\n", mark, it.Name, it.Detail)
				}
			}
			if !allOK {
				return exitCodeError{code: 1}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&verbose, "verbose", false, "Print full daemon PATH")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}
