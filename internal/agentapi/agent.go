package agentapi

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
	"github.com/heihei0299/smokeping-go/internal/agentroutes"
	"github.com/heihei0299/smokeping-go/internal/httplimit"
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
	gate, ok := s.admitAgentRequest(w, r, rt, true)
	if !ok {
		return
	}
	proto, protoOK := agentProtocolVersion(r)
	if !protoOK {
		httplimit.WriteAPIError(w, http.StatusBadRequest, "unsupported agent protocol")
		return
	}
	signed := proto == agentauth.AuthProtocolVersion
	authIdent, body, ok := s.authenticateSyncRequest(w, r, rt, gate, requestID, signed)
	if !ok {
		return
	}
	agentID := authIdent.ID
	if allowed, wait := s.agentIDLimit.Allow("agent:" + agentID); !allowed {
		w.Header().Set("Retry-After", httplimit.RetryAfterSeconds(wait))
		httplimit.WriteAPIError(w, http.StatusTooManyRequests, "too many requests")
		return
	}
	req, ok := decodeSyncRequestFor(w, r, body, signed, agentID)
	if !ok {
		return
	}
	if s.deps.Sync == nil {
		httplimit.WriteAPIError(w, http.StatusServiceUnavailable, "agent sync is not available")
		return
	}
	// Acquire the DB concurrency slot only after the request body has been
	// decoded and validated. Slow uploads therefore cannot occupy all slots
	// and starve other agents. Release it before writing the response as well.
	sem, ok := s.acquireSyncSlot(w)
	if !ok {
		return
	}
	semHeld := sem != nil
	defer func() {
		if semHeld {
			<-sem
		}
	}()
	resp, err := s.deps.Sync(r.Context(), agentID, req)
	if semHeld {
		<-sem
		semHeld = false
	}
	if err != nil {
		s.deps.Logger.Error("agent sync", "agent", agentID, "err", err)
		httplimit.WriteAPIError(w, http.StatusInternalServerError, "failed to process agent sync")
		return
	}
	s.writeAgentSyncResponse(w, agentID, rt, receivedAt, resp)
}

// authenticateSyncRequest resolves the agent identity for a sync request,
// writing the unauthorized response itself on failure. Signed requests need
// the raw body bytes to verify the request signature before decoding.
func (s *Server) authenticateSyncRequest(w http.ResponseWriter, r *http.Request, rt *Config, gate agentIngress, requestID string, signed bool) (agentIdentity, []byte, bool) {
	var (
		agentID    string
		body       []byte
		authIdent  agentIdentity
		authReason string
		ok         bool
	)
	if signed {
		// The signature covers the body, so it must be read before the
		// request can be authenticated.
		raw, readErr := readSyncRequestBody(w, r)
		if readErr != nil {
			writeSyncDecodeError(w, readErr)
			return agentIdentity{}, nil, false
		}
		body = raw
		authIdent, ok, authReason = s.authenticateAgentV2(r.Context(), rt, r, body, agentroutes.SyncPath, time.Now(), true)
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
		s.backoffAgentAuthFailure(w, gate)
		w.Header().Set("WWW-Authenticate", `Bearer realm="smokeping-agent"`)
		if signed {
			w.Header().Set(agentauth.TimeHintHeader, strconv.FormatInt(time.Now().Unix(), 10))
			httplimit.WriteAPIError(w, http.StatusUnauthorized, "invalid agent signature")
		} else {
			httplimit.WriteAPIError(w, http.StatusUnauthorized, "invalid agent token")
		}
		return authIdent, body, false
	}
	s.succeedAgentAuth(gate)
	s.auditAgentAuth("sync", "ok", authIdent, agentID, requestID, "")
	return authIdent, body, true
}

// decodeSyncRequestFor decodes the sync request selected by the negotiated
// protocol and validates its protocol version, agent id, and result count.
func decodeSyncRequestFor(w http.ResponseWriter, r *http.Request, body []byte, signed bool, agentID string) (agentproto.SyncRequest, bool) {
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
		return agentproto.SyncRequest{}, false
	}
	if req.Protocol != agentproto.WireProtocolVersion {
		httplimit.WriteAPIError(w, http.StatusBadRequest, "unsupported agent protocol version")
		return agentproto.SyncRequest{}, false
	}
	if req.AgentID != agentID {
		httplimit.WriteAPIError(w, http.StatusForbidden, "agent_id does not match the authenticated token")
		return agentproto.SyncRequest{}, false
	}
	if len(req.Results) > agentproto.MaxRoundsPerSync {
		httplimit.WriteAPIError(w, http.StatusRequestEntityTooLarge, "too many results in one sync")
		return agentproto.SyncRequest{}, false
	}
	return req, true
}

// acquireSyncSlot takes one sync concurrency slot, writing the busy response
// when none is available. A nil channel means no slot is configured.
func (s *Server) acquireSyncSlot(w http.ResponseWriter) (chan struct{}, bool) {
	sem := s.syncSem
	if sem == nil {
		return nil, true
	}
	select {
	case sem <- struct{}{}:
		return sem, true
	default:
		w.Header().Set("Retry-After", "1")
		httplimit.WriteAPIError(w, http.StatusServiceUnavailable, "agent sync is busy")
		return nil, false
	}
}

// writeAgentSyncResponse stamps the response metadata, signs assignments,
// encodes the body, and writes the final success response.
func (s *Server) writeAgentSyncResponse(w http.ResponseWriter, agentID string, rt *Config, receivedAt time.Time, resp agentproto.SyncResponse) {
	resp.Protocol = agentproto.WireProtocolVersion
	resp.ServerReceivedAt = receivedAt
	// Sync implementations that snapshot their own runtime supply the version
	// paired with resp.Config; only older implementations fall back to the
	// request-entry runtime.
	if resp.ConfigVersion == "" {
		resp.ConfigVersion = rt.Version
	}
	if signer := s.agentSigner(); signer != nil {
		sig, err := agentauth.SignAssignments(signer, agentID, resp.ConfigVersion, resp.Config)
		if err != nil {
			s.deps.Logger.Error("sign agent assignments", "agent", agentID, "err", err)
			httplimit.WriteAPIError(w, http.StatusInternalServerError, "failed to process agent sync")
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
		httplimit.WriteAPIError(w, http.StatusInternalServerError, "failed to process agent sync")
		return
	}
	// ServerSentAt is sampled after serialization and immediately before the
	// response headers are written. Network/socket flush time after this
	// sample is not modeled and is a known residual in the NTP offset estimate.
	respBody, err = s.stampAgentSync(respBody, time.Now().UTC())
	if err != nil {
		s.deps.Logger.Error("stamp agent sync", "agent", agentID, "err", err)
		httplimit.WriteAPIError(w, http.StatusInternalServerError, "failed to process agent sync")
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
		httplimit.WriteAPIError(w, http.StatusRequestEntityTooLarge, "request body is too large")
	case errors.Is(err, errTooManySyncResults):
		httplimit.WriteAPIError(w, http.StatusRequestEntityTooLarge, "too many results in one sync")
	case errors.Is(err, errUnsupportedContentType):
		httplimit.WriteAPIError(w, http.StatusBadRequest, "Content-Type must be application/json")
	default:
		httplimit.WriteAPIError(w, http.StatusBadRequest, "invalid JSON request")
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
