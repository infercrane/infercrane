package controlapi

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/infercrane/infercrane/internal/changereport"
	"github.com/infercrane/infercrane/internal/domain"
)

// changes serves the change report: every change InferCrane tried on the
// caller's workspace in a time window, by outcome, with its recorded reason
// and the records that hold its evidence. It reads recorded state only, and
// only the caller's workspace. since and until bound the window (the last 24
// hours by default); endpoint narrows it to one endpoint, and an endpoint
// the workspace does not have is not found.
func (a API) changes(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(changereport.Store)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "change reports are not configured")
		return
	}
	query := r.URL.Query()
	now := time.Now().UTC()
	request := changereport.Request{Endpoint: query.Get("endpoint")}
	until := now
	if raw := query.Get("until"); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "until must be an RFC 3339 time")
			return
		}
		request.Until = parsed.UTC()
		// A time after the read is read as the read, so a length of time in
		// since counts back from there.
		if request.Until.Before(now) {
			until = request.Until
		}
	}
	if raw := query.Get("since"); raw != "" {
		parsed, err := changereport.ParseSince(raw, until)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", changeRequestProblem(err))
			return
		}
		request.Since = parsed
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	report, err := changereport.Load(r.Context(), store, actor.TenantID, request, changereport.Options{ManagedCompute: a.ManagedDeployments.Enabled, Now: now})
	switch {
	case errors.Is(err, changereport.ErrInvalidRequest):
		writeError(w, http.StatusBadRequest, "invalid_request", changeRequestProblem(err))
		return
	case errors.Is(err, changereport.ErrEndpointNotFound):
		// Never an empty report: a mistyped name must not read as a window
		// in which nothing was tried.
		writeError(w, http.StatusNotFound, "not_found", "endpoint was not found")
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, "internal", "the change report could not be assembled")
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func changeRequestProblem(err error) string {
	return strings.TrimPrefix(err.Error(), changereport.ErrInvalidRequest.Error()+": ")
}
