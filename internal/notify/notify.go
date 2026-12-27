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

	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

const (
	defaultMaxAttempts = 5
	defaultBackoff     = 5 * time.Second
	maxBackoff         = 10 * time.Minute
	stateCommitTimeout = 5 * time.Second
	runScanInterval    = time.Second
	runRetryInitial    = time.Second
	runRetryMax        = 30 * time.Second
)

type runTimer interface {
	C() <-chan time.Time
	Stop() bool
	Reset(time.Duration) bool
}

type realRunTimer struct {
	*time.Timer
}

func (t realRunTimer) C() <-chan time.Time { return t.Timer.C }

func newRunTimer(delay time.Duration) runTimer {
	return realRunTimer{Timer: time.NewTimer(delay)}
}

type pendingFailure struct {
	attempts int
	errMsg   string
}

// pendingFailure and pendingRetry are process-local records used only to retry
// an outbox state transition after a delivery outcome has already been decided.
// They are not persisted. Delivery is therefore at-least-once: a crash or
// restart between an external send and the committed outbox update can resend
// the notification, and losing these records also loses the in-memory retry
// attempts/backoff metadata. Receivers should use the stable dedupe key for
// idempotency; this package does not provide exactly-once delivery.
type pendingRetry struct {
	attempts int
	next     time.Time
	errMsg   string
}

// OutboxStore is the outbox persistence surface used by the dispatcher.
type OutboxStore interface {
	PendingOutbox(ctx context.Context, now time.Time, limit int) ([]storage.OutboxEntry, error)
	MarkOutboxDelivered(ctx context.Context, id int64, at time.Time) error
	RetryOutbox(ctx context.Context, id int64, attempts int, next time.Time, errMsg string) error
	FailOutbox(ctx context.Context, id int64, attempts int, errMsg string) error
}

// Dispatcher reads the outbox and delivers notifications sequentially. The
// configuration provider is called for every delivery so reloads take effect.
type Dispatcher struct {
	store       OutboxStore
	config      func() map[string]settings.Notifier
	logger      *slog.Logger
	wake        chan struct{}
	maxAttempts int
	backoff     time.Duration

	mu       sync.Mutex
	now      func() time.Time
	newTimer func(time.Duration) runTimer
	// These maps prevent resending within this process while an outbox state
	// write is retried. See pendingRetry for the at-least-once boundary around
	// crashes and restarts.
	deliveredPending map[int64]time.Time
	failedPending    map[int64]pendingFailure
	retryPending     map[int64]pendingRetry
	deliverFn        func(context.Context, settings.Notifier, []byte, string) error

	delivered atomic.Uint64
	failed    atomic.Uint64
}

