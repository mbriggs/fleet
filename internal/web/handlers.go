package web

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/coder/websocket"

	"github.com/mbriggs/fleet/assets"
	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/daemon"
	"github.com/mbriggs/fleet/internal/fleet"
)

type handlers struct {
	d *daemon.Daemon
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	if out, ok := w.(*opsWriter); ok {
		out.record(status, v)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	kind := fleet.KindOf(err)
	var status int
	var code string
	switch kind {
	case fleet.ErrNotFound:
		status, code = http.StatusNotFound, "not_found"
	case fleet.ErrConflict:
		status, code = http.StatusConflict, "conflict"
	case fleet.ErrCancelled:
		status, code = http.StatusConflict, "cancelled"
	case fleet.ErrInvalidTransition:
		status, code = http.StatusConflict, "invalid_transition"
	case fleet.ErrInvalidInput:
		status, code = http.StatusUnprocessableEntity, "invalid_input"
	case fleet.ErrUnauthorized:
		status, code = http.StatusUnauthorized, "unauthorized"
	case fleet.ErrForbidden:
		status, code = http.StatusForbidden, "forbidden"
	case fleet.ErrConfig:
		status, code = http.StatusBadRequest, "config_error"
	default:
		status, code = http.StatusInternalServerError, "internal_error"
	}
	writeJSON(w, status, api.ErrorResponse{
		Error: err.Error(),
		Code:  code,
	})
}

func readBoundedJSONBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024+1))
	if err != nil {
		return nil, fleet.InvalidInput("reading request body: " + err.Error())
	}
	if len(data) > 4*1024*1024 {
		return nil, fleet.InvalidInput("request body too large")
	}
	return data, nil
}

func decodeJSON(r *http.Request, out any) error {
	if r.Body == nil {
		return fleet.InvalidInput("request body is required")
	}
	data, err := readBoundedJSONBody(r)
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return fleet.InvalidInput("empty JSON request body")
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fleet.InvalidInput("invalid JSON body: " + err.Error())
	}
	return nil
}

func decodeOptionalJSON(r *http.Request, out any) error {
	data, err := readBoundedJSONBody(r)
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fleet.InvalidInput("invalid JSON body: " + err.Error())
	}
	return nil
}

func parsePositiveIntQuery(r *http.Request, key string, def, maxVal int) int {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return min(max(v, 1), maxVal)
}

func parseBoolQuery(r *http.Request, key string) bool {
	v := strings.ToLower(strings.TrimSpace(r.URL.Query().Get(key)))
	return v == "true" || v == "1"
}

