package notify

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/alert"
	"github.com/heihei0299/smokeping-go/internal/config"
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
	err := s.SaveAlertStateAndOutbox(context.Background(), storage.AlertState{
		RuleName: "r", SeriesKey: "k", State: "firing", Since: created.Unix(),
		UpdatedAt: created.Unix(), ValueJSON: "{}",
	}, []storage.OutboxMessage{{
		DedupeKey: notifier + "|" + created.Format(time.RFC3339Nano),
		Notifier:  notifier, Event: "firing", Payload: payload, CreatedAt: created.Unix(),
	}})
	if err != nil {
		t.Fatal(err)
	}
}

func pendingAt(t *testing.T, s *storage.Store, now time.Time) []storage.OutboxEntry {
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
	n := config.Notifier{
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
	conf := map[string]config.Notifier{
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
	conf["hook"] = config.Notifier{Name: "hook", Type: "webhook", URL: srv.URL, Timeout: time.Second}

	d := New(s, func() map[string]config.Notifier { return conf }, nil)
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
	conf["bad"] = config.Notifier{Name: "bad", Type: "webhook", URL: srv.URL, Timeout: time.Second}
	srvFail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer srvFail.Close()
	conf["bad"] = config.Notifier{Name: "bad", Type: "webhook", URL: srvFail.URL, Timeout: time.Second}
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
	d := New(s, func() map[string]config.Notifier { return map[string]config.Notifier{} }, nil)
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

	payload, _ := json.Marshal(alert.Payload{
		Event: "firing", Rule: "loss-high", TargetTitle: "Core Router",
		TargetID: "router", Host: "127.0.0.1", Probe: "icmp", LossPct: 100,
		Text: "[FIRING] alert loss-high for Core Router: loss 100.0%",
	})
	n := config.Notifier{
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
	n := config.Notifier{Name: "hook", Type: "webhook", URL: srv.URL, Timeout: time.Second}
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
