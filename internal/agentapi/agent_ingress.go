package agentapi

import (
	"net/http"

	"github.com/heihei0299/smokeping-go/internal/httplimit"
)

// agentIngress is the per-request rate-limit state derived from the client
// identity. ipKey keys both the request limiter and the auth-failure tracker.
type agentIngress struct {
	ipKey        string
	perIPBackoff bool
}

// admitAgentRequest enforces the shared agent transport policy, per-IP request
// limit, and per-IP authentication-failure backoff. The sync endpoint passes
// warnLoopback so a loopback proxy without a usable client address is reported
// once. It writes the rejection response and returns ok=false on failure.
func (s *Server) admitAgentRequest(w http.ResponseWriter, r *http.Request, rt *Config, warnLoopback bool) (agentIngress, bool) {
	if !agentTransportAllowed(r, rt) {
		httplimit.WriteAPIError(w, http.StatusForbidden, "agent API requires HTTPS or an explicit server.allow_insecure_agents setting")
		return agentIngress{}, false
	}
	identity := httplimit.ClientIdentityFor(r)
	if warnLoopback {
		httplimit.WarnLoopbackProxyOnce(&s.loopbackWarn, s.deps.Logger, r, identity)
	}
	ipKey := "ip:" + identity.Key
	if allowed, wait := s.agentIPLimit.Allow(ipKey); !allowed {
		w.Header().Set("Retry-After", httplimit.RetryAfterSeconds(wait))
		httplimit.WriteAPIError(w, http.StatusTooManyRequests, "too many requests")
		return agentIngress{}, false
	}
	// A local proxy that does not forward a client identity would otherwise
	// make every agent share the 127.0.0.1 bucket, letting one bad-token storm
	// block all agents. Keep the shared bucket under the request rate limit but
	// skip the per-IP authentication backoff for it.
	perIPBackoff := !identity.SharedLoopback
	if perIPBackoff {
		if allowed, wait := s.authFailures.Allow(ipKey); !allowed {
			w.Header().Set("Retry-After", httplimit.RetryAfterSeconds(wait))
			httplimit.WriteAPIError(w, http.StatusTooManyRequests, "too many authentication failures")
			return agentIngress{}, false
		}
	}
	return agentIngress{ipKey: ipKey, perIPBackoff: perIPBackoff}, true
}

// backoffAgentAuthFailure counts one failed authentication for the client
// identity and advertises the retry delay when a backoff is active.
func (s *Server) backoffAgentAuthFailure(w http.ResponseWriter, gate agentIngress) {
	if !gate.perIPBackoff {
		return
	}
	if delay := s.authFailures.Fail(gate.ipKey); delay > 0 {
		w.Header().Set("Retry-After", httplimit.RetryAfterSeconds(delay))
	}
}

// succeedAgentAuth clears the authentication-failure state for the client
// identity after a successful agent authentication.
func (s *Server) succeedAgentAuth(gate agentIngress) {
	if gate.perIPBackoff {
		s.authFailures.Success(gate.ipKey)
	}
}
