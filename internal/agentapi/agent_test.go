package agentapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/httplimit"
	"github.com/heihei0299/smokeping-go/internal/model"
)

func TestAgentSyncValidationFixedErrorsAndServerTime(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	var callStart time.Time
	syncFn := func(ctx context.Context, agentID string, req agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		callStart = time.Now().UTC()
		time.Sleep(60 * time.Millisecond)
		return agentproto.SyncResponse{Accepted: len(req.Results)}, nil
	}
	s := newTestServer(rt, syncFn)
	auth := "Bearer " + token
	valid := []byte(`{"protocol":1,"agent_id":"edge1"}`)

	before := time.Now().UTC()
	rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", valid, "application/json", auth, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid sync status = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp agentproto.SyncResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Protocol != agentproto.WireProtocolVersion || resp.ConfigVersion != "cfg-v1" {
		t.Fatalf("unexpected sync response: %+v", resp)
	}
	if resp.ServerReceivedAt.IsZero() || resp.ServerReceivedAt.After(callStart) || resp.ServerReceivedAt.Before(before.Add(-time.Millisecond)) {
		t.Fatalf("server_received_at=%v not captured at handler arrival (before=%v call=%v)", resp.ServerReceivedAt, before, callStart)
	}
	if resp.ServerTime.IsZero() || !resp.ServerTime.Equal(resp.ServerSentAt) {
		t.Fatalf("legacy server_time=%v does not match completion server_sent_at=%v", resp.ServerTime, resp.ServerSentAt)
	}
	if resp.ServerSentAt.Before(callStart) || resp.ServerSentAt.Sub(resp.ServerReceivedAt) < 50*time.Millisecond {
		t.Fatalf("server_sent_at=%v was not sampled after handler work (received=%v call=%v)",
			resp.ServerSentAt, resp.ServerReceivedAt, callStart)
	}

	cases := []struct {
		name        string
		body        []byte
		contentType string
		auth        string
		wantStatus  int
		wantBody    string
	}{
		{"malformed", []byte(`{"protocol":1,`), "application/json", auth, http.StatusBadRequest, "invalid JSON request"},
		{"unknown field", []byte(`{"protocol":1,"agent_id":"edge1","bogus":1}`), "application/json", auth, http.StatusBadRequest, "invalid JSON request"},
		{"missing content type", valid, "", auth, http.StatusBadRequest, "Content-Type must be application/json"},
		{"wrong content type", valid, "text/plain", auth, http.StatusBadRequest, "Content-Type must be application/json"},
		{"results not array", []byte(`{"protocol":1,"agent_id":"edge1","results":{}}`), "application/json", auth, http.StatusBadRequest, "invalid JSON request"},
		{"overlong token", valid, "application/json", "Bearer " + strings.Repeat("a", 5000), http.StatusUnauthorized, "invalid agent token"},
		{"body too large", bytes.Repeat([]byte(" "), agentproto.MaxBodyBytes+16), "application/json", auth, http.StatusRequestEntityTooLarge, "request body is too large"},
	}
	tooMany := append([]byte(`{"protocol":1,"agent_id":"edge1","results":[`), []byte(strings.Repeat("{},", agentproto.MaxRoundsPerSync))...)
	tooMany = append(tooMany, []byte("{}]}")...)
	cases = append(cases, struct {
		name        string
		body        []byte
		contentType string
		auth        string
		wantStatus  int
		wantBody    string
	}{"too many results", tooMany, "application/json", auth, http.StatusRequestEntityTooLarge, "too many results in one sync"})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", tc.body, tc.contentType, tc.auth, false)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Fatalf("body = %s, want %q", rec.Body.String(), tc.wantBody)
			}
			for _, leaked := range []string{"unexpected EOF", "cannot unmarshal", "invalid character", "MaxBytesError"} {
				if strings.Contains(rec.Body.String(), leaked) {
					t.Fatalf("decoder internals leaked in body: %s", rec.Body.String())
				}
			}
		})
	}
}

