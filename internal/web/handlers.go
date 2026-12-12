package web

import (
	"context"
	"encoding/json"
	"errors"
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

func decodeJSON(r *http.Request, out any, optional bool) error {
	if r.Body == nil {
		if optional {
			return nil
		}
		return fleet.InvalidInput("request body is required")
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024+1))
	if err != nil {
		return fleet.InvalidInput("reading request body: " + err.Error())
	}
	if len(data) > 4*1024*1024 {
		return fleet.InvalidInput("request body too large")
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		if optional {
			return nil
		}
		return fleet.InvalidInput("empty JSON request body")
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fleet.InvalidInput("invalid JSON body: " + err.Error())
	}
	return nil
}

func parseIntQuery(r *http.Request, key string, def, minVal, maxVal int) int {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return min(max(v, minVal), maxVal)
}

func parseBoolQuery(r *http.Request, key string) bool {
	v := strings.ToLower(strings.TrimSpace(r.URL.Query().Get(key)))
	return v == "true" || v == "1"
}

// --- Static dashboard UI & deprecated SSE ---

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

// --- Health, auth nonce, doctor, notifications ---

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
	limit := parseIntQuery(r, "limit", 50, 1, 500)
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

// --- Agents ---

func (h handlers) apiListAgents(w http.ResponseWriter, r *http.Request) {
	summaries, err := h.d.ListAgentSummaries(r.Context(), callerFromRequest(r))
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]api.AgentSummaryDTO, len(summaries))
	for i, s := range summaries {
		out[i] = api.ToAgentSummaryDTO(s)
	}
	writeJSON(w, http.StatusOK, out)
}

func (h handlers) apiCreateAgent(w http.ResponseWriter, r *http.Request) {
	var req api.CreateAgentRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	tpl := req.Template
	if tpl == "" {
		tpl = fleet.TemplateWorkspace
	}
	caller := callerFromRequest(r)
	created, err := h.d.CreateAgent(caller, daemon.CreateAgentInput{
		Name:        req.Name,
		Template:    tpl,
		Harness:     req.Harness,
		Repo:        req.Repo,
		Description: req.Description,
		Workspace:   req.Workspace,
		Delivery:    req.Delivery,
		PostCheck:   req.PostCheck,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	detail, err := h.d.GetAgentDetail(r.Context(), caller, created.Meta.Name)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, api.ToAgentSummaryDTO(detail.Summary))
}

func (h handlers) apiGetAgent(w http.ResponseWriter, r *http.Request) {
	id, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	detail, err := h.d.GetAgentDetail(r.Context(), callerFromRequest(r), id)
	if err != nil {
		writeError(w, err)
		return
	}
	sessions := make([]api.SessionSummaryDTO, len(detail.Sessions))
	for i, s := range detail.Sessions {
		sessions[i] = api.ToSessionSummaryDTO(s)
	}
	oneShots := detail.OneShots
	if oneShots == nil {
		oneShots = []fleet.OneShotSchedule{}
	}
	writeJSON(w, http.StatusOK, api.AgentDetailDTO{
		Agent:       api.ToAgentSummaryDTO(detail.Summary),
		Guardrails:  detail.Summary.Agent.Meta.Guardrails,
		Calibration: detail.Calibration,
		OneShots:    oneShots,
		Sessions:    sessions,
	})
}

func (h handlers) apiDeleteAgent(w http.ResponseWriter, r *http.Request) {
	id, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	if err := h.d.DeleteAgent(r.Context(), callerFromRequest(r), id); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]fleet.AgentID{"deleted": id})
}

