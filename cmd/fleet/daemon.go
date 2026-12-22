package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mbriggs/fleet/internal/daemon"
	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/store"
	"github.com/mbriggs/fleet/internal/telegram"
	"github.com/mbriggs/fleet/internal/web"
)

const shutdownDrainTimeout = 10 * time.Second

type boundListeners struct {
	admin net.Listener
	agent net.Listener
	web   net.Listener
}

func runDaemonForever(paths fleet.Paths) error {
	resolvedPaths, cfg, err := loadDaemonConfig(paths)
	if err != nil {
		return err
	}

	// Resolving Telegram's secrets can wait on 1Password or a Keychain prompt, so do it
	// after the daemon is serving.
	var outbound daemon.Outbound
	var newTelegram func() *telegram.Client
	if cfg.Telegram.Enabled {
		outbound = daemon.OutboundPending
		newTelegram = func() *telegram.Client {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			return buildTelegramClient(ctx, cfg, resolvedPaths.SecretsFile)
		}
	}

	// Boot Daemon FIRST so daemon.lock is held exclusively before initializing
	// web.token/web.cookie or touching listener sockets.
	d, err := daemon.Boot(context.Background(), resolvedPaths, cfg, outbound)
	if err != nil {
		return err
	}

	webToken, cookieSecret, err := loadDaemonTokens(resolvedPaths)
	if err != nil {
		d.Shutdown()
		return err
	}

	port := resolvedPaths.EffectivePort(cfg)
	listeners, err := bindAllListeners(resolvedPaths, cfg.BindHost, port)
	if err != nil {
		d.Shutdown()
		return err
	}

	wg := spawnSubsystems(resolvedPaths, cfg, webToken, cookieSecret, d, listeners, newTelegram)

	urlHost := fleet.FormatURLHost(cfg.BindHost)
	slog.Info("fleet daemon started",
		"admin_socket", resolvedPaths.AdminSocket,
		"agent_socket", resolvedPaths.AgentSocket,
		"dashboard", fmt.Sprintf("http://%s:%d", urlHost, port),
	)

	waitForShutdownSignal()
	slog.Info("received shutdown signal; draining fleet daemon")

	drainWithTimeout(shutdownDrainTimeout, func() {
		d.Shutdown()
		wg.Wait()
	})
	return nil
}

func loadDaemonConfig(paths fleet.Paths) (fleet.Paths, fleet.Config, error) {
	if err := ensureDaemonDirs(paths); err != nil {
		return fleet.Paths{}, fleet.Config{}, err
	}
	cfg, err := store.LoadConfig(paths.ConfigFile)
	if err != nil {
		return fleet.Paths{}, fleet.Config{}, err
	}
	if err := cfg.ValidateBindHost(); err != nil {
		return fleet.Paths{}, fleet.Config{}, err
	}
	resolved, err := paths.WithConfig(cfg)
	if err != nil {
		return fleet.Paths{}, fleet.Config{}, err
	}
	if err := ensureDaemonDirs(resolved); err != nil {
		return fleet.Paths{}, fleet.Config{}, err
	}
	return resolved, cfg, nil
}

func ensureDaemonDirs(paths fleet.Paths) error {
	for _, dir := range []string{paths.Home, paths.AgentsDir, paths.MemoryDir, paths.RunsDir} {
		if err := store.EnsureOwnerDir(dir); err != nil {
			return err
		}
	}
	return nil
}

func loadDaemonTokens(paths fleet.Paths) (webToken, cookieSecret string, err error) {
	webToken, err = store.LoadOrCreateWebToken(paths.WebTokenPath)
	if err != nil {
		return "", "", err
	}
	cookieSecret, err = store.LoadOrCreateWebToken(paths.WebCookiePath)
	if err != nil {
		return "", "", err
	}
	return webToken, cookieSecret, nil
}

func bindAllListeners(paths fleet.Paths, host string, port uint16) (boundListeners, error) {
	webLn, err := web.BindWebTCP(host, port)
	if err != nil {
		return boundListeners{}, err
	}
	adminLn, err := web.BindUnixSocket(paths.AdminSocket)
	if err != nil {
		_ = webLn.Close()
		return boundListeners{}, err
	}
	agentLn, err := web.BindUnixSocket(paths.AgentSocket)
	if err != nil {
		_ = adminLn.Close()
		_ = os.Remove(paths.AdminSocket)
		_ = webLn.Close()
		return boundListeners{}, err
	}
	return boundListeners{admin: adminLn, agent: agentLn, web: webLn}, nil
}

