package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentauth"
	"github.com/heihei0299/smokeping-go/internal/agentproto"
)

// syncTimeLayout is a fixed-width UTC timestamp so server_time and
// server_sent_at can be stamped into the already-encoded JSON body.
const syncTimeLayout = "2006-01-02T15:04:05.000000000Z"

var syncTimeSentinel = time.Date(2000, 1, 1, 0, 0, 0, 123456789, time.UTC)

var (
	errInvalidJSONRequest     = errors.New("invalid JSON request")
	errUnsupportedContentType = errors.New("Content-Type must be application/json")
	errSyncBodyTooLarge       = errors.New("request body is too large")
	errTooManySyncResults     = errors.New("too many results in one sync")
	errSyncTimePlaceholders   = errors.New("agent sync response timestamp placeholders are invalid")
)

func (s *Server) handleAgentSync(w http.ResponseWriter, r *http.Request) {
	// Capture arrival time before decoding and database work so ServerTime is
	// a usable clock sample rather than a processing-completion timestamp.
	// This remains the handler's arrival sample: queueing before the handler
	// and kernel socket write latency after ServerSentAt cannot be observed
	// here and remain known residual bias in the four-timestamp NTP estimate.
	receivedAt := time.Now().UTC()
	rt, ok := s.withRuntime(w)
	if !ok {
		return
	}
	requestID := newAgentRequestID(w, r)
	if !agentTransportAllowed(r, rt) {
		writeAPIError(w, http.StatusForbidden, "agent API requires HTTPS or an explicit server.allow_insecure_agents setting")
		return
	}
	identity := clientIdentityFor(r)
	s.noteLoopbackProxy(r, identity)
	ipKey := "ip:" + identity.key
	if allowed, wait := s.agentIPLimit.allow(ipKey); !allowed {
		w.Header().Set("Retry-After", retryAfterSeconds(wait))
		writeAPIError(w, http.StatusTooManyRequests, "too many requests")
		return
	}
	// A local proxy that does not forward a client identity would otherwise
	// make every agent share the 127.0.0.1 bucket, letting one bad-token storm
	// block all agents. Keep the shared bucket under the request rate limit but
	// skip the per-IP authentication backoff for it.
	perIPBackoff := !identity.sharedLoopback
	if perIPBackoff {
		if allowed, wait := s.authFailures.allow(ipKey); !allowed {
			w.Header().Set("Retry-After", retryAfterSeconds(wait))
			writeAPIError(w, http.StatusTooManyRequests, "too many authentication failures")
			return
		}
	}
	proto, protoOK := agentProtocolVersion(r)
	if !protoOK {
		writeAPIError(w, http.StatusBadRequest, "unsupported agent protocol")
		return
	}
	signed := proto == agentauth.ProtocolVersion
	var (
		agentID    string
		body       []byte
		authIdent  agentIdentity
		authReason string
	)
	if signed {
		// The signature covers the body, so it must be read before the
		// request can be authenticated.
		raw, readErr := readSyncRequestBody(w, r)
		if readErr != nil {
			writeSyncDecodeError(w, readErr)
			return
		}
		body = raw
		authIdent, ok, authReason = s.authenticateAgentV2(r.Context(), rt, r, body, agentauth.SyncPath, time.Now(), true)
		agentID = authIdent.ID
	} else {
		agentID, ok = s.authenticateAgent(rt, r.Header.Get("Authorization"))
		if ok {
			if agentRequiresSignedAuth(rt.Agents[agentID]) {
				ok = false
				authReason = "agent requires signed authentication"
				agentID = ""
			} else if s.requestRequiresClientCert(rt) && !clientCertMatchesAgent(r, agentID) {
				ok = false
				authReason = "client certificate missing or mismatched"
				agentID = ""
			}
		} else {
			authReason = "invalid bearer token"
		}
		authIdent = agentIdentity{ID: agentID}
	}
	if !ok {
		s.auditAgentAuth("sync", "unauthorized", authIdent, agentID, requestID, authReason)
		if perIPBackoff {
			if delay := s.authFailures.fail(ipKey); delay > 0 {
				w.Header().Set("Retry-After", retryAfterSeconds(delay))
			}
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="smokeping-agent"`)
		if signed {
			w.Header().Set(agentauth.TimeHintHeader, strconv.FormatInt(time.Now().Unix(), 10))
			writeAPIError(w, http.StatusUnauthorized, "invalid agent signature")
		} else {
			writeAPIError(w, http.StatusUnauthorized, "invalid agent token")
		}
		return
	}
	if perIPBackoff {
		s.authFailures.success(ipKey)
	}
	s.auditAgentAuth("sync", "ok", authIdent, agentID, requestID, "")
	if allowed, wait := s.agentIDLimit.allow("agent:" + agentID); !allowed {
		w.Header().Set("Retry-After", retryAfterSeconds(wait))
		writeAPIError(w, http.StatusTooManyRequests, "too many requests")
		return
	}
	var (
		req agentproto.SyncRequest
		err error
	)
	if signed {
		req, err = decodeSyncBody(r, body)
	} else {
		req, err = decodeSyncRequest(w, r)
	}
	if err != nil {
		writeSyncDecodeError(w, err)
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
	// Acquire the DB concurrency slot only after the request body has been
	// decoded and validated. Slow uploads therefore cannot occupy all slots
	// and starve other agents. Release it before writing the response as well.
	sem := s.syncSem
	semHeld := false
	if sem != nil {
		select {
		case sem <- struct{}{}:
			semHeld = true
		default:
			w.Header().Set("Retry-After", "1")
			writeAPIError(w, http.StatusServiceUnavailable, "agent sync is busy")
			return
		}
	}
	defer func() {
		if semHeld {
			<-sem
		}
	}()
	resp, err := s.deps.SyncAgent(r.Context(), agentID, req)
	if semHeld {
		<-sem
		semHeld = false
	}
	if err != nil {
		s.deps.Logger.Error("agent sync", "agent", agentID, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "failed to process agent sync")
		return
	}
	resp.Protocol = agentproto.ProtocolVersion
	resp.ServerReceivedAt = receivedAt
	resp.ConfigVersion = rt.Version
	if signer := s.agentSigner(); signer != nil {
		sig, err := agentauth.SignAssignments(signer, agentID, resp.ConfigVersion, resp.Config)
		if err != nil {
			s.deps.Logger.Error("sign agent assignments", "agent", agentID, "err", err)
			writeAPIError(w, http.StatusInternalServerError, "failed to process agent sync")
			return
		}
		resp.AssignmentsSignature = sig
	}
	// Encode the full response (including a large assignment list) before
	// sampling the send timestamp. Serialization time must not bias the
	// four-timestamp clock estimate reported to the agent.
	respBody, err := s.encodeAgentSync(resp)
	if err != nil {
		s.deps.Logger.Error("encode agent sync", "agent", agentID, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "failed to process agent sync")
		return
	}
	// ServerSentAt is sampled after serialization and immediately before the
	// response headers are written. Network/socket flush time after this
	// sample is not modeled and is a known residual in the NTP offset estimate.
	respBody, err = s.stampAgentSync(respBody, time.Now().UTC())
	if err != nil {
		s.deps.Logger.Error("stamp agent sync", "agent", agentID, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "failed to process agent sync")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(respBody)
}

func (s *Server) encodeAgentSync(resp agentproto.SyncResponse) ([]byte, error) {
	if s.encodeAgentSyncFn != nil {
		return s.encodeAgentSyncFn(resp)
	}
	return encodeAgentSyncResponse(resp)
}

func (s *Server) stampAgentSync(body []byte, sentAt time.Time) ([]byte, error) {
	if s.stampAgentSyncFn != nil {
		return s.stampAgentSyncFn(body, sentAt)
	}
	return stampAgentSyncTimes(body, sentAt)
}

// encodeAgentSyncResponse pre-encodes the response with fixed-width timestamp
// placeholders. The caller stamps both server_time (legacy completion time)
// and server_sent_at right before writing the body.
func encodeAgentSyncResponse(resp agentproto.SyncResponse) ([]byte, error) {
	resp.ServerTime = syncTimeSentinel
	resp.ServerSentAt = syncTimeSentinel
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(true)
	if err := enc.Encode(resp); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func stampAgentSyncTimes(body []byte, sentAt time.Time) ([]byte, error) {
	sentinel, err := json.Marshal(syncTimeSentinel)
	if err != nil {
		return nil, fmt.Errorf("%w: encode sentinel: %v", errSyncTimePlaceholders, err)
	}
	stamp, err := json.Marshal(sentAt.UTC().Format(syncTimeLayout))
	if err != nil {
		return nil, fmt.Errorf("%w: encode timestamp: %v", errSyncTimePlaceholders, err)
	}
	type placeholder struct {
		field   string
		needle  []byte
		replace []byte
	}
	placeholders := make([]placeholder, 0, 2)
	for _, field := range []string{"server_time", "server_sent_at"} {
		placeholders = append(placeholders, placeholder{
			field:   field,
			needle:  []byte(`"` + field + `":` + string(sentinel)),
			replace: []byte(`"` + field + `":` + string(stamp)),
		})
	}
	for _, p := range placeholders {
		if count := bytes.Count(body, p.needle); count != 1 {
			return nil, fmt.Errorf("%w: field %s placeholder appears %d times, want exactly 1",
				errSyncTimePlaceholders, p.field, count)
		}
	}
	out := body
	for _, p := range placeholders {
		replaced := bytes.Replace(out, p.needle, p.replace, 1)
		if bytes.Equal(replaced, out) {
			return nil, fmt.Errorf("%w: field %s was not replaced", errSyncTimePlaceholders, p.field)
		}
		out = replaced
	}
	for _, p := range placeholders {
		if bytes.Contains(out, p.needle) {
			return nil, fmt.Errorf("%w: field %s placeholder remains after stamping", errSyncTimePlaceholders, p.field)
		}
		if count := bytes.Count(out, p.replace); count != 1 {
			return nil, fmt.Errorf("%w: field %s stamped timestamp appears %d times, want exactly 1",
				errSyncTimePlaceholders, p.field, count)
		}
	}
	return out, nil
}

// writeSyncDecodeError maps a sync request decoding failure to its response.
func writeSyncDecodeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errSyncBodyTooLarge):
		writeAPIError(w, http.StatusRequestEntityTooLarge, "request body is too large")
	case errors.Is(err, errTooManySyncResults):
		writeAPIError(w, http.StatusRequestEntityTooLarge, "too many results in one sync")
	case errors.Is(err, errUnsupportedContentType):
		writeAPIError(w, http.StatusBadRequest, "Content-Type must be application/json")
	default:
		writeAPIError(w, http.StatusBadRequest, "invalid JSON request")
	}
}

// readSyncRequestBody bounds and reads the complete sync body. Signed
// requests need the raw bytes to verify the signature before decoding.
func readSyncRequestBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, agentproto.MaxBodyBytes))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, errSyncBodyTooLarge
		}
		return nil, errInvalidJSONRequest
	}
	return body, nil
}

// decodeSyncRequest bounds the body, requires JSON, and counts the results
// array before unmarshalling individual rounds. Error text is deliberately
// fixed so Go decoder internals are never reflected to clients.
func decodeSyncRequest(w http.ResponseWriter, r *http.Request) (agentproto.SyncRequest, error) {
	body, err := readSyncRequestBody(w, r)
	if err != nil {
		return agentproto.SyncRequest{}, err
	}
	return decodeSyncBody(r, body)
}

// decodeSyncBody requires JSON and counts the results array before
// unmarshalling individual rounds.
func decodeSyncBody(r *http.Request, body []byte) (agentproto.SyncRequest, error) {
	var req agentproto.SyncRequest
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(media, "application/json") {
		return req, errUnsupportedContentType
	}
	var env struct {
		Protocol int             `json:"protocol"`
		AgentID  string          `json:"agent_id"`
		Version  string          `json:"version,omitempty"`
		Results  json.RawMessage `json:"results,omitempty"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&env); err != nil {
		return req, errInvalidJSONRequest
	}
	if err := ensureSingleJSONDocument(dec); err != nil {
		return req, errInvalidJSONRequest
	}
	req.Protocol, req.AgentID, req.Version = env.Protocol, env.AgentID, env.Version
	results := bytes.TrimSpace(env.Results)
	if len(results) > 0 && !bytes.Equal(results, []byte("null")) {
		count, err := countArrayItems(results)
		if err != nil {
			return req, errInvalidJSONRequest
		}
		if count > agentproto.MaxRoundsPerSync {
			return req, errTooManySyncResults
		}
		rdec := json.NewDecoder(bytes.NewReader(results))
		rdec.DisallowUnknownFields()
		if err := rdec.Decode(&req.Results); err != nil {
			return req, errInvalidJSONRequest
		}
		if err := ensureSingleJSONDocument(rdec); err != nil {
			return req, errInvalidJSONRequest
		}
	}
	return req, nil
}

func countArrayItems(raw []byte) (int, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return 0, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '[' {
		return 0, errInvalidJSONRequest
	}
	count := 0
	for dec.More() {
		var item json.RawMessage
		if err := dec.Decode(&item); err != nil {
			return 0, err
		}
		count++
		if count > agentproto.MaxRoundsPerSync {
			return count, nil
		}
	}
	if _, err := dec.Token(); err != nil {
		return 0, err
	}
	if err := ensureSingleJSONDocument(dec); err != nil {
		return 0, err
	}
	return count, nil
}

func ensureSingleJSONDocument(dec *json.Decoder) error {
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errInvalidJSONRequest
	}
	return nil
}