// New creates a dispatcher. conf may return nil, in which case entries are
// permanently failed because their destination no longer exists.
func New(store OutboxStore, conf func() map[string]settings.Notifier, logger *slog.Logger) *Dispatcher {
	if logger == nil {
		logger = slog.Default()
	}
	return &Dispatcher{
		store: store, config: conf, logger: logger,
		wake: make(chan struct{}, 1), maxAttempts: defaultMaxAttempts,
		backoff:          defaultBackoff,
		now:              func() time.Time { return time.Now().UTC() },
		newTimer:         newRunTimer,
		deliveredPending: make(map[int64]time.Time),
		failedPending:    make(map[int64]pendingFailure),
		retryPending:     make(map[int64]pendingRetry),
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

func (d *Dispatcher) makeRunTimer(delay time.Duration) runTimer {
	if d.newTimer != nil {
		return d.newTimer(delay)
	}
	return newRunTimer(delay)
}

// Run blocks until ctx is cancelled.
func (d *Dispatcher) Run(ctx context.Context) {
	timer := d.makeRunTimer(runScanInterval)
	defer timer.Stop()
	retryDelay := runRetryInitial
	for {
		if ctx.Err() != nil {
			return
		}
		processed, err := d.pass(ctx)
		if err != nil && ctx.Err() == nil {
			if processed > 0 {
				// Other entries advanced even though at least one row's state
				// write failed. Rescan immediately so that one bad row does not
				// stall the rest; if the bad row is still due and nothing else
				// can progress, the next pass falls into the bounded backoff.
				d.logger.Error("notification outbox pass partially failed", "err", err)
				retryDelay = runRetryInitial
				continue
			}
			d.logger.Error("notification outbox pass failed", "err", err, "retry_in", retryDelay)
			if !timer.Stop() {
				select {
				case <-timer.C():
				default:
				}
			}
			timer.Reset(retryDelay)
			if retryDelay < runRetryMax {
				retryDelay *= 2
				if retryDelay > runRetryMax {
					retryDelay = runRetryMax
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-d.wake:
			case <-timer.C():
			}
			continue
		}
		retryDelay = runRetryInitial
		if processed > 0 && ctx.Err() == nil {
			// There may be more due entries.
			continue
		}
		if !timer.Stop() {
			select {
			case <-timer.C():
			default:
			}
		}
		timer.Reset(runScanInterval)
		select {
		case <-ctx.Done():
			return
		case <-d.wake:
		case <-timer.C():
		}
	}
}

func (d *Dispatcher) pass(ctx context.Context) (int, error) {
	entries, err := d.store.PendingOutbox(ctx, d.currentTime(), 50)
	if err != nil {
		return 0, err
	}
	processed := 0
	var firstErr error
	for _, e := range entries {
		if ctx.Err() != nil {
			return processed, ctx.Err()
		}
		if err := d.deliverEntry(ctx, e); err != nil {
			if ctx.Err() != nil {
				return processed, ctx.Err()
			}
			// A failure to record one row's state (for example after the
			// external send already happened) must not block the remaining
			// due entries in this batch. pendingDelivered/pendingFailed/
			// pendingRetry keep that row from being resent; the next pass
			// retries only its state transition. Report the first error after
			// the batch so Run still applies its retry backoff when no work
			// can progress.
			if firstErr == nil {
				firstErr = fmt.Errorf("outbox entry %d: %w", e.ID, err)
			}
			continue
		}
		processed++
	}
	return processed, firstErr
}

func (d *Dispatcher) deliverEntry(ctx context.Context, e storage.OutboxEntry) error {
	if at, ok := d.pendingDelivered(e.ID); ok {
		// The previous delivery succeeded but recording it failed. Retry only
		// the state transition; do not send the notification a second time.
		if err := d.markDelivered(ctx, e.ID, at); err != nil {
			return err
		}
		d.clearPendingDelivered(e.ID)
		d.delivered.Add(1)
		return nil
	}
	if pf, ok := d.pendingFailed(e.ID); ok {
		// The previous permanent failure could not be recorded. Retry only the
		// terminal state transition; never resend the notification.
		if err := d.failOutbox(ctx, e.ID, pf.attempts, pf.errMsg); err != nil {
			return err
		}
		d.clearPendingFailed(e.ID)
		d.failed.Add(1)
		return nil
	}
	if pr, ok := d.pendingRetry(e.ID); ok {
		// The previous transient failure was delivered to the outbox but
		// recording the retry state failed. Retry only that state update;
		// never resend the notification for this entry.
		if err := d.retryOutbox(ctx, e.ID, pr.attempts, pr.next, pr.errMsg); err != nil {
			return err
		}
		d.clearPendingRetry(e.ID)
		return nil
	}
	notifier, ok := d.lookup(e.Notifier)
	if !ok {
		attempts, errMsg := e.Attempts+1, "notifier is not configured"
		d.recordPendingFailed(e.ID, attempts, errMsg)
		if err := d.failOutbox(ctx, e.ID, attempts, errMsg); err != nil {
			return err
		}
		d.clearPendingFailed(e.ID)
		d.failed.Add(1)
		return nil
	}
	timeout := notifier.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	dctx, cancel := context.WithTimeout(ctx, timeout)
	err := d.deliverNotification(dctx, notifier, []byte(e.Payload), e.DedupeKey)
	cancel()
	if err == nil {
		at := d.currentTime()
		if err := d.markDelivered(ctx, e.ID, at); err != nil {
			d.recordPendingDelivered(e.ID, at)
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
		errMsg := err.Error()
		d.recordPendingFailed(e.ID, attempts, errMsg)
		if ferr := d.failOutbox(ctx, e.ID, attempts, errMsg); ferr != nil {
			return ferr
		}
		d.clearPendingFailed(e.ID)
		d.failed.Add(1)
		return nil
	}
	delay := d.backoff << (attempts - 1)
	if delay > maxBackoff || delay <= 0 {
		delay = maxBackoff
	}
	next := d.currentTime().Add(delay)
	errMsg := err.Error()
	d.logger.Warn("notification attempt failed; will retry", "id", e.ID, "notifier", e.Notifier, "attempt", attempts, "next", next, "err", err)
	d.recordPendingRetry(e.ID, attempts, next, errMsg)
	if rerr := d.retryOutbox(ctx, e.ID, attempts, next, errMsg); rerr != nil {
		return rerr
	}
	d.clearPendingRetry(e.ID)
	return nil
}

func (d *Dispatcher) deliverNotification(ctx context.Context, n settings.Notifier, payload []byte, dedupeKey string) error {
	if d.deliverFn != nil {
		return d.deliverFn(ctx, n, payload, dedupeKey)
	}
	return deliverWithKeyLogger(ctx, n, payload, dedupeKey, d.logger)
}

// stateWriteContext detaches an already-decided delivery outcome from shutdown
// cancellation and bounds how long the final outbox update may take.
func stateWriteContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), stateCommitTimeout)
}

func (d *Dispatcher) markDelivered(ctx context.Context, id int64, at time.Time) error {
	wctx, cancel := stateWriteContext(ctx)
	defer cancel()
	return d.store.MarkOutboxDelivered(wctx, id, at)
}

func (d *Dispatcher) failOutbox(ctx context.Context, id int64, attempts int, errMsg string) error {
	wctx, cancel := stateWriteContext(ctx)
	defer cancel()
	return d.store.FailOutbox(wctx, id, attempts, errMsg)
}

func (d *Dispatcher) retryOutbox(ctx context.Context, id int64, attempts int, next time.Time, errMsg string) error {
	wctx, cancel := stateWriteContext(ctx)
	defer cancel()
	return d.store.RetryOutbox(wctx, id, attempts, next, errMsg)
}

func (d *Dispatcher) pendingDelivered(id int64) (time.Time, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	at, ok := d.deliveredPending[id]
	return at, ok
}

func (d *Dispatcher) recordPendingDelivered(id int64, at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deliveredPending[id] = at
}

func (d *Dispatcher) clearPendingDelivered(id int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.deliveredPending, id)
}

