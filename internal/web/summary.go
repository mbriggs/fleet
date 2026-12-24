package web

import (
	"net/http"

	"github.com/mbriggs/fleet/internal/api"
)

func (h handlers) apiSummary(w http.ResponseWriter, r *http.Request) {
	s, err := h.d.LatestSummary(r.Context(), callerFromRequest(r))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s)
}

func (h handlers) apiWriteSummary(w http.ResponseWriter, r *http.Request) {
	var req api.WriteSummaryRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	save := h.d.WriteSummary
	if req.Update {
		save = h.d.UpdateSummary
	}
	s, err := save(r.Context(), callerFromRequest(r), req.Body)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s)
}

func (h handlers) apiSummarySeen(w http.ResponseWriter, r *http.Request) {
	var req api.SummarySeenRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	day := r.PathValue("day")
	if err := h.d.MarkSummarySeen(r.Context(), callerFromRequest(r), day, req.Closed); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"day": day})
}
