package web

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/mbriggs/fleet/internal/daemon"
	"github.com/mbriggs/fleet/internal/fleet"
)

func mountRoutineRoutes(mux interface {
	HandleFunc(string, func(http.ResponseWriter, *http.Request))
}, h handlers) {
	mux.HandleFunc("GET /api/agents/{name}/routines", h.apiListRoutines)
	mux.HandleFunc("POST /api/agents/{name}/routines", h.apiCreateRoutine)
	mux.HandleFunc("DELETE /api/agents/{name}/routines/{routine}", h.apiDeleteRoutine)
	mux.HandleFunc("GET /api/agents/{name}/routines/{routine}/source", h.apiGetRoutineSource)
	mux.HandleFunc("PUT /api/agents/{name}/routines/{routine}/source", h.apiPutRoutineSource)
	mux.HandleFunc("POST /api/agents/{name}/routines/{routine}/run", h.apiTriggerRoutine)
	mux.HandleFunc("POST /api/agents/{name}/routines/{routine}/pause", h.apiPauseRoutine)
	mux.HandleFunc("POST /api/agents/{name}/routines/{routine}/unpause", h.apiUnpauseRoutine)
}

func operatorAPIMux(d *daemon.Daemon) *http.ServeMux {
	h := handlers{d: d}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", h.apiHealth)
	mux.HandleFunc("POST /api/auth/nonce", h.apiIssueAuthNonce)
	mux.HandleFunc("GET /api/doctor", h.apiDoctor)
	mux.HandleFunc("GET /api/live", h.apiLiveWS)
	mux.HandleFunc("GET /api/snapshot", h.apiSnapshot)

	mux.HandleFunc("GET /api/agents", h.apiListAgents)
	mux.HandleFunc("POST /api/agents", h.apiCreateAgent)
	mux.HandleFunc("GET /api/agents/{name}", h.apiGetAgent)
	mux.HandleFunc("DELETE /api/agents/{name}", h.apiDeleteAgent)
	mux.HandleFunc("GET /api/agents/{name}/conversation", h.apiAgentConversation)
	mux.HandleFunc("POST /api/agents/{name}/messages", h.apiSendMessage)
	mux.HandleFunc("POST /api/agents/{name}/run", h.apiTriggerAgent)
	mux.HandleFunc("POST /api/agents/{name}/pause", h.apiPauseAgent)
	mux.HandleFunc("POST /api/agents/{name}/unpause", h.apiUnpauseAgent)
	mux.HandleFunc("POST /api/agents/{name}/calibrate", h.apiCalibrateDry)
	mux.HandleFunc("POST /api/agents/{name}/calibrate/apply", h.apiCalibrateApply)
	mux.HandleFunc("GET /api/agents/{name}/avatar", h.apiGetAvatar)
	mux.HandleFunc("PUT /api/agents/{name}/avatar", h.apiPutAvatar)
	mux.HandleFunc("DELETE /api/agents/{name}/avatar", h.apiDeleteAvatar)
	mux.HandleFunc("GET /api/agents/{name}/source", h.apiGetAgentSource)
	mux.HandleFunc("PUT /api/agents/{name}/source", h.apiPutAgentSource)
	mux.HandleFunc("PATCH /api/agents/{name}", h.apiPatchAgent)
	mux.HandleFunc("PATCH /api/agents/{name}/routines/{routine}", h.apiPatchRoutine)
	mountRoutineRoutes(mux, h)

	mux.HandleFunc("POST /api/threads/{ref}/review", h.apiReview)
	mux.HandleFunc("GET /api/ops", h.apiOps)
	mux.HandleFunc("GET /api/summary", h.apiSummary)
	mux.HandleFunc("GET /api/spend", h.apiSpend)
	mux.HandleFunc("POST /api/summary/{day}/seen", h.apiSummarySeen)
	mux.HandleFunc("GET /api/threads", h.apiListThreads)
	mux.HandleFunc("POST /api/threads", h.apiStartThread)
	mux.HandleFunc("GET /api/threads/{ref}", h.apiGetThread)
	mux.HandleFunc("POST /api/threads/{ref}/replies", h.apiReplyThread)
	mux.HandleFunc("GET /api/ops/policy", h.apiOpsPolicy)
	mux.HandleFunc("GET /api/ops/{id}", h.apiOpsDecision)
	mux.HandleFunc("PUT /api/ops/policy", h.apiSetOpsLevel)
	mux.HandleFunc("PUT /api/ops/human-only", h.apiHumanOnly)
	mux.HandleFunc("POST /api/ops/{id}/correct", h.apiCorrect)
	mux.HandleFunc("POST /api/ops/{id}/accept", h.apiAccept)
	mux.HandleFunc("POST /api/threads/{ref}/resolve", h.apiResolveThread)

	mux.HandleFunc("GET /api/work", h.apiWork)
	mux.HandleFunc("GET /api/sessions", h.apiListSessions)
	mux.HandleFunc("GET /api/sessions/{id}", h.apiGetSession)
	mux.HandleFunc("GET /api/sessions/{id}/raw", h.apiSessionRawLog)
	mux.HandleFunc("POST /api/work/resolve", h.apiResolveWork)
	mux.HandleFunc("POST /api/sessions/{id}/cancel", h.apiCancelSession)
	mux.HandleFunc("POST /api/sessions/{id}/resume", h.apiResumeSession)
	mux.HandleFunc("POST /api/sessions/{id}/rate", h.apiRateSession)
	mux.HandleFunc("GET /api/sessions/{id}/artifacts", h.apiListArtifacts)

	mux.HandleFunc("GET /api/questions", h.apiListQuestions)
	mux.HandleFunc("POST /api/questions/ask", h.apiAsk)
	mux.HandleFunc("POST /api/questions/{id}/answer", h.apiAnswerQuestion)
	mux.HandleFunc("POST /api/notify", h.apiNotify)
	mux.HandleFunc("GET /api/notifications", h.apiListNotifications)

	mux.HandleFunc("GET /api/memory", h.apiListMemory)
	mux.HandleFunc("GET /api/memory/charts", h.apiMemoryCharts)
	mux.HandleFunc("GET /api/memory/file", h.apiReadMemory)
	mux.HandleFunc("PUT /api/memory/file", h.apiWriteMemory)
	mux.HandleFunc("POST /api/memory/append", h.apiAppendMemory)
	mux.HandleFunc("GET /api/memory/search", h.apiSearchMemory)

	mux.HandleFunc("GET /api/metrics", h.apiListMetrics)
	mux.HandleFunc("POST /api/metrics", h.apiRecordMetric)
	mux.HandleFunc("GET /api/schedules", h.apiListSchedules)
	mux.HandleFunc("POST /api/schedules", h.apiAddSchedule)
	mux.HandleFunc("DELETE /api/schedules/{id}", h.apiCancelSchedule)
	return mux
}

