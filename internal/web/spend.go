package web

import (
	"net/http"
	"strconv"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
)

func (h handlers) apiSpend(w http.ResponseWriter, r *http.Request) {
	days := 30
	if raw := r.URL.Query().Get("days"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, fleet.InvalidInput("days must be a number"))
			return
		}
		days = n
	}
	s, err := h.d.Spend(r.Context(), callerFromRequest(r), days, time.Now())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s)
}