func TestAgentAuthFailureBackoffByIP(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	syncFn := func(ctx context.Context, agentID string, req agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
	}
	s := newTestServer(rt, syncFn)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s.authFailures = httplimit.NewAuthFailureTracker(2, time.Minute, 5*time.Minute)
	s.authFailures.Now = func() time.Time { return now }
	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)
	for i := 0; i < 2; i++ {
		if rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", "Bearer wrong", false); rec.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d status = %d", i, rec.Code)
		}
	}
	rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", "Bearer wrong", false)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("backoff status=%d retry=%q", rec.Code, rec.Header().Get("Retry-After"))
	}
	// Even the valid token is blocked during the per-IP backoff window.
	if rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", "Bearer "+token, false); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("valid token during backoff status = %d", rec.Code)
	}
	now = now.Add(2 * time.Minute)
	if rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", "Bearer "+token, false); rec.Code != http.StatusOK {
		t.Fatalf("valid token after backoff status = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", "Bearer wrong", false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("failure state not reset after success: status = %d", rec.Code)
	}
}

func TestLoopbackWithoutForwardedHeaderWarnsOnce(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	s := New(Deps{
		Config: func() *Config { return rt },
		Sync: func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
			return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
		},
		Logger: logger,
	})
	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)
	for i := 0; i < 3; i++ {
		rec := doAgentRequest(s, "127.0.0.1:4000", "", "203.0.113.7", "Bearer "+token, body)
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d status = %d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	if got := strings.Count(logs.String(), "loopback proxy request has no usable X-Forwarded-For"); got != 1 {
		t.Fatalf("shared loopback warning count = %d, logs=%s", got, logs.String())
	}
	if got := strings.Count(logs.String(), "X-Real-IP"); got != 0 {
		t.Fatalf("unexpected X-Real-IP trust warning: %s", logs.String())
	}
}

func TestLoopbackAgentSyncWithValidXFFDoesNotWarn(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	s := New(Deps{
		Config: func() *Config { return rt },
		Sync: func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
			return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
		},
		Logger: logger,
	})
	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)
	if rec := doAgentRequest(s, "127.0.0.1:4000", "203.0.113.7", "203.0.113.8", "Bearer "+token, body); rec.Code != http.StatusOK {
		t.Fatalf("agent sync status = %d body=%s", rec.Code, rec.Body.String())
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sync", bytes.NewReader(body))
	req.RemoteAddr = "127.0.0.1:4000"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Add("X-Forwarded-For", "203.0.113.7")
	req.Header.Add("X-Forwarded-For", "198.51.100.9")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("multi-header agent sync status = %d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(logs.String(), "loopback proxy request has no usable X-Forwarded-For") {
		t.Fatalf("valid XFF logged a loopback proxy warning: %s", logs.String())
	}
	if s.loopbackWarn.Load() {
		t.Fatal("valid XFF set the loopback warning flag")
	}
}

func TestLegacyAgentFormulaGetsServerCompletionTime(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	s := newTestServer(rt, func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		time.Sleep(60 * time.Millisecond)
		return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
	})
	started := time.Now().UTC()
	rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", []byte(`{"protocol":1,"agent_id":"edge1"}`), "application/json", "Bearer "+token, false)
	finished := time.Now().UTC()
	if rec.Code != http.StatusOK {
		t.Fatalf("sync status = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp agentproto.SyncResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.ServerTime.Equal(resp.ServerSentAt) {
		t.Fatalf("legacy server_time=%v, server_sent_at=%v", resp.ServerTime, resp.ServerSentAt)
	}
	// An old agent combines server_time with its local round-trip midpoint.
	// The server must return its completion time there so processing delay
	// does not bias the estimate negative.
	mid := started.Add(finished.Sub(started) / 2)
	if legacyOffset := resp.ServerTime.Sub(mid); legacyOffset <= 0 {
		t.Fatalf("legacy offset = %v, want positive completion-time bias (started=%v finished=%v server_time=%v)",
			legacyOffset, started, finished, resp.ServerTime)
	}
	// New agents use the four-timestamp NTP estimate, where processing cancels.
	ntpOffset := (resp.ServerReceivedAt.Sub(started) + resp.ServerSentAt.Sub(finished)) / 2
	if ntpOffset < -25*time.Millisecond || ntpOffset > 25*time.Millisecond {
		t.Fatalf("NTP offset = %v, want near zero despite 60ms server processing", ntpOffset)
	}
}