func agentAPIMux(d *daemon.Daemon) http.Handler {
	h := handlers{d: d}
	mux := agentRoutes{http.NewServeMux(), d}
	mux.HandleFunc("GET /api/health", h.apiHealth)
	mux.HandleFunc("GET /api/doctor", h.apiDoctor)
	mux.HandleFunc("GET /api/agents", h.apiListAgents)
	mux.HandleFunc("GET /api/agents/{name}", h.apiGetAgent)
	mux.HandleFunc("POST /api/agents/{name}/run", h.apiTriggerAgent)
	mux.HandleFunc("POST /api/agents/{name}/messages", h.apiSendMessage)
	mux.HandleFunc("POST /api/agents/{name}/pause", h.apiPauseAgent)
	mux.HandleFunc("POST /api/agents/{name}/unpause", h.apiUnpauseAgent)
	mountRoutineRoutes(mux, h)

	mux.HandleFunc("POST /api/threads/{ref}/review", h.apiReview)
	mux.HandleFunc("GET /api/ops", h.apiOps)
	mux.HandleFunc("GET /api/summary", h.apiSummary)
	mux.HandleFunc("GET /api/spend", h.apiSpend)
	mux.HandleFunc("POST /api/summary", h.apiWriteSummary)
	mux.HandleFunc("GET /api/threads", h.apiListThreads)
	mux.HandleFunc("POST /api/threads", h.apiStartThread)
	mux.HandleFunc("GET /api/threads/{ref}", h.apiGetThread)
	mux.HandleFunc("POST /api/threads/{ref}/replies", h.apiReplyThread)

	mux.HandleFunc("GET /api/work", h.apiWork)
	mux.HandleFunc("GET /api/sessions", h.apiListSessions)
	mux.HandleFunc("GET /api/sessions/{id}", h.apiGetSession)
	mux.HandleFunc("GET /api/sessions/{id}/raw", h.apiSessionRawLog)
	mux.HandleFunc("GET /api/questions", h.apiListQuestions)
	mux.HandleFunc("POST /api/questions/ask", h.apiAsk)
	mux.HandleFunc("POST /api/notify", h.apiNotify)
	mux.HandleFunc("GET /api/notifications", h.apiListNotifications)

	mux.HandleFunc("GET /api/memory", h.apiListMemory)
	mux.HandleFunc("GET /api/memory/charts", h.apiMemoryCharts)
	mux.HandleFunc("GET /api/memory/file", h.apiReadMemory)
	mux.HandleFunc("PUT /api/memory/file", h.apiWriteMemory)
	mux.HandleFunc("POST /api/memory/append", h.apiAppendMemory)
	mux.HandleFunc("GET /api/memory/search", h.apiSearchMemory)

	mux.HandleFunc("GET /api/metrics", h.apiListMetrics)
	mux.HandleFunc("POST /api/metrics", h.apiRecordMetric)
	mux.HandleFunc("POST /api/report", h.apiReport)
	mux.HandleFunc("POST /api/artifacts", h.apiAddArtifact)
	mux.HandleFunc("GET /api/sessions/{id}/artifacts", h.apiListArtifacts)
	mux.HandleFunc("GET /api/schedules", h.apiListSchedules)
	mux.HandleFunc("POST /api/schedules", h.apiAddSchedule)
	mux.HandleFunc("DELETE /api/schedules/{id}", h.apiCancelSchedule)
	return mux
}

