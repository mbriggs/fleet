package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/store"
	"github.com/mbriggs/fleet/internal/workspace"
)

// Outbound is the narrow outbound channel interface (implemented by internal/telegram.Outbound).
// Each send returns every delivered external chunk ID so multi-chunk messages remain reply-routable.
type Outbound interface {
	SendNotification(ctx context.Context, agentID *fleet.AgentID, body string) ([]string, error)
	SendQuestion(ctx context.Context, questionID fleet.QuestionID, agentID *fleet.AgentID, body string, options []string) ([]string, error)
	SendReply(ctx context.Context, body string) ([]string, error)
}

type outboundPending struct{ Outbound }

// OutboundPending tells Boot that the channel is still being set up. Messages queue as
// pending, without using up delivery attempts, until ConnectOutbound supplies it.
var OutboundPending Outbound = outboundPending{}

// Daemon is the single authoritative capability facade owning every domain invariant,
// session actor, and persistence transition. Transports (web, telegram, CLI) call only Daemon.
type Daemon struct {
	paths      fleet.Paths
	configMu   sync.RWMutex
	config     fleet.Config
	db         *store.Database
	agents     *store.AgentStore
	memory     *store.MemoryStore
	workspaces *workspace.Manager
	events     *EventBus
	outbound   atomic.Pointer[Outbound]
	connecting atomic.Bool // outbound is expected but not ready
	delivering sync.Map    // typed outbox row IDs currently being sent
	reg        *sessionRegistry
	telemetry  *daemonTelemetry
	opsClock   opsCheckClock

	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc
	wg             sync.WaitGroup
	lockFile       *os.File
}

// Boot acquires the exclusive instance lock on $FLEET_HOME/daemon.lock, opens SQLite,
// syncs memory FTS, recovers interrupted sessions + reaps verified orphan PGIDs.
func Boot(ctx context.Context, paths fleet.Paths, cfg fleet.Config, outbound Outbound) (*Daemon, error) {
	if err := cfg.ValidateReliability(); err != nil {
		return nil, err
	}
	if err := store.EnsureOwnerDir(paths.Home); err != nil {
		return nil, err
	}
	for _, dir := range []string{paths.AgentsDir, paths.MemoryDir, paths.RunsDir} {
		if err := store.EnsureOwnerDir(dir); err != nil {
			return nil, err
		}
	}
	lockFile, err := acquireInstanceLock(paths.DaemonLockPath)
	if err != nil {
		return nil, err
	}

	db, err := store.OpenDB(paths.DBPath)
	if err != nil {
		_ = lockFile.Close()
		return nil, err
	}
	agents := store.NewAgentStore(paths.AgentsDir)
	memory := store.NewMemoryStore(paths.MemoryDir, db)

	if _, err := memory.SyncFTS(ctx); err != nil {
		slog.Warn("initial memory FTS sync failed", "error", err)
	}

	interrupted, err := db.RecoverInterruptedSessions(ctx)
	if err != nil {
		_ = db.Close()
		_ = lockFile.Close()
		return nil, err
	}
	for _, row := range interrupted {
		if row.PGID != nil {
			ReapOrphanedPGID(*row.PGID, row.PGIDStartedAt)
		}
		slog.Warn("marked interrupted session from prior daemon lifecycle", "session", row.SessionID)
	}

	startedAt := fleet.Now()
	var initTG fleet.TelegramHealthState
	connecting := outbound == OutboundPending
	switch {
	case connecting:
		outbound = nil
		initTG = fleet.TelegramHealthInitFailed(telegramConnectingMessage)
	case outbound != nil:
		initTG = fleet.TelegramHealthConnected(nil, 0)
	case cfg.Telegram.Enabled:
		initTG = fleet.TelegramHealthInitFailed("Telegram enabled in config.toml but client failed to initialize (check secrets.toml)")
	default:
		initTG = fleet.TelegramHealthDisabled()
	}

	sCtx, sCancel := context.WithCancel(context.Background())
	d := &Daemon{
		paths:          paths,
		config:         cfg,
		db:             db,
		agents:         agents,
		memory:         memory,
		workspaces:     workspace.NewManager(),
		events:         newEventBus(),
		reg:            newSessionRegistry(),
		telemetry:      newDaemonTelemetry(startedAt, len(interrupted), initTG),
		shutdownCtx:    sCtx,
		shutdownCancel: sCancel,
		lockFile:       lockFile,
	}

	d.connecting.Store(connecting)
	if outbound != nil {
		d.outbound.Store(&outbound)
	}

	if len(interrupted) > 0 {
		msg := fmt.Sprintf("I restarted while %d jobs were running. Check their progress in Fleet before resuming them.", len(interrupted))
		if len(interrupted) == 1 {
			msg = "I restarted while a job was running. Check its progress in Fleet before resuming it."
		}
		d.spawnBackground(func() {
			_, _ = d.sendNotificationInternal(d.shutdownCtx, nil, nil, fleet.NotifySourceDaemon, msg)
		})
	}
	return d, nil
}

