// Package notify delivers queued alert notifications with retries.
package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/smtp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/heihei0299/smokeping-go/internal/alert"
	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

const (
	defaultMaxAttempts = 5
	defaultBackoff     = 5 * time.Second
	maxBackoff         = 10 * time.Minute
)

// Dispatcher reads the outbox and delivers notifications sequentially. The
// configuration provider is called for every delivery so reloads take effect.
type Dispatcher struct {
	store       *storage.Store
	config      func() map[string]config.Notifier
	logger      *slog.Logger
	wake        chan struct{}
	maxAttempts int
	backoff     time.Duration

	mu  sync.Mutex
	now func() time.Time

	delivered atomic.Uint64
	failed    atomic.Uint64
}

// New creates a dispatcher. conf may return nil, in which case entries are
// permanently failed because their destination no longer exists.
func New(store *storage.Store, conf func() map[string]config.Notifier, logger *slog.Logger) *Dispatcher {
	if logger == nil {
		logger = slog.Default()
	}
	return &Dispatcher{
		store: store, config: conf, logger: logger,
		wake: make(chan struct{}, 1), maxAttempts: defaultMaxAttempts,
		backoff: defaultBackoff,
		now:     func() time.Time { return time.Now().UTC() },
	}
}

// SetClock replaces the clock for deterministic tests.
func (d *Dispatcher) SetClock(now func() time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.now = now
}

// SetRetryPolicy overrides retry count and base backoff, primarily for tests.
func (d *Dispatcher) SetRetryPolicy(maxAttempts int, base time.Duration) {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.maxAttempts = maxAttempts
	if base > 0 {
		d.backoff = base
	}
}

// Wake requests an immediate outbox scan.
func (d *Dispatcher) Wake() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// Stats returns process-lifetime delivery totals.
func (d *Dispatcher) Stats() (delivered, failed uint64) {
	return d.delivered.Load(), d.failed.Load()
}

func (d *Dispatcher) currentTime() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.now().UTC()
}

// Run blocks until ctx is cancelled.
func (d *Dispatcher) Run(ctx context.Context) {
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		processed, err := d.pass(ctx)
		if err != nil && ctx.Err() == nil {
			d.logger.Error("notification outbox pass failed", "err", err)
		}
		if processed > 0 && ctx.Err() == nil {
			// There may be more due entries.
			continue
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(time.Second)
		select {
		case <-ctx.Done():
			return
		case <-d.wake:
		case <-timer.C:
		}
	}
}

func (d *Dispatcher) pass(ctx context.Context) (int, error) {
	entries, err := d.store.PendingOutbox(ctx, d.currentTime(), 50)
	if err != nil {
		return 0, err
	}
	processed := 0
	for _, e := range entries {
		if ctx.Err() != nil {
			return processed, ctx.Err()
		}
		processed++
		if err := d.deliverEntry(ctx, e); err != nil && ctx.Err() == nil {
			d.logger.Error("notification delivery internal error", "id", e.ID, "err", err)
		}
	}
	return processed, nil
}

func (d *Dispatcher) deliverEntry(ctx context.Context, e storage.OutboxEntry) error {
	notifier, ok := d.lookup(e.Notifier)
	if !ok {
		d.failed.Add(1)
		return d.store.FailOutbox(ctx, e.ID, e.Attempts+1, "notifier is not configured")
	}
	timeout := notifier.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	dctx, cancel := context.WithTimeout(ctx, timeout)
	err := deliver(dctx, notifier, []byte(e.Payload))
	cancel()
	if err == nil {
		if err := d.store.MarkOutboxDelivered(ctx, e.ID, d.currentTime()); err != nil {
			return err
		}
		d.delivered.Add(1)
		return nil
	}
	if ctx.Err() != nil {
		// Shutdown or caller cancellation is not a delivery failure.
		return ctx.Err()
	}
	attempts := e.Attempts + 1
	if attempts >= d.maxAttempts {
		d.logger.Error("notification permanently failed", "id", e.ID, "notifier", e.Notifier, "attempts", attempts, "err", err)
		d.failed.Add(1)
		return d.store.FailOutbox(ctx, e.ID, attempts, err.Error())
	}
	delay := d.backoff << (attempts - 1)
	if delay > maxBackoff || delay <= 0 {
		delay = maxBackoff
	}
	next := d.currentTime().Add(delay)
	d.logger.Warn("notification attempt failed; will retry", "id", e.ID, "notifier", e.Notifier, "attempt", attempts, "next", next, "err", err)
	return d.store.RetryOutbox(ctx, e.ID, attempts, next, err.Error())
}