func TestAgentSyncLargeConfigStampsAfterEncoding(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	const count = 3000
	assignments := make([]model.Assignment, count)
	for i := range assignments {
		assignments[i] = model.Assignment{
			SeriesKey: strings.Repeat("s", 96), TargetID: "t", ProbeName: "p",
			Host: "example.test", AgentID: "edge1",
		}
	}
	s := newTestServer(rt, func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		time.Sleep(20 * time.Millisecond)
		return agentproto.SyncResponse{ConfigVersion: "cfg-v1", Config: assignments}, nil
	})
	started := time.Now().UTC()
	rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", []byte(`{"protocol":1,"agent_id":"edge1"}`), "application/json", "Bearer "+token, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("sync status = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp agentproto.SyncResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Config) != count {
		t.Fatalf("config len = %d, want %d", len(resp.Config), count)
	}
	if !resp.ServerTime.Equal(resp.ServerSentAt) {
		t.Fatalf("server_time=%v != server_sent_at=%v", resp.ServerTime, resp.ServerSentAt)
	}
	if resp.ServerSentAt.Before(started) || resp.ServerSentAt.Before(resp.ServerReceivedAt) {
		t.Fatalf("large response sent_at=%v not after start=%v received=%v",
			resp.ServerSentAt, started, resp.ServerReceivedAt)
	}
	if bytes.Contains(rec.Body.Bytes(), []byte(syncTimeSentinel.Format(syncTimeLayout))) {
		t.Fatal("response leaked timestamp sentinel")
	}

	// Stamping accepts an explicit send time after encoding, proving serialization
	// time can be excluded from the server_sent_at sample.
	body, err := encodeAgentSyncResponse(agentproto.SyncResponse{
		Protocol: agentproto.WireProtocolVersion, ServerReceivedAt: started,
		ConfigVersion: "cfg-v1", Config: assignments,
	})
	if err != nil {
		t.Fatal(err)
	}
	sentAt := time.Date(2026, 1, 1, 12, 0, 0, 987654321, time.UTC)
	body, err = stampAgentSyncTimes(body, sentAt)
	if err != nil {
		t.Fatalf("stampAgentSyncTimes: %v", err)
	}
	var stamped agentproto.SyncResponse
	if err := json.Unmarshal(body, &stamped); err != nil {
		t.Fatalf("stamped response is invalid JSON: %v", err)
	}
	if !stamped.ServerTime.Equal(sentAt) || !stamped.ServerSentAt.Equal(sentAt) {
		t.Fatalf("stamped times = %v / %v, want %v", stamped.ServerTime, stamped.ServerSentAt, sentAt)
	}
}

func TestAgentSyncResponseProcessingFailuresReturnFixed500AndReleaseSlot(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)
	auth := "Bearer " + token
	cases := []struct {
		name  string
		seam  func(s *Server, called *bool)
		label string
	}{
		{
			name: "encode failure",
			seam: func(s *Server, called *bool) {
				s.encodeAgentSyncFn = func(agentproto.SyncResponse) ([]byte, error) {
					*called = true
					return []byte(`{"partial":`), errors.New("encode boom")
				}
			},
			label: "encode",
		},
		{
			name: "stamp failure",
			seam: func(s *Server, called *bool) {
				s.stampAgentSyncFn = func([]byte, time.Time) ([]byte, error) {
					*called = true
					return []byte(`{"partial":`), errors.New("stamp boom")
				}
			},
			label: "stamp",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := agentRuntime(token)
			s := newTestServer(rt, func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
				return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
			})
			s.syncSem = make(chan struct{}, 1)
			called := false
			tc.seam(s, &called)

			rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", auth, false)
			if !called {
				t.Fatalf("%s seam was not called", tc.label)
			}
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500; body=%s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
				t.Fatalf("Content-Type = %q, want application/json; charset=utf-8", got)
			}
			if got := rec.Body.String(); got != "{\"error\":\"failed to process agent sync\"}\n" {
				t.Fatalf("body = %q, want fixed error without partial response data", got)
			}
			if len(s.syncSem) != 0 {
				t.Fatalf("sync semaphore still held after %s failure: len=%d", tc.label, len(s.syncSem))
			}

			s.encodeAgentSyncFn = nil
			s.stampAgentSyncFn = nil
			next := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", auth, false)
			if next.Code != http.StatusOK {
				t.Fatalf("follow-up sync status = %d, want 200; body=%s", next.Code, next.Body.String())
			}
		})
	}
}

