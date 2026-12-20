package web

import (
	"net/http"
	"strings"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/daemon"
	"github.com/mbriggs/fleet/internal/fleet"
)

func (h handlers) apiListThreads(w http.ResponseWriter, r *http.Request) {
	filter := fleet.ThreadFilter{NeedsReview: parseBoolQuery(r, "needs_review"),
		IncludeClosed: parseBoolQuery(r, "include_closed") || parseBoolQuery(r, "all"),
		Limit:         parsePositiveIntQuery(r, "limit", 100, 500),
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("agent")); raw != "" {
		aid, err := fleet.ParseAgentID(raw)
		if err != nil {
			writeError(w, err)
			return
		}
		filter.AgentID = &aid
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("disposition")); raw != "" {
		disp, err := fleet.ParseThreadDisposition(raw)
		if err != nil {
			writeError(w, err)
			return
		}
		filter.OnlyDisposition = &disp
	}
	threads, err := h.d.ListThreads(r.Context(), callerFromRequest(r), filter)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, threads)
}

func (h handlers) apiStartThread(w http.ResponseWriter, r *http.Request) {
	var req api.StartThreadRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	thr, sess, err := h.d.StartThread(r.Context(), callerFromRequest(r), daemon.StartThreadReq{
		AgentID: req.AgentID,
		Key:     req.Key,
		Title:   req.Title,
		Body:    req.Body,
		Mode:    req.Mode,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.StartThreadResponse{
		Thread:  thr,
		Session: api.ToSessionSummaryDTO(sess),
	})
}

func (h handlers) apiGetThread(w http.ResponseWriter, r *http.Request) {
	detail, err := h.d.GetThreadDetail(r.Context(), callerFromRequest(r), r.PathValue("ref"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.ToThreadDetailDTO(detail))
}

func (h handlers) apiReplyThread(w http.ResponseWriter, r *http.Request) {
	var req api.ReplyThreadRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	post, sess, err := h.d.ReplyThread(r.Context(), callerFromRequest(r), daemon.ReplyThreadReq{
		Ref:  r.PathValue("ref"),
		Body: req.Body,
		Mode: req.Mode,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.ReplyThreadResponse{
		Post:    post,
		Session: api.ToSessionSummaryDTO(sess),
	})
}

func (h handlers) apiResolveThread(w http.ResponseWriter, r *http.Request) {
	var req api.ResolveThreadRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	thr, post, err := h.d.ResolveThread(r.Context(), callerFromRequest(r), r.PathValue("ref"), req.Disposition, req.Reason, req.Revision)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.ResolveThreadResponse{
		Thread: thr,
		Post:   post,
	})
}