func spawnSubsystems(
	paths fleet.Paths,
	cfg fleet.Config,
	webToken string,
	cookieSecret string,
	d *daemon.Daemon,
	listeners boundListeners,
	newTelegram func() *telegram.Client,
) *sync.WaitGroup {
	ctx := d.ShutdownContext()
	adminHandler := web.BuildAdminSocketHandler(d)
	agentHandler := web.BuildAgentSocketHandler(d)
	authCfg := web.WebAuthConfig{
		Token:        webToken,
		CookieSecret: cookieSecret,
		BindHost:     cfg.BindHost,
		AllowedHosts: cfg.AllowedHosts,
	}

	var wg sync.WaitGroup
	wg.Add(4)

	go func() {
		defer wg.Done()
		if err := web.ServeBoundUnixSocket(ctx, listeners.admin, paths.AdminSocket, adminHandler); err != nil {
			slog.Error("unix socket server terminated", "socket", "admin.sock", "error", err)
		}
	}()
	go func() {
		defer wg.Done()
		if err := web.ServeBoundUnixSocket(ctx, listeners.agent, paths.AgentSocket, agentHandler); err != nil {
			slog.Error("unix socket server terminated", "socket", "agent.sock", "error", err)
		}
	}()
	go func() {
		defer wg.Done()
		if err := web.ServeBoundWebTCP(ctx, listeners.web, d, authCfg); err != nil {
			slog.Error("web dashboard server terminated", "error", err)
		}
	}()
	go func() {
		defer wg.Done()
		d.RunSchedulerLoop()
	}()

	if newTelegram != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runTelegram(ctx, d, newTelegram, telegramSlowStart)
		}()
	}
	return &wg
}

// telegramSlowStart is how long secrets may take before Fleet asks for help. It exceeds the
// 1Password timeout, after which only a Keychain prompt can still be waiting.
const telegramSlowStart = 30 * time.Second

// runTelegram connects Telegram and polls it until shutdown. A Keychain prompt can hold
// newClient indefinitely and cannot be cancelled, so shutdown abandons it.
func runTelegram(ctx context.Context, d *daemon.Daemon, newClient func() *telegram.Client, slow time.Duration) {
	ready := make(chan *telegram.Client, 1)
	go func() { ready <- newClient() }()
	timer := time.NewTimer(slow)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			const msg = "Telegram is waiting for its secrets. Approve the macOS Keychain prompt for fleet."
			slog.Warn(msg)
			daemon.SendMacOSNotification(ctx, "fleet", msg)
		case client := <-ready:
			if client == nil {
				d.ReportTelegramInitError("Telegram enabled in config.toml but client failed to initialize (check secrets.toml)")
				return
			}
			d.ConnectOutbound(telegram.NewOutbound(client))
			telegram.RunPollingLoop(client, d)
			return
		}
	}
}

func buildTelegramClient(ctx context.Context, cfg fleet.Config, secretsPath string) *telegram.Client {
	if !cfg.Telegram.Enabled {
		return nil
	}
	secrets, err := store.LoadSecrets(secretsPath)
	if err != nil {
		slog.Warn("failed to load secrets for Telegram", "error", err)
		return nil
	}
	keys := []string{cfg.Telegram.TokenSecret}
	if cfg.Telegram.UserIDSecret != nil && strings.TrimSpace(*cfg.Telegram.UserIDSecret) != "" {
		keys = append(keys, *cfg.Telegram.UserIDSecret)
	}
	resolved, err := secrets.ResolveNames(ctx, keys, cfg.DaemonPath)
	if err != nil {
		slog.Warn("could not resolve Telegram secrets", "error", err)
		return nil
	}
	token, ok := resolved[cfg.Telegram.TokenSecret]
	if !ok || strings.TrimSpace(token) == "" {
		return nil
	}

	var allowedUserID int64
	if cfg.Telegram.AllowedUserID != nil {
		allowedUserID = *cfg.Telegram.AllowedUserID
	} else if cfg.Telegram.UserIDSecret != nil {
		rawID := strings.TrimSpace(resolved[*cfg.Telegram.UserIDSecret])
		parsed, parseErr := strconv.ParseInt(rawID, 10, 64)
		if parseErr != nil {
			return nil
		}
		allowedUserID = parsed
	} else {
		return nil
	}

	apiBase := ""
	if cfg.Telegram.APIBaseURL != nil {
		apiBase = *cfg.Telegram.APIBaseURL
	}
	client, err := telegram.NewClient(token, allowedUserID, apiBase)
	if err != nil {
		slog.Warn("could not initialize Telegram client", "error", err)
		return nil
	}
	return client
}

func waitForShutdownSignal() {
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigCh)
	<-sigCh
}

func drainWithTimeout(timeout time.Duration, fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		slog.Warn("daemon shutdown timed out; forcing exit", "timeout", timeout)
	}
}
