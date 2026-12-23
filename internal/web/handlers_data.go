package web

import (
	"net/http"
	"strings"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
)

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
	writeJSON(w, http.StatusOK, api.MemoryFileResponse{Path: rel, Content: content, Revision: fleet.RevisionOf(content)})
}

func (h handlers) apiWriteMemory(w http.ResponseWriter, r *http.Request) {
	var req api.WriteMemoryRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	if err := h.d.WriteMemory(r.Context(), callerFromRequest(r), req.Path, req.Content, req.ExpectedRevision); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": req.Path, "revision": fleet.RevisionOf(req.Content)})
}

func (h handlers) apiAppendMemory(w http.ResponseWriter, r *http.Request) {
	var req api.AppendMemoryRequest
	if err := decodeJSON(r, &req); err != nil {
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
	limit := parsePositiveIntQuery(r, "limit", 20, 100)
	hits, err := h.d.SearchMemory(r.Context(), callerFromRequest(r), q, limit)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, hits)
}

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
	limit := parsePositiveIntQuery(r, "limit", 200, 2000)
	pts, err := h.d.ListMetrics(r.Context(), callerFromRequest(r), agentID, namePtr, limit, parsePositiveIntQuery(r, "per_name", 0, 2000))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, pts)
}

func (h handlers) apiRecordMetric(w http.ResponseWriter, r *http.Request) {
	var req api.RecordMetricRequest
	if err := decodeJSON(r, &req); err != nil {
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
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	art, err := h.d.AddArtifact(r.Context(), callerFromRequest(r), req.Kind, req.Label, req.Location, req.Thread)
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
	if err := decodeJSON(r, &req); err != nil {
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

func (h handlers) apiWork(w http.ResponseWriter, r *http.Request) {
	var agent *fleet.AgentID
	if raw := r.URL.Query().Get("agent"); raw != "" {
		id, err := fleet.ParseAgentID(raw)
		if err != nil {
			writeError(w, err)
			return
		}
		agent = &id
	}
	items, err := h.d.OpenWork(r.Context(), callerFromRequest(r), agent)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (h handlers) apiResolveWork(w http.ResponseWriter, r *http.Request) {
	var req api.ResolveWorkRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	if err := h.d.ResolveWork(r.Context(), callerFromRequest(r), req.Agent, req.Report, req.Revision); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, req.Report)
}

func (h handlers) apiReport(w http.ResponseWriter, r *http.Request) {
	var report api.ReportDTO
	if err := decodeJSON(r, &report); err != nil {
		writeError(w, err)
		return
	}
	if err := h.d.Report(r.Context(), callerFromRequest(r), report); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}