// ConnectOutbound supplies the channel promised by OutboundPending. Queued messages go out
// on the next outbox flush.
func (d *Daemon) ConnectOutbound(outbound Outbound) {
	d.outbound.Store(&outbound)
	d.connecting.Store(false)
	d.updateTelemetry(func(t *daemonTelemetry) bool {
		t.telegram = fleet.TelegramHealthConnected(nil, 0)
		return true
	})
}

// channel returns the outbound channel, or nil when none is ready.
func (d *Daemon) channel() Outbound {
	if p := d.outbound.Load(); p != nil {
		return *p
	}
	return nil
}

func (d *Daemon) Paths() fleet.Paths { return d.paths }

func (d *Daemon) Config() fleet.Config {
	d.configMu.RLock()
	defer d.configMu.RUnlock()
	return d.config
}

func (d *Daemon) SubscribeEvents() (<-chan fleet.DomainEvent, func()) {
	return d.events.Subscribe()
}

func (d *Daemon) ShutdownContext() context.Context {
	return d.shutdownCtx
}

func (d *Daemon) emit(ev fleet.DomainEvent) {
	d.events.Publish(ev)
}

func (d *Daemon) spawnBackground(fn func()) {
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		fn()
	}()
}

// Shutdown cancels every active session, waits for all background goroutines, closes SQLite, and releases daemon.lock.
func (d *Daemon) Shutdown() {
	d.shutdownCancel()
	d.reg.cancelAll()
	d.wg.Wait()
	_ = d.db.Close()
	if d.lockFile != nil {
		_ = d.lockFile.Close()
	}
}

// AuthenticateAgentToken resolves a bearer token presented on agent.sock.
func (d *Daemon) AuthenticateAgentToken(token string) (fleet.SessionAuth, bool) {
	auth, ok := d.reg.authenticateToken(token)
	if ok {
		d.noteReachedFleet(auth.SessionID)
	}
	return auth, ok
}

// noteReachedFleet records the first contact from a running model. Setup scripts
// share the token but run outside its sandbox, so they prove nothing.
func (d *Daemon) noteReachedFleet(id fleet.SessionID) {
	ctrl := d.reg.getController(id)
	if ctrl == nil || ctrl.Status() != fleet.StatusRunning || !ctrl.reachedFleet.CompareAndSwap(false, true) {
		return
	}
	if err := d.db.MarkReachedFleet(d.shutdownCtx, id); err != nil {
		slog.Warn("recording fleet contact", "session", id, "error", err)
	}
}

// IsActiveSessionPGID reports whether pgid belongs to a currently running supervised session.
func (d *Daemon) IsActiveSessionPGID(pgid int32) bool {
	return d.reg.isActivePGID(pgid)
}

// IssueWebAuthNonce issues a single-use 30s browser auth nonce (operator only).
func (d *Daemon) IssueWebAuthNonce(caller fleet.Caller) (string, error) {
	if err := caller.RequireOperator(); err != nil {
		return "", err
	}
	return d.reg.issueWebAuthNonce()
}

// ConsumeWebAuthNonce consumes a single-use browser auth nonce if valid and unexpired.
func (d *Daemon) ConsumeWebAuthNonce(nonce string) bool {
	return d.reg.consumeWebAuthNonce(nonce)
}

func (d *Daemon) GetTelegramOffset(ctx context.Context) (int64, error) {
	return d.db.GetTelegramOffset(ctx)
}

func (d *Daemon) SetTelegramOffset(ctx context.Context, offset int64) error {
	return d.db.SetTelegramOffset(ctx, offset)
}