func TestStampAgentSyncTimesRejectsMissingOrDuplicatePlaceholders(t *testing.T) {
	sentAt := time.Date(2026, 1, 1, 12, 0, 0, 987654321, time.UTC)
	sentinel, err := json.Marshal(syncTimeSentinel)
	if err != nil {
		t.Fatal(err)
	}
	placeholder := func(field string) string {
		return `"` + field + `":` + string(sentinel)
	}
	cases := []struct {
		name string
		body []byte
	}{
		{"missing both timestamp fields", []byte(`{"protocol":1}`)},
		{"missing server_time field", []byte(`{"protocol":1,` + placeholder("server_sent_at") + `}`)},
		{"missing server_sent_at field", []byte(`{"protocol":1,` + placeholder("server_time") + `}`)},
		{"server_time is not a placeholder", []byte(`{"protocol":1,"server_time":"2026-01-01T00:00:00.000000000Z",` + placeholder("server_sent_at") + `}`)},
		{"duplicate server_time placeholder", []byte(`{` + placeholder("server_time") + `,` + placeholder("server_time") + `,` + placeholder("server_sent_at") + `}`)},
		{"duplicate server_sent_at placeholder", []byte(`{` + placeholder("server_time") + `,` + placeholder("server_sent_at") + `,` + placeholder("server_sent_at") + `}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := stampAgentSyncTimes(tc.body, sentAt)
			if err == nil {
				t.Fatalf("stampAgentSyncTimes succeeded for invalid body: %s", out)
			}
			if !errors.Is(err, errSyncTimePlaceholders) {
				t.Fatalf("error = %v, want errSyncTimePlaceholders", err)
			}
			if out != nil {
				t.Fatalf("output = %q, want nil on error", out)
			}
		})
	}

	body, err := encodeAgentSyncResponse(agentproto.SyncResponse{
		Protocol: agentproto.WireProtocolVersion, ConfigVersion: "cfg-v1",
	})
	if err != nil {
		t.Fatal(err)
	}
	stamped, err := stampAgentSyncTimes(body, sentAt)
	if err != nil {
		t.Fatalf("stampAgentSyncTimes: %v", err)
	}
	var resp agentproto.SyncResponse
	if err := json.Unmarshal(stamped, &resp); err != nil {
		t.Fatalf("stamped response is invalid JSON: %v", err)
	}
	if !resp.ServerTime.Equal(sentAt) || !resp.ServerSentAt.Equal(sentAt) {
		t.Fatalf("stamped times = %v / %v, want %v", resp.ServerTime, resp.ServerSentAt, sentAt)
	}
	if bytes.Contains(stamped, []byte(syncTimeSentinel.Format(syncTimeLayout))) {
		t.Fatal("stamped response still contains the sentinel")
	}
}

func TestLoopbackSharedAuthFailuresDoNotBlockAllAgents(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	s := newTestServer(rt, func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
	})
	s.authFailures = httplimit.NewAuthFailureTracker(2, time.Minute, 5*time.Minute)
	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)

	for i := 0; i < 5; i++ {
		rec := doAgentRequest(s, "127.0.0.1:4000", "", "", "Bearer wrong", body)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("shared loopback failure %d status = %d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	if rec := doAgentRequest(s, "127.0.0.1:4000", "", "", "Bearer "+token, body); rec.Code != http.StatusOK {
		t.Fatalf("valid agent blocked by shared loopback failures: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// A proxy-provided client identity still gets per-IP backoff, and changing
	// the attacker-controlled left side of XFF does not create a new bucket.
	for i := 0; i < 2; i++ {
		xff := "203.0.113.50, 198.51.100.9"
		if i == 1 {
			xff = "203.0.113.51, 198.51.100.9"
		}
		if rec := doAgentRequest(s, "127.0.0.1:4000", xff, "", "Bearer wrong", body); rec.Code != http.StatusUnauthorized {
			t.Fatalf("forwarded failure %d status = %d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	rec := doAgentRequest(s, "127.0.0.1:4000", "203.0.113.52, 198.51.100.9", "", "Bearer wrong", body)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("forwarded identity backoff status=%d retry=%q", rec.Code, rec.Header().Get("Retry-After"))
	}
}

func TestAgentSyncConcurrencyLimit(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	syncFn := func(ctx context.Context, agentID string, req agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
	}
	s := newTestServer(rt, syncFn)
	s.syncSem = make(chan struct{}, 1)
	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)
	auth := "Bearer " + token
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", auth, false)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first sync did not reach handler")
	}
	busy := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", auth, false)
	if busy.Code != http.StatusServiceUnavailable || !strings.Contains(busy.Body.String(), "agent sync is busy") {
		t.Fatalf("concurrent request status=%d body=%s", busy.Code, busy.Body.String())
	}
	close(release)
	select {
	case rec := <-done:
		if rec.Code != http.StatusOK {
			t.Fatalf("first sync status = %d body=%s", rec.Code, rec.Body.String())
		}
	case <-time.After(time.Second):
		t.Fatal("first sync did not finish")
	}
}

type gateReader struct {
	data    []byte
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newGateReader(data []byte) *gateReader {
	return &gateReader{data: data, started: make(chan struct{}), release: make(chan struct{})}
}

func (g *gateReader) Read(p []byte) (int, error) {
	g.once.Do(func() {
		close(g.started)
		<-g.release
	})
	if len(g.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, g.data)
	g.data = g.data[n:]
	return n, nil
}

func TestSlowUploadDoesNotHoldSyncSlot(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	s := newTestServer(rt, func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
	})
	s.syncSem = make(chan struct{}, 1)
	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)

	gate := newGateReader(body)
	slowReq := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sync", gate)
	slowReq.RemoteAddr = "127.0.0.1:4000"
	slowReq.Header.Set("Content-Type", "application/json")
	slowReq.Header.Set("Authorization", "Bearer "+token)
	slowRec := httptest.NewRecorder()
	slowDone := make(chan struct{})
	go func() {
		s.ServeHTTP(slowRec, slowReq)
		close(slowDone)
	}()
	select {
	case <-gate.started:
	case <-time.After(time.Second):
		t.Fatal("slow upload did not reach body read")
	}

	// The blocked upload must not own the only DB slot.
	rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", "Bearer "+token, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("fast request during slow upload status=%d body=%s", rec.Code, rec.Body.String())
	}

	close(gate.release)
	select {
	case <-slowDone:
	case <-time.After(time.Second):
		t.Fatal("slow upload did not finish")
	}
	if slowRec.Code != http.StatusOK {
		t.Fatalf("slow upload status=%d body=%s", slowRec.Code, slowRec.Body.String())
	}
}

type blockingResponseWriter struct {
	header  http.Header
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingResponseWriter() *blockingResponseWriter {
	return &blockingResponseWriter{
		header:  make(http.Header),
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (w *blockingResponseWriter) Header() http.Header { return w.header }

func (w *blockingResponseWriter) WriteHeader(int) {}

func (w *blockingResponseWriter) Write(p []byte) (int, error) {
	w.once.Do(func() {
		close(w.started)
		<-w.release
	})
	return len(p), nil
}

func TestResponseWriteDoesNotHoldSyncSlot(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	s := newTestServer(rt, func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
	})
	s.syncSem = make(chan struct{}, 1)
	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sync", bytes.NewReader(body))
	req.RemoteAddr = "127.0.0.1:4000"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	w := newBlockingResponseWriter()
	done := make(chan struct{})
	go func() {
		s.ServeHTTP(w, req)
		close(done)
	}()
	select {
	case <-w.started:
	case <-time.After(time.Second):
		t.Fatal("first response did not block in Write")
	}

	// The DB slot was released before response serialization/write.
	rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", "Bearer "+token, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("request during blocked response status=%d body=%s", rec.Code, rec.Body.String())
	}
	close(w.release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("blocked response did not finish")
	}
}

func TestAgentAPIWithoutConfiguration(t *testing.T) {
	s := New(Deps{Logger: testLogger()})
	rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", []byte(`{"protocol":1,"agent_id":"edge1"}`), "application/json", "", false)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if got := rec.Body.String(); got != "{\"error\":\"configuration unavailable\"}\n" {
		t.Fatalf("body = %q", got)
	}
}

func TestAgentAuditEventsReported(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	var got []AgentAuditEvent
	s := New(Deps{
		Config: func() *Config { return rt },
		Sync: func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
			return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
		},
		RecordAudit: func(ev AgentAuditEvent) { got = append(got, ev) },
		Logger:      testLogger(),
	})
	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)
	if rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", "Bearer wrong", false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d", rec.Code)
	}
	if rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", "Bearer "+token, false); rec.Code != http.StatusOK {
		t.Fatalf("authorized status = %d body=%s", rec.Code, rec.Body.String())
	}
	if len(got) != 2 {
		t.Fatalf("audit events = %d, want 2: %+v", len(got), got)
	}
	if got[0].Outcome != "unauthorized" || got[1].Outcome != "ok" || got[1].Operation != "sync" || got[1].AgentID != "edge1" {
		t.Fatalf("unexpected audit events: %+v", got)
	}
}
