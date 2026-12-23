package web

import (
	"net/http"
	"strings"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
)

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
	limit := parsePositiveIntQuery(r, "limit", 50, 500)
	skipsSince, err := parseSkipsSince(r)
	if err != nil {
		writeError(w, err)
		return
	}
	sessions, err := h.d.ListSessionsSince(r.Context(), callerFromRequest(r), agentID, limit, skipsSince)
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

// parseSkipsSince reads when to start listing checks that found nothing to do. Nil lists them all.
func parseSkipsSince(r *http.Request) (*fleet.Timestamp, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("skips_since"))
	if raw == "" {
		return nil, nil
	}
	return fleet.ParseOptionalRFC3339(&raw)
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
	if err := decodeJSON(r, &req); err != nil {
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
	if err := decodeJSON(r, &req); err != nil {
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

func (h handlers) apiListQuestions(w http.ResponseWriter, r *http.Request) {
	var status *fleet.QuestionStatus
	if parseBoolQuery(r, "pending") {
		st := fleet.QuestionPending
		status = &st
	}
	limit := parsePositiveIntQuery(r, "limit", 100, 500)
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
	if err := decodeJSON(r, &req); err != nil {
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
	if err := decodeJSON(r, &req); err != nil {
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
	if err := decodeJSON(r, &req); err != nil {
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