func (d *Dispatcher) pendingFailed(id int64) (pendingFailure, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	pf, ok := d.failedPending[id]
	return pf, ok
}

func (d *Dispatcher) recordPendingFailed(id int64, attempts int, errMsg string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failedPending[id] = pendingFailure{attempts: attempts, errMsg: errMsg}
}

func (d *Dispatcher) clearPendingFailed(id int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.failedPending, id)
}

func (d *Dispatcher) pendingRetry(id int64) (pendingRetry, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	pr, ok := d.retryPending[id]
	return pr, ok
}

func (d *Dispatcher) recordPendingRetry(id int64, attempts int, next time.Time, errMsg string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.retryPending[id] = pendingRetry{attempts: attempts, next: next, errMsg: errMsg}
}

func (d *Dispatcher) clearPendingRetry(id int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.retryPending, id)
}

func (d *Dispatcher) lookup(name string) (settings.Notifier, bool) {
	if d.config == nil {
		return settings.Notifier{}, false
	}
	n, ok := d.config()[name]
	return n, ok
}

func deliver(ctx context.Context, n settings.Notifier, payload []byte) error {
	return deliverWithKey(ctx, n, payload, "")
}

func deliverWithKey(ctx context.Context, n settings.Notifier, payload []byte, dedupeKey string) error {
	return deliverWithKeyLogger(ctx, n, payload, dedupeKey, slog.Default())
}