func (h handlers) apiAgentConversation(w http.ResponseWriter, r *http.Request) {
	id, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	limit := parseIntQuery(r, "sessions", 30, 1, 200)
	conv, err := h.d.GetConversation(r.Context(), callerFromRequest(r), id, limit)
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]api.ConversationSessionDTO, len(conv))
	for i, c := range conv {
		evs := make([]api.SessionEventDTO, len(c.Events))
		for j, e := range c.Events {
			evs[j] = api.ToSessionEventDTO(e)
		}
		qs := make([]api.QuestionDTO, len(c.Questions))
		for j, q := range c.Questions {
			qs[j] = api.ToQuestionDTO(q)
		}
		ns := make([]api.NotificationDTO, len(c.Notifications))
		for j, n := range c.Notifications {
			ns[j] = api.ToNotificationDTO(n)
		}
		out[i] = api.ConversationSessionDTO{
			Session:       api.ToSessionSummaryDTO(c.Session),
			Events:        evs,
			Questions:     qs,
			Notifications: ns,
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (h handlers) apiSendMessage(w http.ResponseWriter, r *http.Request) {
	id, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	var req api.SendMessageRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	sess, err := h.d.SendMessage(r.Context(), callerFromRequest(r), id, req.Text, req.Mode)
	if err != nil {
		writeError(w, err)
		return
	}
	if req.Wait {
		sess, err = h.d.WaitForSession(r.Context(), sess.ID)
		if err != nil {
			writeError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, api.SendMessageResponse{
		SessionID: sess.ID,
		Session:   api.ToSessionSummaryDTO(sess),
	})
}

func (h handlers) apiTriggerAgent(w http.ResponseWriter, r *http.Request) {
	id, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	var req api.TriggerAgentRequest
	if err := decodeJSON(r, &req, true); err != nil {
		writeError(w, err)
		return
	}
	trigger := fleet.TriggerManual
	if req.Trigger != nil {
		trigger = *req.Trigger
	}
	sess, err := h.d.TriggerAgent(r.Context(), callerFromRequest(r), id, trigger, req.PromptOverride)
	if err != nil {
		writeError(w, err)
		return
	}
	if req.Wait {
		sess, err = h.d.WaitForSession(r.Context(), sess.ID)
		if err != nil {
			writeError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, api.ToSessionSummaryDTO(sess))
}

func (h handlers) apiPauseAgent(w http.ResponseWriter, r *http.Request) {
	h.setAgentPauseState(w, r, fleet.ActionPause)
}

func (h handlers) apiUnpauseAgent(w http.ResponseWriter, r *http.Request) {
	h.setAgentPauseState(w, r, fleet.ActionUnpause)
}

func (h handlers) setAgentPauseState(w http.ResponseWriter, r *http.Request, action fleet.PauseAction) {
	id, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	rt, err := h.d.SetPaused(r.Context(), callerFromRequest(r), id, nil, action)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"agent_id": id,
		"paused":   rt.ScheduleState.IsPaused(),
	})
}

func (h handlers) apiCalibrateDry(w http.ResponseWriter, r *http.Request) {
	h.calibrateAgent(w, r, daemon.CalibrationDryRun)
}

func (h handlers) apiCalibrateApply(w http.ResponseWriter, r *http.Request) {
	h.calibrateAgent(w, r, daemon.CalibrationApply)
}

func (h handlers) calibrateAgent(w http.ResponseWriter, r *http.Request, mode daemon.CalibrationMode) {
	id, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	sug, err := h.d.CalibrateAgent(r.Context(), callerFromRequest(r), id, mode)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sug)
}

func (h handlers) apiGetAvatar(w http.ResponseWriter, r *http.Request) {
	id, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	data, err := h.d.AgentAvatar(callerFromRequest(r), id)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (h handlers) apiPutAvatar(w http.ResponseWriter, r *http.Request) {
	id, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, fleet.AvatarBytes)
	pixels, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSON(w, http.StatusRequestEntityTooLarge, api.ErrorResponse{
				Error: "avatar payload exceeds maximum size",
				Code:  "invalid_input",
			})
			return
		}
		writeError(w, fleet.InvalidInput("reading avatar body: "+err.Error()))
		return
	}
	if err := h.d.SetAgentAvatar(callerFromRequest(r), id, pixels); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, nil)
}

func (h handlers) apiDeleteAvatar(w http.ResponseWriter, r *http.Request) {
	id, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	if err := h.d.SetAgentAvatar(callerFromRequest(r), id, nil); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, nil)
}

func (h handlers) apiGetAgentSource(w http.ResponseWriter, r *http.Request) {
	id, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	p, content, err := h.d.GetAgentSource(callerFromRequest(r), id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.AgentSourceResponse{Path: p, Content: content})
}

func (h handlers) apiPutAgentSource(w http.ResponseWriter, r *http.Request) {
	id, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	var req api.UpdateAgentSourceRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	updated, err := h.d.UpdateAgentSource(callerFromRequest(r), id, req.Content)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]fleet.AgentID{"name": updated.Meta.Name})
}

// --- Routines ---

func (h handlers) apiListRoutines(w http.ResponseWriter, r *http.Request) {
	id, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	detail, err := h.d.GetAgentDetail(r.Context(), callerFromRequest(r), id)
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]api.RoutineSummaryDTO, len(detail.Summary.Routines))
	for i, rt := range detail.Summary.Routines {
		out[i] = api.ToRoutineSummaryDTO(rt)
	}
	writeJSON(w, http.StatusOK, out)
}

