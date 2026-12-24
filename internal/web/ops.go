package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/daemon"
	"github.com/mbriggs/fleet/internal/fleet"
)

func (h handlers) apiReview(w http.ResponseWriter, r *http.Request) {
	var req fleet.OpsReview
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	a, err := h.d.ReviewThread(r.Context(), callerFromRequest(r), r.PathValue("ref"), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (h handlers) apiOps(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
	list, err := h.d.OpsHistory(r.Context(), callerFromRequest(r), fleet.OpsFilter{Agent: q.Get("agent"), Action: q.Get("action"), Day: q.Get("day"), Thread: q.Get("thread"), Corrected: parseBoolQuery(r, "corrected"), Before: before, Limit: parsePositiveIntQuery(r, "limit", 100, 500)})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h handlers) apiCorrect(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var c fleet.OpsCorrection
	if err := decodeJSON(r, &c); err != nil {
		writeError(w, err)
		return
	}
	a, err := h.d.CorrectOps(r.Context(), callerFromRequest(r), id, c)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (h handlers) apiAccept(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	a, err := h.d.AcceptOps(r.Context(), callerFromRequest(r), id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (h handlers) apiOpsPolicy(w http.ResponseWriter, r *http.Request) {
	p, err := h.d.OpsPolicy(r.Context(), callerFromRequest(r))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (h handlers) apiOpsDecision(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	a, err := h.d.OpsDecision(r.Context(), callerFromRequest(r), id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (h handlers) apiSetOpsLevel(w http.ResponseWriter, r *http.Request) {
	var req fleet.OpsPolicy
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	p, err := h.d.SetOpsLevel(r.Context(), callerFromRequest(r), req.Level, req.Revision)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (h handlers) apiHumanOnly(w http.ResponseWriter, r *http.Request) {
	var req fleet.HumanOnlyChange
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	p, err := h.d.SetHumanOnly(r.Context(), callerFromRequest(r), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// Wrap mutations at registration, after ServeMux resolves path parameters.
// Reviews have their own atomic revision check and receipt.
type agentRoutes struct {
	*http.ServeMux
	d *daemon.Daemon
}

func (m agentRoutes) HandleFunc(pattern string, next func(http.ResponseWriter, *http.Request)) {
	if strings.HasPrefix(pattern, "GET ") || pattern == "POST /api/threads/{ref}/review" {
		m.ServeMux.HandleFunc(pattern, next)
		return
	}
	m.ServeMux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		caller := callerFromRequest(r)
		auth, ok := caller.AgentAuth()
		if !ok || !auth.Has(fleet.CapDispatchAgents) {
			next(w, r)
			return
		}
		a, err := opsRequest(r, pattern, auth)
		if err != nil {
			writeError(w, err)
			return
		}
		if err := m.d.BeginOpsAction(r.Context(), caller, &a, r.PathValue("ref")); err != nil {
			// Never hold back an immediate warning if audit storage fails.
			if pattern == "POST /api/notify" {
				slog.Error("notification audit failed", "error", err)
				next(w, r)
				return
			}
			writeError(w, err)
			return
		}
		out := &opsWriter{ResponseWriter: w, record: func(status int, v any) {
			switch resp := v.(type) {
			case api.SendMessageResponse:
				a.FollowUp = &resp.Session.ID
			case api.StartThreadResponse:
				a.FollowUp = &resp.Session.ID
			case api.ReplyThreadResponse:
				a.FollowUp = &resp.Session.ID
			case api.SessionSummaryDTO:
				a.FollowUp = &resp.ID
			}
			result := actionReceipt(status, v)
			if err := m.d.FinishOpsAction(r.Context(), &a, result); err != nil {
				slog.Error("Ops receipt failed", "action", a.ID, "error", err)
			}
		}}
		next(out, r)
	})
}

type opsWriter struct {
	http.ResponseWriter
	record func(int, any)
}

// Keep identifiers for drill-down without duplicating request or response bodies.
func actionReceipt(status int, v any) string {
	result := fmt.Sprintf("%d %s", status, http.StatusText(status))
	raw, _ := json.Marshal(v)
	var fields map[string]any
	if json.Unmarshal(raw, &fields) != nil {
		return result
	}
	for _, key := range []string{"code", "id", "session_id", "session", "thread", "path"} {
		val := fields[key]
		if obj, ok := val.(map[string]any); ok {
			val = obj["id"]
		}
		if val != nil {
			result += fmt.Sprintf(" %s=%v", key, val)
		}
	}
	return result
}

func opsRequest(r *http.Request, pattern string, auth fleet.SessionAuth) (fleet.OpsDecision, error) {
	raw, err := readBoundedJSONBody(r)
	if err != nil {
		return fleet.OpsDecision{}, err
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	var fields struct {
		Agent                                             fleet.AgentID `json:"agent_id"`
		Routine                                           string        `json:"routine_id"`
		RunAt                                             string        `json:"run_at"`
		Body, Detail, Label, Name, Kind, Key, State, Mode string
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &fields); err != nil {
			return fleet.OpsDecision{}, fleet.InvalidInput("invalid action body")
		}
	}
	if auth.ReviewOnly && pattern != "POST /api/notify" && (pattern != "POST /api/report" || fields.Kind != "outcome") {
		return fleet.OpsDecision{}, fleet.Forbidden("review routines may only record reviews, report outcomes and notify")
	}
	action := path.Base(pattern)
	a := fleet.OpsDecision{Target: r.Method + " " + r.URL.Path, Agent: fields.Agent}
	a.Action = action
	if name := r.PathValue("name"); name != "" {
		a.Agent = fleet.AgentID(name)
	}
	a.Reason = strings.TrimSpace(r.Header.Get("X-Fleet-Reason"))
	switch pattern {
	case "POST /api/notify", "POST /api/questions/ask":
		if a.Reason == "" {
			a.Reason = fields.Body
		}
	case "POST /api/report":
		a.Target = strings.TrimSpace(fields.Kind + " " + fields.Key + " " + fields.State)
		if a.Reason == "" {
			a.Reason = fields.Detail
		}
	case "POST /api/summary":
		if a.Reason == "" {
			a.Reason = "Wrote the daily summary."
		}
	case "POST /api/metrics":
		a.Target = fields.Name
	case "POST /api/artifacts":
		a.Target = fields.Label
	case "POST /api/schedules":
		a.Target = string(a.Agent) + " " + fields.RunAt + " " + fields.Routine
	case "POST /api/agents/{name}/routines":
		a.Target = string(a.Agent) + ":" + fields.Name
	case "DELETE /api/schedules/{id}":
		a.Action = "cancel-schedule"
	case "DELETE /api/agents/{name}/routines/{routine}":
		a.Action = "delete-routine"
	case "POST /api/threads", "POST /api/threads/{ref}/replies", "POST /api/agents/{name}/messages":
		a.Target = strings.TrimSpace(a.Target + " " + fields.Mode)
	}
	return a, nil
}