func deliverWithKeyLogger(ctx context.Context, n settings.Notifier, payload []byte, dedupeKey string, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	switch n.Type {
	case "webhook":
		return deliverWebhookWithKey(ctx, n, payload, dedupeKey)
	case "smtp":
		return deliverSMTPWithKeyLogger(ctx, n, payload, dedupeKey, logger)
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

func deliverWebhook(ctx context.Context, n settings.Notifier, payload []byte) error {
	return deliverWebhookWithKey(ctx, n, payload, "")
}

func deliverWebhookWithKey(ctx context.Context, n settings.Notifier, payload []byte, dedupeKey string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.URL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build webhook request: %w", err)
	}
	for k, v := range n.Headers {
		req.Header.Set(k, v)
	}
	// System headers are applied last so custom notifier headers cannot
	// override idempotency or signature semantics.
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "smokeping-go")
	if dedupeKey != "" {
		req.Header.Set("Idempotency-Key", dedupeKey)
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

func deliverSMTP(ctx context.Context, n settings.Notifier, payload []byte) error {
	return deliverSMTPWithKey(ctx, n, payload, "")
}

func deliverSMTPWithKey(ctx context.Context, n settings.Notifier, payload []byte, dedupeKey string) error {
	return deliverSMTPWithKeyLogger(ctx, n, payload, dedupeKey, slog.Default())
}

func deliverSMTPWithKeyLogger(ctx context.Context, n settings.Notifier, payload []byte, dedupeKey string, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	var ev alertEnvelope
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
	accepted := 0
	var rcptErr error
	for _, to := range n.To {
		if err := c.Rcpt(to); err != nil {
			if rcptErr == nil {
				rcptErr = fmt.Errorf("smtp RCPT TO %s: %w", to, err)
			}
			logger.Warn("smtp recipient rejected", "event", "smtp_recipient_rejected",
				"notifier", n.Name, "recipient", to, "accepted", accepted, "err", err)
			continue
		}
		accepted++
	}
	if accepted == 0 {
		if rcptErr != nil {
			return rcptErr
		}
		return errors.New("smtp no recipients accepted")
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("smtp DATA: %w", err)
	}
	msg := buildMailWithKey(n, ev, dedupeKey)
	if _, err := w.Write(msg); err != nil {
		w.Close()
		return fmt.Errorf("smtp write message: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp finish message: %w", err)
	}
	if err := c.Quit(); err != nil {
		// DATA was already accepted with 250. A QUIT/connection error after
		// that point must not trigger a duplicate delivery attempt.
		logger.Warn("smtp quit failed after message acceptance", "event", "smtp_quit_failed",
			"notifier", n.Name, "accepted", accepted, "err", err)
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

// alertEnvelope is the minimal subset of the outbox JSON payload that SMTP
// rendering needs. Its tags match the wire payload so decoding stays
// compatible with the alert producer.
type alertEnvelope struct {
	Event       string `json:"event"`
	Rule        string `json:"rule"`
	TargetTitle string `json:"target_title"`
	Text        string `json:"text"`
}

func buildMail(n settings.Notifier, ev alertEnvelope) []byte {
	return buildMailWithKey(n, ev, "")
}

func buildMailWithKey(n settings.Notifier, ev alertEnvelope, dedupeKey string) []byte {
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
	if dedupeKey != "" {
		sum := sha256.Sum256([]byte(dedupeKey))
		fmt.Fprintf(&b, "Message-ID: <%s@smokeping-go>\r\n", hex.EncodeToString(sum[:]))
	}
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