func indexHTML(w http.ResponseWriter, _ *http.Request) {
	data, err := fs.ReadFile(assets.Dashboard, "dashboard/index.html")
	if err != nil {
		http.Error(w, "dashboard asset missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func dashboardAsset(w http.ResponseWriter, r *http.Request) {
	reqPath := strings.TrimPrefix(path.Clean("/"+r.PathValue("path")), "/")
	if reqPath == "" || strings.Contains(reqPath, "..") {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	data, err := fs.ReadFile(assets.Dashboard, "dashboard/"+reqPath)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var ct string
	switch strings.ToLower(path.Ext(reqPath)) {
	case ".js":
		ct = "application/javascript; charset=utf-8"
	case ".css":
		ct = "text/css; charset=utf-8"
	case ".html":
		ct = "text/html; charset=utf-8"
	case ".svg":
		ct = "image/svg+xml"
	case ".woff2":
		ct = "font/woff2"
	default:
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func deprecatedSSEGone(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusGone, map[string]string{
		"error": "/api/events SSE has been replaced by WebSocket /api/live",
	})
}

func (h handlers) apiHealth(w http.ResponseWriter, r *http.Request) {
	caller := callerFromRequest(r)
	if err := caller.RequireDispatch(); err != nil {
		writeError(w, err)
		return
	}
	summary, err := h.d.HealthSummary(r.Context(), caller)
	if err != nil {
		writeError(w, err)
		return
	}
	cfg := h.d.Config()
	port := h.d.Paths().EffectivePort(cfg)
	urlHost := fleet.FormatURLHost(cfg.BindHost)
	started := summary.StartedAt
	writeJSON(w, http.StatusOK, api.HealthResponse{
		Version:             fleet.Version,
		DashboardURL:        "http://" + urlHost + ":" + strconv.Itoa(int(port)),
		AgentsCount:         summary.AgentsCount,
		RunningSessions:     summary.RunningSessions,
		ParkedSessions:      summary.ParkedSessions,
		PendingQuestions:    summary.PendingQuestions,
		StartedAt:           &started,
		UptimeSecs:          summary.UptimeSecs,
		InterruptedOnBoot:   summary.InterruptedOnBoot,
		TrippedCircuits:     summary.TrippedCircuits,
		FailedNotifications: summary.FailedNotifications,
		Telegram:            summary.Telegram,
		Scheduler:           summary.Scheduler,
		OpsWatchdog:         summary.OpsWatchdog,
		OpsChecks:           summary.OpsChecks,
		MacOSNotifications:  h.d.Config().MacOSNotifications,
	})
}

func (h handlers) apiIssueAuthNonce(w http.ResponseWriter, r *http.Request) {
	nonce, err := h.d.IssueWebAuthNonce(callerFromRequest(r))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.AuthNonceResponse{Nonce: nonce})
}

func (h handlers) apiDoctor(w http.ResponseWriter, r *http.Request) {
	daemonPath, checks, err := h.d.RunDoctorChecks(r.Context(), callerFromRequest(r))
	if err != nil {
		writeError(w, err)
		return
	}
	items := make([]api.DoctorCheckItem, len(checks))
	for i, c := range checks {
		items[i] = api.DoctorCheckItem{Name: c.Name, OK: c.OK, Detail: c.Detail}
	}
	writeJSON(w, http.StatusOK, api.DoctorResponse{Path: daemonPath, Checks: items})
}

func (h handlers) apiListNotifications(w http.ResponseWriter, r *http.Request) {
	var agentID *fleet.AgentID
	if raw := strings.TrimSpace(r.URL.Query().Get("agent")); raw != "" {
		parsed, err := fleet.ParseAgentID(raw)
		if err != nil {
			writeError(w, err)
			return
		}
		agentID = &parsed
	}
	var sincePtr *string
	if raw := strings.TrimSpace(r.URL.Query().Get("since")); raw != "" {
		sincePtr = &raw
	}
	since, err := fleet.ParseOptionalRFC3339(sincePtr)
	if err != nil {
		writeError(w, err)
		return
	}
	limit := parsePositiveIntQuery(r, "limit", 50, 500)
	rows, err := h.d.ListNotifications(r.Context(), callerFromRequest(r), agentID, since, limit)
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]api.NotificationDTO, len(rows))
	for i, n := range rows {
		out[i] = api.ToNotificationDTO(n)
	}
	writeJSON(w, http.StatusOK, out)
}

func (h handlers) apiLiveWS(w http.ResponseWriter, r *http.Request) {
	// Host and Origin checks already ran in requireWebOperator before reaching this handler.
	// Subscribe first. Clients reload as soon as they connect, so an event between accepting and
	// subscribing would never reach them.
	evCh, unsub := h.d.SubscribeEvents()
	defer unsub()

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Drain client control frames (pong/close) so peer disconnects exit promptly.
	go func() {
		defer cancel()
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				return
			}
		}
	}()

	shutdownDone := h.d.ShutdownContext().Done()
	// Agents stream every line they print, which is a lot to send to an app that shows none of it.
	quiet := parseBoolQuery(r, "quiet")

	for {
		select {
		case <-ctx.Done():
			return
		case <-shutdownDone:
			_ = conn.Close(websocket.StatusGoingAway, "daemon shutting down")
			return
		case ev := <-evCh:
			if quiet && (ev.Type == fleet.DomainSessionOutput || ev.Type == fleet.DomainMetricRecorded) {
				continue
			}
			data, err := api.MarshalLiveEvent(ev)
			if err != nil {
				continue
			}
			if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
				return
			}
		}
	}
}