func (h handlers) apiCreateRoutine(w http.ResponseWriter, r *http.Request) {
	agentID, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	var req api.CreateRoutineRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	tpl := req.Template
	if tpl == "" {
		tpl = fleet.RoutineTemplateDefault
	}
	caller := callerFromRequest(r)
	created, err := h.d.CreateRoutine(caller, agentID, daemon.CreateRoutineInput{
		Name:         req.Name,
		Template:     tpl,
		Schedule:     req.Schedule,
		Description:  req.Description,
		Instructions: req.Instructions,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	detail, err := h.d.GetAgentDetail(r.Context(), caller, agentID)
	if err != nil {
		writeError(w, err)
		return
	}
	for _, rt := range detail.Summary.Routines {
		if rt.Routine.Meta.Name == created.Meta.Name {
			writeJSON(w, http.StatusCreated, api.ToRoutineSummaryDTO(rt))
			return
		}
	}
	writeError(w, fleet.InternalErr("newly created routine missing from summary", nil))
}

func (h handlers) apiDeleteRoutine(w http.ResponseWriter, r *http.Request) {
	agentID, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	routineID, err := fleet.ParseRoutineID(r.PathValue("routine"))
	if err != nil {
		writeError(w, err)
		return
	}
	if err := h.d.DeleteRoutine(r.Context(), callerFromRequest(r), agentID, routineID); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agent_id": agentID, "deleted": routineID})
}

func (h handlers) apiGetRoutineSource(w http.ResponseWriter, r *http.Request) {
	agentID, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	routineID, err := fleet.ParseRoutineID(r.PathValue("routine"))
	if err != nil {
		writeError(w, err)
		return
	}
	p, content, err := h.d.GetRoutineSource(callerFromRequest(r), agentID, routineID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.RoutineSourceResponse{Path: p, Content: content})
}

func (h handlers) apiPutRoutineSource(w http.ResponseWriter, r *http.Request) {
	agentID, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	routineID, err := fleet.ParseRoutineID(r.PathValue("routine"))
	if err != nil {
		writeError(w, err)
		return
	}
	var req api.UpdateRoutineSourceRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	updated, err := h.d.UpdateRoutineSource(callerFromRequest(r), agentID, routineID, req.Content)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agent_id": agentID, "name": updated.Meta.Name})
}

func (h handlers) apiTriggerRoutine(w http.ResponseWriter, r *http.Request) {
	agentID, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	routineID, err := fleet.ParseRoutineID(r.PathValue("routine"))
	if err != nil {
		writeError(w, err)
		return
	}
	var req api.TriggerAgentRequest
	if err := decodeJSON(r, &req, true); err != nil {
		writeError(w, err)
		return
	}
	trigger := fleet.TriggerManual
	if req.Trigger != nil {
		trigger = *req.Trigger
	}
	sess, err := h.d.TriggerRoutine(r.Context(), callerFromRequest(r), agentID, routineID, trigger, req.PromptOverride)
	if err != nil {
		writeError(w, err)
		return
	}
	if req.Wait {
		sess, err = h.d.WaitForSession(r.Context(), sess.ID)
		if err != nil {
			writeError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, api.ToSessionSummaryDTO(sess))
}

func (h handlers) apiPauseRoutine(w http.ResponseWriter, r *http.Request) {
	h.setRoutinePauseState(w, r, fleet.ActionPause)
}

func (h handlers) apiUnpauseRoutine(w http.ResponseWriter, r *http.Request) {
	h.setRoutinePauseState(w, r, fleet.ActionUnpause)
}

func (h handlers) setRoutinePauseState(w http.ResponseWriter, r *http.Request, action fleet.PauseAction) {
	agentID, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	routineID, err := fleet.ParseRoutineID(r.PathValue("routine"))
	if err != nil {
		writeError(w, err)
		return
	}
	rt, err := h.d.SetPaused(r.Context(), callerFromRequest(r), agentID, &routineID, action)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"agent_id":   agentID,
		"routine_id": routineID,
		"paused":     rt.ScheduleState.IsPaused(),
	})
}

// --- Sessions ---

func (h handlers) apiListSessions(w http.ResponseWriter, r *http.Request) {
	var agentID *fleet.AgentID
	if raw := strings.TrimSpace(r.URL.Query().Get("agent")); raw != "" {
		parsed, err := fleet.ParseAgentID(raw)
		if err != nil {
			writeError(w, err)
			return
		}
		agentID = &parsed
	}
	limit := parseIntQuery(r, "limit", 50, 1, 500)
	sessions, err := h.d.ListSessions(r.Context(), callerFromRequest(r), agentID, limit)
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]api.SessionSummaryDTO, len(sessions))
	for i, s := range sessions {
		out[i] = api.ToSessionSummaryDTO(s)
	}
	writeJSON(w, http.StatusOK, out)
}

