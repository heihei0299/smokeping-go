package notify

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

func notifyStore(t *testing.T) *storage.Store {
	t.Helper()
	s, err := storage.Open(t.TempDir()+"/notify.db", storage.Retention{
		Raw: 48 * time.Hour, Rollup5m: 30 * 24 * time.Hour, Rollup1h: 365 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func enqueue(t *testing.T, s *storage.Store, created time.Time, notifier, payload string) {
	t.Helper()
	err := s.SaveAlertStateAndOutbox(context.Background(), model.AlertState{
		RuleName: "r", SeriesKey: "k", State: "firing", Since: created.Unix(),
		UpdatedAt: created.Unix(), ValueJSON: "{}",
	}, []model.OutboxMessage{{
		DedupeKey: notifier + "|" + created.Format(time.RFC3339Nano),
		Notifier:  notifier, Event: "firing", Payload: payload, CreatedAt: created.Unix(),
	}})
	if err != nil {
		t.Fatal(err)
	}
}

func pendingAt(t *testing.T, s *storage.Store, now time.Time) []model.OutboxEntry {
	t.Helper()
	entries, err := s.PendingOutbox(context.Background(), now, 100)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestWebhookDeliverySignatureAndHeaders(t *testing.T) {
	secret := "webhook-test-secret"
	payload := `{"event":"firing","rule":"loss","text":"target down"}`
	var gotBody string
	var gotSig, gotCustom string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotSig = r.Header.Get("X-SmokePing-Signature")
		gotCustom = r.Header.Get("X-Custom")
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("content-type = %q", r.Header.Get("Content-Type"))
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	n := settings.Notifier{
		Name: "hook", Type: "webhook", URL: srv.URL, Secret: secret,
		Headers: map[string]string{"X-Custom": "yes"}, Timeout: 2 * time.Second,
	}
	if err := deliver(context.Background(), n, []byte(payload)); err != nil {
		t.Fatal(err)
	}
	if gotBody != payload || gotCustom != "yes" {
		t.Fatalf("body=%q custom=%q", gotBody, gotCustom)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if gotSig != want {
		t.Fatalf("signature = %q, want %q", gotSig, want)
	}
}

func TestWebhookRetryThenSuccessAndPermanentFailure(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := base
	s := notifyStore(t)
	enqueue(t, s, base, "hook", `{"event":"firing","rule":"loss","text":"down"}`)
	conf := map[string]settings.Notifier{
		"hook": {Name: "hook", Type: "webhook", Timeout: time.Second},
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			http.Error(w, "temporary", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	conf["hook"] = settings.Notifier{Name: "hook", Type: "webhook", URL: srv.URL, Timeout: time.Second}

	d := New(s, func() map[string]settings.Notifier { return conf }, nil)
	d.SetClock(func() time.Time { return now })
	d.SetRetryPolicy(3, 10*time.Millisecond)

	for attempt := 0; attempt < 3; attempt++ {
		entries := pendingAt(t, s, now)
		if len(entries) != 1 {
			t.Fatalf("attempt %d: want one pending entry, got %d", attempt, len(entries))
		}
		if err := d.deliverEntry(context.Background(), entries[0]); err != nil {
			// Expected for the first two attempts.
			_ = err
		}
		if attempt < 2 {
			now = now.Add(50 * time.Millisecond)
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("server calls = %d", calls.Load())
	}
	if entries := pendingAt(t, s, now); len(entries) != 0 {
		t.Fatalf("delivered entry still pending: %+v", entries)
	}
	delivered, failed := d.Stats()
	if delivered != 1 || failed != 0 {
		t.Fatalf("stats delivered=%d failed=%d", delivered, failed)
	}

	// Permanent failure: always 500, max one attempt.
	calls.Store(0)
	enqueue(t, s, now.Add(time.Second), "bad", `{"event":"firing","rule":"loss","text":"down"}`)
	conf["bad"] = settings.Notifier{Name: "bad", Type: "webhook", URL: srv.URL, Timeout: time.Second}
	srvFail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer srvFail.Close()
	conf["bad"] = settings.Notifier{Name: "bad", Type: "webhook", URL: srvFail.URL, Timeout: time.Second}
	d.SetRetryPolicy(1, time.Millisecond)
	now = now.Add(2 * time.Second)
	entries := pendingAt(t, s, now)
	if len(entries) != 1 {
		t.Fatalf("want permanent-failure entry, got %d", len(entries))
	}
	if err := d.deliverEntry(context.Background(), entries[0]); err != nil {
		t.Fatal(err)
	}
	if entries := pendingAt(t, s, now.Add(time.Hour)); len(entries) != 0 {
		t.Fatalf("permanently failed entry must stop retrying: %+v", entries)
	}
	_, failed = d.Stats()
	if failed != 1 {
		t.Fatalf("failed counter = %d", failed)
	}
}

func TestMissingNotifierFailsPermanently(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s := notifyStore(t)
	enqueue(t, s, base, "gone", `{}`)
	d := New(s, func() map[string]settings.Notifier { return map[string]settings.Notifier{} }, nil)
	d.SetClock(func() time.Time { return base })
	entries := pendingAt(t, s, base)
	if len(entries) != 1 {
		t.Fatal("missing outbox row")
	}
	if err := d.deliverEntry(context.Background(), entries[0]); err != nil {
		t.Fatal(err)
	}
	if entries := pendingAt(t, s, base.Add(time.Hour)); len(entries) != 0 {
		t.Fatalf("entry with missing notifier should be permanently failed: %+v", entries)
	}
	if _, failed := d.Stats(); failed != 1 {
		t.Fatalf("failed counter = %d", failed)
	}
}

func TestSMTPDelivery(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	messageCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			errCh <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		r := bufio.NewReader(conn)
		w := bufio.NewWriter(conn)
		write := func(s string) {
			_, _ = w.WriteString(s)
			_ = w.Flush()
		}
		write("220 localhost ESMTP\r\n")
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				errCh <- err
				return
			}
			trimmed := strings.TrimRight(line, "\r\n")
			upper := strings.ToUpper(trimmed)
			switch {
			case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
				write("250 localhost\r\n")
			case strings.HasPrefix(upper, "MAIL FROM"), strings.HasPrefix(upper, "RCPT TO"):
				write("250 OK\r\n")
			case upper == "DATA":
				write("354 End data with <CR><LF>.<CR><LF>\r\n")
				var b strings.Builder
				for {
					dl, err := r.ReadString('\n')
					if err != nil {
						errCh <- err
						return
					}
					if strings.TrimRight(dl, "\r\n") == "." {
						break
					}
					b.WriteString(dl)
				}
				messageCh <- b.String()
				write("250 queued\r\n")
			case upper == "QUIT":
				write("221 Bye\r\n")
				errCh <- nil
				return
			default:
				write("250 OK\r\n")
			}
		}
	}()

	payload, _ := json.Marshal(map[string]any{
		"event": "firing", "rule": "loss-high", "target_title": "Core Router",
		"target_id": "router", "host": "127.0.0.1", "probe": "icmp", "loss_pct": 100,
		"text": "[FIRING] alert loss-high for Core Router: loss 100.0%",
	})
	n := settings.Notifier{
		Name: "mail", Type: "smtp", Host: ln.Addr().String(),
		From: "monitor@example.test", To: []string{"ops@example.test"},
		TLS: "none", Timeout: 3 * time.Second,
	}
	if err := deliver(context.Background(), n, payload); err != nil {
		t.Fatalf("smtp delivery: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("fake smtp server: %v", err)
	}
	msg := <-messageCh
	if !strings.Contains(msg, "From: monitor@example.test") ||
		!strings.Contains(msg, "To: ops@example.test") ||
		!strings.Contains(msg, "Subject:") ||
		!strings.Contains(msg, "Content-Transfer-Encoding: base64") {
		t.Fatalf("unexpected SMTP message:\n%s", msg)
	}
}

func TestSMTPAddressDefaults(t *testing.T) {
	cases := []struct {
		raw, tls, wantAddr, wantHost string
	}{
		{"mail.example.test", "", "mail.example.test:25", "mail.example.test"},
		{"mail.example.test", "tls", "mail.example.test:465", "mail.example.test"},
		{"mail.example.test:2525", "starttls", "mail.example.test:2525", "mail.example.test"},
		{"[::1]:587", "starttls", "[::1]:587", "::1"},
	}
	for _, tc := range cases {
		addr, host, err := smtpAddress(tc.raw, tc.tls)
		if err != nil {
			t.Errorf("%q: %v", tc.raw, err)
			continue
		}
		if addr != tc.wantAddr || host != tc.wantHost {
			t.Errorf("%q/%s = %q %q, want %q %q", tc.raw, tc.tls, addr, host, tc.wantAddr, tc.wantHost)
		}
	}
	if _, _, err := smtpAddress("", ""); err == nil {
		t.Error("empty SMTP host should fail")
	}
}

func TestWebhookTimeoutAndRedirectNotFollowed(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer srv.Close()
	n := settings.Notifier{Name: "hook", Type: "webhook", URL: srv.URL, Timeout: time.Second}
	if err := deliver(context.Background(), n, []byte("{}")); err == nil {
		t.Fatal("redirect response should not count as success")
	}
	if calls.Load() != 1 {
		t.Fatalf("redirect should not be followed, calls=%d", calls.Load())
	}

	var once sync.Once
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { time.Sleep(200 * time.Millisecond) })
		_, _ = w.Write([]byte("ok"))
	}))
	defer slow.Close()
	n.URL = slow.URL
	n.Timeout = 50 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 70*time.Millisecond)
	defer cancel()
	if err := deliver(ctx, n, []byte("{}")); err == nil {
		t.Fatal("slow webhook should fail on deadline")
	}
}

func TestPassCountsOnlyAdvancedStateAndRetriesWithoutResending(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s := notifyStore(t)
	enqueue(t, s, base, "hook", `{"event":"firing","rule":"loss","text":"down"}`)
	enqueue(t, s, base.Add(time.Second), "hook", `{"event":"firing","rule":"loss","text":"second"}`)

	var calls atomic.Int32
	var idemMu sync.Mutex
	var idem string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		idemMu.Lock()
		idem = r.Header.Get("Idempotency-Key")
		idemMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	conf := map[string]settings.Notifier{
		"hook": {Name: "hook", Type: "webhook", URL: srv.URL, Timeout: time.Second},
	}
	now := base.Add(2 * time.Second)
	entries := pendingAt(t, s, now)
	if len(entries) != 2 {
		t.Fatalf("want two pending entries, got %d", len(entries))
	}
	secondID := entries[1].ID
	if _, err := s.DB().Exec(fmt.Sprintf(`
		CREATE TRIGGER fail_second_outbox_update BEFORE UPDATE ON outbox
		WHEN OLD.id = %d BEGIN SELECT RAISE(ABORT, 'update failed'); END;`, secondID)); err != nil {
		t.Fatal(err)
	}
	d := New(s, func() map[string]settings.Notifier { return conf }, nil)
	d.SetClock(func() time.Time { return now })

	processed, err := d.pass(context.Background())
	if err == nil || processed != 1 {
		t.Fatalf("pass = (%d, %v), want (1, storage error)", processed, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("delivery calls = %d, want 2", calls.Load())
	}
	idemMu.Lock()
	gotIdem := idem
	idemMu.Unlock()
	if gotIdem == "" {
		t.Fatal("webhook delivery did not include an Idempotency-Key")
	}
	if _, err := s.DB().Exec(`DROP TRIGGER fail_second_outbox_update`); err != nil {
		t.Fatal(err)
	}
	processed, err = d.pass(context.Background())
	if err != nil || processed != 1 {
		t.Fatalf("retry pass = (%d, %v), want (1, nil)", processed, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("state retry resent notification: calls = %d", calls.Load())
	}
	if remaining := pendingAt(t, s, now.Add(time.Hour)); len(remaining) != 0 {
		t.Fatalf("entry still pending: %+v", remaining)
	}
	delivered, failed := d.Stats()
	if delivered != 2 || failed != 0 {
		t.Fatalf("stats delivered=%d failed=%d", delivered, failed)
	}
}

func TestSMTPQuitFailureAfterAcceptedDataIsSuccess(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	messageCh := make(chan string, 1)
	serverErr := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		r := bufio.NewReader(conn)
		w := bufio.NewWriter(conn)
		write := func(s string) {
			_, _ = w.WriteString(s)
			_ = w.Flush()
		}
		write("220 localhost ESMTP\r\n")
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				serverErr <- err
				return
			}
			upper := strings.ToUpper(strings.TrimRight(line, "\r\n"))
			switch {
			case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
				write("250 localhost\r\n")
			case strings.HasPrefix(upper, "MAIL FROM"), strings.HasPrefix(upper, "RCPT TO"):
				write("250 OK\r\n")
			case upper == "DATA":
				write("354 End data\r\n")
				var b strings.Builder
				for {
					dl, err := r.ReadString('\n')
					if err != nil {
						serverErr <- err
						return
					}
					if strings.TrimRight(dl, "\r\n") == "." {
						break
					}
					b.WriteString(dl)
				}
				messageCh <- b.String()
				write("250 queued\r\n")
				// Drop the connection instead of replying to QUIT. DATA was
				// already accepted, so delivery must still count as success.
				serverErr <- nil
				return
			default:
				write("250 OK\r\n")
			}
		}
	}()
	payload, _ := json.Marshal(map[string]any{"event": "firing", "rule": "loss", "text": "down"})
	n := settings.Notifier{
		Name: "mail", Type: "smtp", Host: ln.Addr().String(),
		From: "monitor@example.test", To: []string{"ops@example.test"},
		TLS: "none", Timeout: 3 * time.Second,
	}
	if err := deliver(context.Background(), n, payload); err != nil {
		t.Fatalf("delivery should succeed after 250 DATA: %v", err)
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("fake smtp server: %v", err)
	}
	select {
	case msg := <-messageCh:
		if !strings.Contains(msg, "Subject:") {
			t.Fatalf("unexpected message: %s", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("message was not captured")
	}
}

func TestSMTPPartialRecipientFailureStillDelivers(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	messageCh := make(chan string, 1)
	serverErr := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		r := bufio.NewReader(conn)
		w := bufio.NewWriter(conn)
		write := func(s string) {
			_, _ = w.WriteString(s)
			_ = w.Flush()
		}
		write("220 localhost ESMTP\r\n")
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				serverErr <- err
				return
			}
			upper := strings.ToUpper(strings.TrimRight(line, "\r\n"))
			switch {
			case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
				write("250 localhost\r\n")
			case strings.HasPrefix(upper, "RCPT TO"):
				if strings.Contains(strings.ToLower(upper), "bad@example.test") {
					write("550 mailbox unavailable\r\n")
				} else {
					write("250 OK\r\n")
				}
			case strings.HasPrefix(upper, "MAIL FROM"):
				write("250 OK\r\n")
			case upper == "DATA":
				write("354 End data\r\n")
				var b strings.Builder
				for {
					dl, err := r.ReadString('\n')
					if err != nil {
						serverErr <- err
						return
					}
					if strings.TrimRight(dl, "\r\n") == "." {
						break
					}
					b.WriteString(dl)
				}
				messageCh <- b.String()
				write("250 queued\r\n")
			case upper == "QUIT":
				write("221 Bye\r\n")
				serverErr <- nil
				return
			default:
				write("250 OK\r\n")
			}
		}
	}()
	payload, _ := json.Marshal(map[string]any{"event": "firing", "rule": "loss", "text": "down"})
	n := settings.Notifier{
		Name: "mail", Type: "smtp", Host: ln.Addr().String(),
		From: "monitor@example.test", To: []string{"bad@example.test", "good@example.test"},
		TLS: "none", Timeout: 3 * time.Second,
	}
	if err := deliverWithKey(context.Background(), n, payload, "dedupe-key-1"); err != nil {
		t.Fatalf("partial recipient failure should not fail delivery: %v", err)
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("fake smtp server: %v", err)
	}
	msg := <-messageCh
	if !strings.Contains(msg, "To: bad@example.test, good@example.test") ||
		!strings.Contains(msg, "Message-ID:") {
		t.Fatalf("unexpected message headers:\n%s", msg)
	}
}

