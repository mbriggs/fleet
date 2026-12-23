package web

import (
	"errors"
	"io"
	"net/http"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/daemon"
	"github.com/mbriggs/fleet/internal/fleet"
)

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
	if err := decodeJSON(r, &req); err != nil {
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
	skipsSince, err := parseSkipsSince(r)
	if err == nil && skipsSince != nil {
		detail.Sessions, err = h.d.ListSessionsSince(r.Context(), callerFromRequest(r), &id, len(detail.Sessions), skipsSince)
	}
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
	limit := parsePositiveIntQuery(r, "sessions", 30, 200)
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
	if err := decodeJSON(r, &req); err != nil {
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
	if err := decodeOptionalJSON(r, &req); err != nil {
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
	writeJSON(w, http.StatusOK, api.ToAgentSource(p, content))
}

func (h handlers) apiPutAgentSource(w http.ResponseWriter, r *http.Request) {
	id, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	var req api.UpdateAgentSourceRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	updated, err := h.d.UpdateAgentSource(callerFromRequest(r), id, req.Content, req.ExpectedRevision)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": updated.Meta.Name, "revision": fleet.RevisionOf(req.Content)})
}

func (h handlers) apiPatchAgent(w http.ResponseWriter, r *http.Request) {
	id, err := fleet.ParseAgentID(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	var edit fleet.DefinitionEdit
	if err := decodeJSON(r, &edit); err != nil {
		writeError(w, err)
		return
	}
	p, content, err := h.d.EditAgent(callerFromRequest(r), id, edit)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.ToAgentSource(p, content))
}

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
	if err := decodeJSON(r, &req); err != nil {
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
	writeJSON(w, http.StatusOK, api.ToRoutineSource(p, content))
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
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	updated, err := h.d.UpdateRoutineSource(callerFromRequest(r), agentID, routineID, req.Content, req.ExpectedRevision)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agent_id": agentID, "name": updated.Meta.Name, "revision": fleet.RevisionOf(req.Content)})
}

func (h handlers) apiPatchRoutine(w http.ResponseWriter, r *http.Request) {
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
	var edit fleet.DefinitionEdit
	if err := decodeJSON(r, &edit); err != nil {
		writeError(w, err)
		return
	}
	p, content, err := h.d.EditRoutine(callerFromRequest(r), agentID, routineID, edit)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.ToRoutineSource(p, content))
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
	if err := decodeOptionalJSON(r, &req); err != nil {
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