func (h handlers) apiGetSession(w http.ResponseWriter, r *http.Request) {
	sess, events, artifacts, err := h.d.GetSessionDetail(r.Context(), callerFromRequest(r), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	evDTOs := make([]api.SessionEventDTO, len(events))
	for i, e := range events {
		evDTOs[i] = api.ToSessionEventDTO(e)
	}
	if artifacts == nil {
		artifacts = []fleet.ArtifactRecord{}
	}
	writeJSON(w, http.StatusOK, api.SessionDetailResponse{
		Session:   api.ToSessionSummaryDTO(sess),
		Events:    evDTOs,
		Artifacts: artifacts,
	})
}

func (h handlers) apiSessionRawLog(w http.ResponseWriter, r *http.Request) {
	slice, err := h.d.ReadRawLogTail(r.Context(), callerFromRequest(r), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.RawLogResponse{
		Raw:       slice.Raw,
		LogPath:   slice.LogPath,
		Truncated: slice.Truncated,
	})
}

func (h handlers) apiCancelSession(w http.ResponseWriter, r *http.Request) {
	sess, err := h.d.CancelSession(r.Context(), callerFromRequest(r), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.ToSessionSummaryDTO(sess))
}

func (h handlers) apiResumeSession(w http.ResponseWriter, r *http.Request) {
	var req api.ResumeSessionRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	sess, err := h.d.ResumeSession(r.Context(), callerFromRequest(r), r.PathValue("id"), req.Prompt)
	if err != nil {
		writeError(w, err)
		return
	}
	if req.Wait {
		sess, err = h.d.WaitForSession(r.Context(), sess.ID)
		if err != nil {
			writeError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, api.ToSessionSummaryDTO(sess))
}

func (h handlers) apiRateSession(w http.ResponseWriter, r *http.Request) {
	var req api.RateSessionRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	sess, err := h.d.RateSession(r.Context(), callerFromRequest(r), r.PathValue("id"), req.Rating, req.Note)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.ToSessionSummaryDTO(sess))
}

// --- Questions & notifications ---

func (h handlers) apiListQuestions(w http.ResponseWriter, r *http.Request) {
	var status *fleet.QuestionStatus
	if parseBoolQuery(r, "pending") {
		st := fleet.QuestionPending
		status = &st
	}
	limit := parseIntQuery(r, "limit", 100, 1, 500)
	list, err := h.d.ListQuestions(r.Context(), callerFromRequest(r), status, limit)
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]api.QuestionDTO, len(list))
	for i, q := range list {
		out[i] = api.ToQuestionDTO(q)
	}
	writeJSON(w, http.StatusOK, out)
}

func (h handlers) apiAsk(w http.ResponseWriter, r *http.Request) {
	var req api.AskRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	outcome, err := h.d.Ask(r.Context(), callerFromRequest(r), req.Body, req.Options, req.WaitSecs)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, outcome)
}

func (h handlers) apiAnswerQuestion(w http.ResponseWriter, r *http.Request) {
	qid, err := fleet.ParseQuestionID(r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	var req api.AnswerQuestionRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	q, resumed, err := h.d.AnswerQuestion(r.Context(), callerFromRequest(r), qid, req.Answer)
	if err != nil {
		writeError(w, err)
		return
	}
	var resumedID *fleet.SessionID
	if resumed != nil {
		id := resumed.ID
		resumedID = &id
	}
	writeJSON(w, http.StatusOK, api.AnswerQuestionResponse{
		Question:         api.ToQuestionDTO(q),
		ResumedSessionID: resumedID,
	})
}

func (h handlers) apiNotify(w http.ResponseWriter, r *http.Request) {
	var req api.NotifyRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	id, err := h.d.Notify(r.Context(), callerFromRequest(r), req.AgentID, req.Body)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]fleet.NotificationID{"id": id})
}

// --- Memory ---

