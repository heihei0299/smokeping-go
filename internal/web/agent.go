package web

import (
	"errors"
	"net/http"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentproto"
)

func (s *Server) handleAgentSync(w http.ResponseWriter, r *http.Request) {
	rt, ok := s.withRuntime(w)
	if !ok {
		return
	}
	if !agentTransportAllowed(r, rt) {
		writeAPIError(w, http.StatusForbidden, "agent API requires HTTPS or an explicit server.allow_insecure_agents setting")
		return
	}
	agentID, ok := authenticateAgent(rt, r.Header.Get("Authorization"))
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="smokeping-agent"`)
		writeAPIError(w, http.StatusUnauthorized, "invalid agent token")
		return
	}
	var req agentproto.SyncRequest
	if err := decodeJSON(w, r, &req, agentproto.MaxBodyBytes); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "request body is too large")
			return
		}
		writeAPIError(w, http.StatusBadRequest, "invalid JSON request: "+err.Error())
		return
	}
	if req.Protocol != agentproto.ProtocolVersion {
		writeAPIError(w, http.StatusBadRequest, "unsupported agent protocol version")
		return
	}
	if req.AgentID != agentID {
		writeAPIError(w, http.StatusForbidden, "agent_id does not match the authenticated token")
		return
	}
	if len(req.Results) > agentproto.MaxRoundsPerSync {
		writeAPIError(w, http.StatusRequestEntityTooLarge, "too many results in one sync")
		return
	}
	if s.deps.SyncAgent == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "agent sync is not available")
		return
	}
	resp, err := s.deps.SyncAgent(r.Context(), agentID, req)
	if err != nil {
		s.deps.Logger.Error("agent sync", "agent", agentID, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "failed to process agent sync")
		return
	}
	resp.Protocol = agentproto.ProtocolVersion
	resp.ServerTime = time.Now().UTC()
	resp.ConfigVersion = rt.Version
	writeJSON(w, http.StatusOK, resp)
}