func (d *Dispatcher) lookup(name string) (config.Notifier, bool) {
	if d.config == nil {
		return config.Notifier{}, false
	}
	n, ok := d.config()[name]
	return n, ok
}

func deliver(ctx context.Context, n config.Notifier, payload []byte) error {
	switch n.Type {
	case "webhook":
		return deliverWebhook(ctx, n, payload)
	case "smtp":
		return deliverSMTP(ctx, n, payload)
	default:
		return fmt.Errorf("unsupported notifier type %q", n.Type)
	}
}

type webhookEnvelope struct {
	Event     string          `json:"event"`
	Rule      string          `json:"rule"`
	Text      string          `json:"text"`
	Payload   json.RawMessage `json:"-"`
	Delivered string          `json:"-"`
}

func deliverWebhook(ctx context.Context, n config.Notifier, payload []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.URL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build webhook request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "smokeping-go")
	for k, v := range n.Headers {
		req.Header.Set(k, v)
	}
	if n.Secret != "" {
		mac := hmac.New(sha256.New, []byte(n.Secret))
		_, _ = mac.Write(payload)
		req.Header.Set("X-SmokePing-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: n.AllowInsecure}, //nolint:gosec // explicitly configured per destination
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: 5 * time.Second,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("webhook request: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func deliverSMTP(ctx context.Context, n config.Notifier, payload []byte) error {
	var ev alert.Payload
	if err := json.Unmarshal(payload, &ev); err != nil {
		return fmt.Errorf("decode alert payload: %w", err)
	}
	hostPort, host, err := smtpAddress(n.Host, n.TLS)
	if err != nil {
		return err
	}
	dialer := &net.Dialer{Timeout: n.Timeout}
	var conn net.Conn
	if n.TLS == "tls" {
		td := &tls.Dialer{NetDialer: dialer, Config: &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}}
		conn, err = td.DialContext(ctx, "tcp", hostPort)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", hostPort)
	}
	if err != nil {
		return fmt.Errorf("smtp dial: %w", err)
	}
	// Bound every SMTP operation by the delivery context.
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		conn.Close()
		return fmt.Errorf("smtp handshake: %w", err)
	}
	defer c.Close()
	if n.TLS == "starttls" {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("smtp server does not advertise STARTTLS")
		}
		if err := c.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
			return fmt.Errorf("smtp starttls: %w", err)
		}
	}
	if n.Username != "" {
		if err := c.Auth(smtp.PlainAuth("", n.Username, n.Password, host)); err != nil {
			return fmt.Errorf("smtp auth: %w", err)
		}
	}
	if err := c.Mail(n.From); err != nil {
		return fmt.Errorf("smtp MAIL FROM: %w", err)
	}
	for _, to := range n.To {
		if err := c.Rcpt(to); err != nil {
			return fmt.Errorf("smtp RCPT TO: %w", err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("smtp DATA: %w", err)
	}
	msg := buildMail(n, ev)
	if _, err := w.Write(msg); err != nil {
		w.Close()
		return fmt.Errorf("smtp write message: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp finish message: %w", err)
	}
	if err := c.Quit(); err != nil {
		return fmt.Errorf("smtp quit: %w", err)
	}
	return nil
}

func smtpAddress(raw, tlsMode string) (hostPort, host string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", errors.New("empty smtp host")
	}
	if h, _, e := net.SplitHostPort(raw); e == nil {
		return raw, h, nil
	}
	h := strings.Trim(raw, "[]")
	switch {
	case strings.Contains(raw, ":"):
		return "", "", fmt.Errorf("invalid smtp host %q", raw)
	}
	port := 25
	if tlsMode == "tls" {
		port = 465
	}
	return net.JoinHostPort(h, strconv.Itoa(port)), h, nil
}

func buildMail(n config.Notifier, ev alert.Payload) []byte {
	subject := fmt.Sprintf("[SmokePing] %s: %s", strings.ToUpper(ev.Event), ev.Rule)
	if ev.TargetTitle != "" {
		subject += " - " + ev.TargetTitle
	}
	body := ev.Text
	if body == "" {
		body = subject
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(body))
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\n", n.From)
	fmt.Fprintf(&b, "To: %s\r\n", strings.Join(n.To, ", "))
	fmt.Fprintf(&b, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", subject))
	fmt.Fprintf(&b, "Date: %s\r\n", time.Now().UTC().Format(time.RFC1123Z))
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
	for len(encoded) > 76 {
		b.WriteString(encoded[:76])
		b.WriteString("\r\n")
		encoded = encoded[76:]
	}
	b.WriteString(encoded)
	b.WriteString("\r\n")
	return []byte(b.String())
}