func (h handlers) apiListMemory(w http.ResponseWriter, r *http.Request) {
	list, err := h.d.ListMemory(callerFromRequest(r))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h handlers) apiMemoryCharts(w http.ResponseWriter, r *http.Request) {
	charts, err := h.d.ListMemoryCharts(callerFromRequest(r))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, charts)
}

func (h handlers) apiReadMemory(w http.ResponseWriter, r *http.Request) {
	rel, err := fleet.ParseRelMemoryPath(r.URL.Query().Get("path"))
	if err != nil {
		writeError(w, err)
		return
	}
	content, err := h.d.ReadMemory(callerFromRequest(r), rel)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.MemoryFileResponse{Path: rel, Content: content})
}

func (h handlers) apiWriteMemory(w http.ResponseWriter, r *http.Request) {
	var req api.WriteMemoryRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	if err := h.d.WriteMemory(r.Context(), callerFromRequest(r), req.Path, req.Content); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]fleet.RelMemoryPath{"path": req.Path})
}

func (h handlers) apiAppendMemory(w http.ResponseWriter, r *http.Request) {
	var req api.AppendMemoryRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	rel, err := h.d.AppendMemory(r.Context(), callerFromRequest(r), req.Target, req.Note)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.AppendMemoryResponse{Path: rel})
}

func (h handlers) apiSearchMemory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	limit := parseIntQuery(r, "limit", 20, 1, 100)
	hits, err := h.d.SearchMemory(r.Context(), callerFromRequest(r), q, limit)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, hits)
}

// --- Metrics, artifacts, schedules ---

func (h handlers) apiListMetrics(w http.ResponseWriter, r *http.Request) {
	var agentID *fleet.AgentID
	if raw := strings.TrimSpace(r.URL.Query().Get("agent")); raw != "" {
		parsed, err := fleet.ParseAgentID(raw)
		if err != nil {
			writeError(w, err)
			return
		}
		agentID = &parsed
	}
	var namePtr *string
	if raw := strings.TrimSpace(r.URL.Query().Get("name")); raw != "" {
		namePtr = &raw
	}
	limit := parseIntQuery(r, "limit", 200, 1, 2000)
	pts, err := h.d.ListMetrics(r.Context(), callerFromRequest(r), agentID, namePtr, limit)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, pts)
}

func (h handlers) apiRecordMetric(w http.ResponseWriter, r *http.Request) {
	var req api.RecordMetricRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	pt, err := h.d.RecordMetric(r.Context(), callerFromRequest(r), req.AgentID, req.Name, req.Value, req.Unit, req.Tags)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"id": pt.ID})
}

func (h handlers) apiAddArtifact(w http.ResponseWriter, r *http.Request) {
	var req api.AddArtifactRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	art, err := h.d.AddArtifact(r.Context(), callerFromRequest(r), req.Kind, req.Label, req.Location)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"id": art.ID})
}

func (h handlers) apiListArtifacts(w http.ResponseWriter, r *http.Request) {
	arts, err := h.d.ListArtifacts(r.Context(), callerFromRequest(r), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, arts)
}

func (h handlers) apiListSchedules(w http.ResponseWriter, r *http.Request) {
	var st *fleet.OneShotStatus
	if parseBoolQuery(r, "pending") {
		p := fleet.OneShotPending
		st = &p
	}
	list, err := h.d.ListOneShots(r.Context(), callerFromRequest(r), st)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h handlers) apiAddSchedule(w http.ResponseWriter, r *http.Request) {
	var req api.AddScheduleRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	sched, err := h.d.AddOneShot(r.Context(), callerFromRequest(r), req.AgentID, req.RoutineID, req.RunAt, req.PromptOverride)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sched)
}

func (h handlers) apiCancelSchedule(w http.ResponseWriter, r *http.Request) {
	oid, err := fleet.ParseOneShotID(r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	cancelled, err := h.d.CancelOneShot(r.Context(), callerFromRequest(r), oid)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.CancelScheduleResponse{ID: oid, Cancelled: cancelled})
}

// --- WebSocket /api/live ---

func (h handlers) apiLiveWS(w http.ResponseWriter, r *http.Request) {
	// Host and Origin checks already ran in requireWebOperator before reaching this handler.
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

	evCh, unsub := h.d.SubscribeEvents()
	defer unsub()
	shutdownDone := h.d.ShutdownContext().Done()

	for {
		select {
		case <-ctx.Done():
			return
		case <-shutdownDone:
			_ = conn.Close(websocket.StatusGoingAway, "daemon shutting down")
			return
		case ev := <-evCh:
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