func TestWebhookCannotOverrideSystemIdempotencyHeader(t *testing.T) {
	var gotKey, gotCustom string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("Idempotency-Key")
		gotCustom = r.Header.Get("X-Custom")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	n := settings.Notifier{
		Name: "hook", Type: "webhook", URL: srv.URL, Timeout: time.Second,
		Headers: map[string]string{
			"Idempotency-Key": "forged-by-config",
			"idempotency-key": "forged-lowercase",
			"X-Custom":        "preserved",
		},
	}
	if err := deliverWithKey(context.Background(), n, []byte(`{}`), "system-dedupe-key"); err != nil {
		t.Fatal(err)
	}
	if gotKey != "system-dedupe-key" {
		t.Fatalf("Idempotency-Key = %q, want system value", gotKey)
	}
	if gotCustom != "preserved" {
		t.Fatalf("custom header = %q", gotCustom)
	}
}

func TestDeliveredStateCommitSurvivesContextCancellation(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s := notifyStore(t)
	enqueue(t, s, base, "hook", `{"event":"firing","rule":"loss","text":"down"}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	d := New(s, func() map[string]settings.Notifier {
		return map[string]settings.Notifier{
			"hook": {Name: "hook", Type: "webhook", URL: "http://invalid.test", Timeout: time.Second},
		}
	}, nil)
	d.SetClock(func() time.Time { return base })
	calls := 0
	d.deliverFn = func(context.Context, settings.Notifier, []byte, string) error {
		calls++
		cancel() // shutdown cancels the parent immediately after delivery succeeds
		return nil
	}

	entries := pendingAt(t, s, base)
	if len(entries) != 1 {
		t.Fatalf("want one pending entry, got %d", len(entries))
	}
	if err := d.deliverEntry(ctx, entries[0]); err != nil {
		t.Fatalf("delivery state commit failed after cancellation: %v", err)
	}
	if calls != 1 {
		t.Fatalf("delivery calls = %d, want 1", calls)
	}
	if remaining := pendingAt(t, s, base.Add(time.Hour)); len(remaining) != 0 {
		t.Fatalf("delivered entry still pending after shutdown cancellation: %+v", remaining)
	}
	if delivered, failed := d.Stats(); delivered != 1 || failed != 0 {
		t.Fatalf("stats delivered=%d failed=%d", delivered, failed)
	}
}

func TestTerminalFailureStateMemoryPreventsResendAfterDBError(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s := notifyStore(t)
	enqueue(t, s, base, "bad", `{"event":"firing","rule":"loss","text":"down"}`)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer srv.Close()
	conf := map[string]settings.Notifier{
		"bad": {Name: "bad", Type: "webhook", URL: srv.URL, Timeout: time.Second},
	}
	d := New(s, func() map[string]settings.Notifier { return conf }, nil)
	d.SetClock(func() time.Time { return base })
	d.SetRetryPolicy(1, time.Millisecond)

	entries := pendingAt(t, s, base)
	if len(entries) != 1 {
		t.Fatalf("want one pending entry, got %d", len(entries))
	}
	if _, err := s.DB().Exec(fmt.Sprintf(`
		CREATE TRIGGER fail_terminal_outbox_update BEFORE UPDATE ON outbox
		WHEN OLD.id = %d BEGIN SELECT RAISE(ABORT, 'update failed'); END;`, entries[0].ID)); err != nil {
		t.Fatal(err)
	}
	if err := d.deliverEntry(context.Background(), entries[0]); err == nil {
		t.Fatal("expected terminal state write failure")
	}
	if calls.Load() != 1 {
		t.Fatalf("delivery calls after failed state write = %d, want 1", calls.Load())
	}
	if remaining := pendingAt(t, s, base); len(remaining) != 1 {
		t.Fatalf("failed state write should leave entry pending: %+v", remaining)
	}

	if _, err := s.DB().Exec(`DROP TRIGGER fail_terminal_outbox_update`); err != nil {
		t.Fatal(err)
	}
	if err := d.deliverEntry(context.Background(), entries[0]); err != nil {
		t.Fatalf("terminal state retry: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("terminal state retry resent notification: calls = %d", calls.Load())
	}
	if remaining := pendingAt(t, s, base.Add(time.Hour)); len(remaining) != 0 {
		t.Fatalf("entry still pending after terminal state retry: %+v", remaining)
	}
	if delivered, failed := d.Stats(); delivered != 0 || failed != 1 {
		t.Fatalf("stats delivered=%d failed=%d", delivered, failed)
	}
}

func TestTransientRetryStateWriteFailurePreventsResend(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s := notifyStore(t)
	enqueue(t, s, base, "hook", `{"event":"firing","rule":"loss","text":"down"}`)
	conf := map[string]settings.Notifier{
		"hook": {Name: "hook", Type: "webhook", URL: "http://invalid.test", Timeout: time.Second},
	}
	d := New(s, func() map[string]settings.Notifier { return conf }, nil)
	d.SetClock(func() time.Time { return base })
	d.SetRetryPolicy(5, time.Hour)
	var calls atomic.Int32
	d.deliverFn = func(context.Context, settings.Notifier, []byte, string) error {
		calls.Add(1)
		return fmt.Errorf("temporary delivery failure")
	}

	entries := pendingAt(t, s, base)
	if len(entries) != 1 {
		t.Fatalf("want one pending entry, got %d", len(entries))
	}
	if _, err := s.DB().Exec(fmt.Sprintf(`
		CREATE TRIGGER fail_retry_outbox_update BEFORE UPDATE ON outbox
		WHEN OLD.id = %d BEGIN SELECT RAISE(ABORT, 'retry update failed'); END;`, entries[0].ID)); err != nil {
		t.Fatal(err)
	}
	if err := d.deliverEntry(context.Background(), entries[0]); err == nil {
		t.Fatal("expected retry state write failure")
	}
	if calls.Load() != 1 {
		t.Fatalf("delivery calls after failed retry write = %d, want 1", calls.Load())
	}
	if remaining := pendingAt(t, s, base); len(remaining) != 1 || remaining[0].Attempts != 0 {
		t.Fatalf("failed retry write should leave old state pending: %+v", remaining)
	}

	if _, err := s.DB().Exec(`DROP TRIGGER fail_retry_outbox_update`); err != nil {
		t.Fatal(err)
	}
	if err := d.deliverEntry(context.Background(), entries[0]); err != nil {
		t.Fatalf("retry state retry: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("retry state update resent notification: calls = %d", calls.Load())
	}
	if remaining := pendingAt(t, s, base); len(remaining) != 0 {
		t.Fatalf("retry state was not advanced after recovery: %+v", remaining)
	}
	later := pendingAt(t, s, base.Add(2*time.Hour))
	if len(later) != 1 || later[0].Attempts != 1 {
		t.Fatalf("pending entry after backoff = %+v, want one entry with attempts=1", later)
	}
	if delivered, failed := d.Stats(); delivered != 0 || failed != 0 {
		t.Fatalf("stats delivered=%d failed=%d", delivered, failed)
	}
}

func TestConsecutiveRetryStateWriteFailuresDoNotResendOrBlockOtherEntries(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := base.Add(3 * time.Second)
	s := notifyStore(t)
	enqueue(t, s, base, "hook", `{"event":"firing","rule":"loss","text":"first"}`)
	enqueue(t, s, base.Add(time.Second), "hook", `{"event":"firing","rule":"loss","text":"second"}`)
	enqueue(t, s, base.Add(2*time.Second), "hook", `{"event":"firing","rule":"loss","text":"third"}`)
	conf := map[string]settings.Notifier{
		"hook": {Name: "hook", Type: "webhook", Timeout: time.Second},
	}
	d := New(s, func() map[string]settings.Notifier { return conf }, nil)
	d.SetClock(func() time.Time { return now })
	d.SetRetryPolicy(5, 10*time.Minute)
	var calls atomic.Int32
	d.deliverFn = func(_ context.Context, _ settings.Notifier, payload []byte, _ string) error {
		calls.Add(1)
		if strings.Contains(string(payload), `"text":"first"`) {
			return fmt.Errorf("temporary delivery failure")
		}
		return nil
	}

	entries := pendingAt(t, s, now)
	if len(entries) != 3 {
		t.Fatalf("want three pending entries, got %d", len(entries))
	}
	firstID := entries[0].ID
	if _, err := s.DB().Exec(fmt.Sprintf(`
		CREATE TRIGGER fail_retry_outbox_update BEFORE UPDATE ON outbox
		WHEN OLD.id = %d BEGIN SELECT RAISE(ABORT, 'retry update failed'); END;`, firstID)); err != nil {
		t.Fatal(err)
	}

	processed, err := d.pass(context.Background())
	if err == nil || processed != 2 {
		t.Fatalf("first pass = (%d, %v), want (2, storage error)", processed, err)
	}
	if calls.Load() != 3 {
		t.Fatalf("delivery calls after first pass = %d, want 3", calls.Load())
	}
	if delivered, failed := d.Stats(); delivered != 2 || failed != 0 {
		t.Fatalf("stats delivered=%d failed=%d, want 2/0", delivered, failed)
	}
	remaining := pendingAt(t, s, now)
	if len(remaining) != 1 || remaining[0].ID != firstID || remaining[0].Attempts != 0 {
		t.Fatalf("pending after first pass = %+v, want only first entry at attempts=0", remaining)
	}
	if pr, ok := d.pendingRetry(firstID); !ok || pr.attempts != 1 {
		t.Fatalf("pendingRetry = %+v, %v, want attempts=1", pr, ok)
	}

	// Repeated state-write failures must keep retrying only the state update,
	// never resending the already-failed notification.
	for i := 0; i < 3; i++ {
		processed, err := d.pass(context.Background())
		if err == nil || processed != 0 {
			t.Fatalf("failing pass %d = (%d, %v), want (0, storage error)", i, processed, err)
		}
		if calls.Load() != 3 {
			t.Fatalf("failing pass %d resent notification: calls=%d", i, calls.Load())
		}
	}

	// Another due notification still makes progress while the bad row fails.
	enqueue(t, s, now, "hook", `{"event":"firing","rule":"loss","text":"fourth"}`)
	processed, err = d.pass(context.Background())
	if err == nil || processed != 1 {
		t.Fatalf("pass with new entry = (%d, %v), want (1, storage error)", processed, err)
	}
	if calls.Load() != 4 {
		t.Fatalf("delivery calls after new entry = %d, want 4", calls.Load())
	}

	if _, err := s.DB().Exec(`DROP TRIGGER fail_retry_outbox_update`); err != nil {
		t.Fatal(err)
	}
	processed, err = d.pass(context.Background())
	if err != nil || processed != 1 {
		t.Fatalf("recovery pass = (%d, %v), want (1, nil)", processed, err)
	}
	if calls.Load() != 4 {
		t.Fatalf("recovery pass resent notification: calls=%d", calls.Load())
	}
	if _, ok := d.pendingRetry(firstID); ok {
		t.Fatal("pendingRetry was not cleared after successful state write")
	}
	var attempts int
	var nextUnix int64
	if err := s.DB().QueryRow(`SELECT attempts, next_attempt_at FROM outbox WHERE id=?`, firstID).Scan(&attempts, &nextUnix); err != nil {
		t.Fatal(err)
	}
	wantNext := now.Add(10 * time.Minute)
	if attempts != 1 || nextUnix != wantNext.Unix() {
		t.Fatalf("recovered outbox attempts=%d next=%v, want attempts=1 next=%v",
			attempts, time.Unix(nextUnix, 0).UTC(), wantNext)
	}
}

type manualRunTimer struct {
	c      chan time.Time
	resets chan time.Duration
}

func (t *manualRunTimer) C() <-chan time.Time { return t.c }

func (t *manualRunTimer) Stop() bool { return true }

func (t *manualRunTimer) Reset(delay time.Duration) bool {
	t.resets <- delay
	return true
}

func (t *manualRunTimer) fire() {
	t.c <- time.Now()
}

func newManualRunTimer() *manualRunTimer {
	return &manualRunTimer{
		c:      make(chan time.Time, 1),
		resets: make(chan time.Duration, 64),
	}
}

func startRun(t *testing.T, d *Dispatcher) (context.CancelFunc, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("Dispatcher.Run did not exit after context cancellation")
		}
	})
	return cancel, done
}

func waitTimerReset(t *testing.T, timer *manualRunTimer) time.Duration {
	t.Helper()
	select {
	case delay := <-timer.resets:
		return delay
	case <-time.After(time.Second):
		t.Fatal("Dispatcher.Run did not wait on its timer")
		return 0
	}
}

func TestRunRescansImmediatelyAfterPartialFailure(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := base.Add(2 * time.Second)
	s := notifyStore(t)
	enqueue(t, s, base, "hook", `{"event":"firing","rule":"loss","text":"first"}`)
	enqueue(t, s, base.Add(time.Second), "hook", `{"event":"firing","rule":"loss","text":"second"}`)
	entries := pendingAt(t, s, now)
	if len(entries) != 2 {
		t.Fatalf("want two pending entries, got %d", len(entries))
	}
	failingID := entries[1].ID
	if _, err := s.DB().Exec(fmt.Sprintf(`
		CREATE TRIGGER fail_second_outbox_update BEFORE UPDATE ON outbox
		WHEN OLD.id = %d BEGIN SELECT RAISE(ABORT, 'update failed'); END;`, failingID)); err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	conf := map[string]settings.Notifier{
		"hook": {Name: "hook", Type: "webhook", Timeout: time.Second},
	}
	d := New(s, func() map[string]settings.Notifier { return conf }, logger)
	d.SetClock(func() time.Time { return now })
	var calls atomic.Int32
	d.deliverFn = func(context.Context, settings.Notifier, []byte, string) error {
		calls.Add(1)
		return nil
	}
	timer := newManualRunTimer()
	d.newTimer = func(time.Duration) runTimer { return timer }

	cancel, done := startRun(t, d)
	delay := waitTimerReset(t, timer)
	if delay != runRetryInitial {
		t.Fatalf("treating partial failure as no progress: retry delay = %v, want %v", delay, runRetryInitial)
	}
	if calls.Load() != 2 {
		t.Fatalf("delivery calls before backoff = %d, want 2", calls.Load())
	}
	if delivered, failed := d.Stats(); delivered != 1 || failed != 0 {
		t.Fatalf("stats before backoff delivered=%d failed=%d, want 1/0", delivered, failed)
	}
	remaining := pendingAt(t, s, now)
	if len(remaining) != 1 || remaining[0].ID != failingID || remaining[0].Attempts != 0 {
		t.Fatalf("pending after partial failure = %+v, want only failing id %d", remaining, failingID)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Dispatcher.Run did not exit after cancellation")
	}
	if calls.Load() != 2 {
		t.Fatalf("state-write retry resent a notification: calls = %d", calls.Load())
	}
	if !strings.Contains(logs.String(), "notification outbox pass partially failed") ||
		!strings.Contains(logs.String(), "notification outbox pass failed") {
		t.Fatalf("Run did not rescan immediately after partial progress then enter backoff: %s", logs.String())
	}
}

func TestRunBackoffIsBoundedAndCapped(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s := notifyStore(t)
	enqueue(t, s, base, "hook", `{"event":"firing","rule":"loss","text":"down"}`)
	entries := pendingAt(t, s, base)
	if len(entries) != 1 {
		t.Fatalf("want one pending entry, got %d", len(entries))
	}
	if _, err := s.DB().Exec(fmt.Sprintf(`
		CREATE TRIGGER fail_delivered_update BEFORE UPDATE ON outbox
		WHEN OLD.id = %d BEGIN SELECT RAISE(ABORT, 'update failed'); END;`, entries[0].ID)); err != nil {
		t.Fatal(err)
	}
	d := New(s, func() map[string]settings.Notifier {
		return map[string]settings.Notifier{
			"hook": {Name: "hook", Type: "webhook", Timeout: time.Second},
		}
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.SetClock(func() time.Time { return base })
	var calls atomic.Int32
	d.deliverFn = func(context.Context, settings.Notifier, []byte, string) error {
		calls.Add(1)
		return nil
	}
	timer := newManualRunTimer()
	d.newTimer = func(time.Duration) runTimer { return timer }

	cancel, done := startRun(t, d)
	wantDelays := []time.Duration{
		runRetryInitial,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		runRetryMax,
		runRetryMax,
	}
	for i, want := range wantDelays {
		got := waitTimerReset(t, timer)
		if got != want {
			t.Fatalf("backoff reset %d = %v, want %v", i, got, want)
		}
		if i < len(wantDelays)-1 {
			timer.fire()
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("repeated state-write retries resent notification: calls = %d", calls.Load())
	}
	if delivered, failed := d.Stats(); delivered != 0 || failed != 0 {
		t.Fatalf("stats before recovery delivered=%d failed=%d, want 0/0", delivered, failed)
	}
	if remaining := pendingAt(t, s, base); len(remaining) != 1 || remaining[0].Attempts != 0 {
		t.Fatalf("pending outbox changed despite failed state writes: %+v", remaining)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Dispatcher.Run did not exit while waiting for backoff")
	}
}

func TestRunWakeTriggersImmediateScan(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s := notifyStore(t)
	d := New(s, func() map[string]settings.Notifier {
		return map[string]settings.Notifier{
			"hook": {Name: "hook", Type: "webhook", Timeout: time.Second},
		}
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.SetClock(func() time.Time { return base.Add(2 * time.Second) })
	delivered := make(chan struct{}, 1)
	var calls atomic.Int32
	d.deliverFn = func(context.Context, settings.Notifier, []byte, string) error {
		calls.Add(1)
		delivered <- struct{}{}
		return nil
	}
	timer := newManualRunTimer()
	d.newTimer = func(time.Duration) runTimer { return timer }

	cancel, done := startRun(t, d)
	if delay := waitTimerReset(t, timer); delay != runScanInterval {
		t.Fatalf("initial idle scan interval = %v, want %v", delay, runScanInterval)
	}
	enqueue(t, s, base, "hook", `{"event":"firing","rule":"loss","text":"down"}`)
	d.Wake()
	select {
	case <-delivered:
	case <-time.After(time.Second):
		t.Fatal("Wake did not trigger an immediate scan")
	}
	if delay := waitTimerReset(t, timer); delay != runScanInterval {
		t.Fatalf("post-progress scan interval = %v, want %v", delay, runScanInterval)
	}
	if calls.Load() != 1 {
		t.Fatalf("delivery calls = %d, want 1", calls.Load())
	}
	if delivered, failed := d.Stats(); delivered != 1 || failed != 0 {
		t.Fatalf("stats delivered=%d failed=%d, want 1/0", delivered, failed)
	}
	if remaining := pendingAt(t, s, base.Add(time.Hour)); len(remaining) != 0 {
		t.Fatalf("woken entry still pending: %+v", remaining)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Dispatcher.Run did not exit after cancellation")
	}
}