// BuildWebHandler builds the TCP web handler (static UI + /auth + token/cookie-protected operator API).
func BuildWebHandler(d *daemon.Daemon, cfg WebAuthConfig) http.Handler {
	protectedAPI := requireWebOperator(cfg, operatorAPIMux(d))

	root := http.NewServeMux()
	root.HandleFunc("GET /{$}", indexHTML)
	root.HandleFunc("GET /assets/{path...}", dashboardAsset)
	root.HandleFunc("GET /auth", authExchangeHandler(d, cfg))
	root.HandleFunc("POST /auth", authExchangeHandler(d, cfg))
	root.HandleFunc("GET /api/events", deprecatedSSEGone)
	root.Handle("/api/", protectedAPI)

	return securityHeadersMiddleware(root)
}

// BuildAdminSocketHandler builds the admin.sock handler (kernel peer UID/PID/PGID gated operator API).
func BuildAdminSocketHandler(d *daemon.Daemon) http.Handler {
	return requireUdsOperator(d, operatorAPIMux(d))
}

// BuildAgentSocketHandler builds the agent.sock handler (Bearer FLEET_RUN_TOKEN gated agent API).
func BuildAgentSocketHandler(d *daemon.Daemon) http.Handler {
	return requireAgentToken(d, agentAPIMux(d))
}

// BindWebTCP binds the HTTP dashboard TCP listener.
func BindWebTCP(host string, port uint16) (net.Listener, error) {
	addr := net.JoinHostPort(host, strconv.Itoa(int(port)))
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", addr)
	if err != nil {
		return nil, fleet.IOErr("binding HTTP dashboard at "+addr, err)
	}
	return ln, nil
}

// ServeBoundWebTCP serves the authenticated web dashboard until ctx is cancelled.
func ServeBoundWebTCP(ctx context.Context, ln net.Listener, d *daemon.Daemon, cfg WebAuthConfig) error {
	srv := &http.Server{
		Handler:           BuildWebHandler(d, cfg),
		ReadHeaderTimeout: 10 * time.Second,
	}
	return serveHTTPGraceful(ctx, srv, ln)
}

// BindUnixSocket atomically binds a 0600 Unix domain socket inside an 0700 parent directory.
func BindUnixSocket(socketPath string) (net.Listener, error) {
	parent := filepath.Dir(socketPath)
	if parent == "" || parent == socketPath {
		return nil, fleet.InvalidInput(fmt.Sprintf("socket path '%s' has no parent directory", socketPath))
	}
	if err := ensureSocketDir(parent); err != nil {
		return nil, err
	}

	if info, err := os.Lstat(socketPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fleet.Forbidden("refusing to replace symlink at socket path " + socketPath)
		}
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fleet.Forbidden("refusing to remove non-socket file at " + socketPath)
		}
		_ = os.Remove(socketPath)
	}

	base := filepath.Base(socketPath)
	tmpPath := filepath.Join(parent, fmt.Sprintf(".%s.bind.%d", base, os.Getpid()))
	_ = os.Remove(tmpPath)

	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", tmpPath)
	if err != nil {
		return nil, fleet.IOErr("binding Unix socket "+socketPath, err)
	}
	if uln, ok := ln.(*net.UnixListener); ok {
		// We unlink socketPath explicitly on shutdown instead of letting Go unlink tmpPath.
		uln.SetUnlinkOnClose(false)
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(tmpPath)
		return nil, fleet.IOErr("chmod 0600 "+socketPath, err)
	}
	if err := os.Rename(tmpPath, socketPath); err != nil {
		_ = ln.Close()
		_ = os.Remove(tmpPath)
		return nil, fleet.IOErr("renaming Unix socket into "+socketPath, err)
	}
	return ln, nil
}

// ServeBoundUnixSocket serves an HTTP handler over a bound Unix listener with kernel peer creds,
// unlinking socketPath cleanly on shutdown.
func ServeBoundUnixSocket(ctx context.Context, ln net.Listener, socketPath string, handler http.Handler) error {
	defer func() { _ = os.Remove(socketPath) }()
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ConnContext: func(base context.Context, c net.Conn) context.Context {
			return withUdsPeer(base, extractUdsPeerInfo(c))
		},
	}
	return serveHTTPGraceful(ctx, srv, ln)
}

func serveHTTPGraceful(ctx context.Context, srv *http.Server, ln net.Listener) error {
	errCh := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return <-errCh
	}
}

func ensureSocketDir(path string) error {
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fleet.Forbidden("refusing to use symlinked directory " + path)
		}
		if !info.IsDir() {
			return fleet.InvalidInput("expected directory at " + path)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if mkErr := os.MkdirAll(path, 0o700); mkErr != nil {
			return fleet.IOErr("creating "+path, mkErr)
		}
	} else {
		return fleet.IOErr("stat "+path, err)
	}
	if err := os.Chmod(path, 0o700); err != nil { //nolint:gosec // G302: owner-only 0700 socket directory requires execute bit for traversal
		return fleet.IOErr("chmod 0700 "+path, err)
	}
	return nil
}
