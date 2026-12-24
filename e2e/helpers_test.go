//go:build unix

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// reserveFreeTCPPorts returns n distinct currently unused loopback TCP ports.
// All listeners are opened before any is closed so the OS cannot hand the same
// ephemeral port back twice; they are then closed so callers can use a port
// nothing is listening on (the closed-tcp target) or as an explicit server
// listen port. Call this after long-lived TCP listeners are already bound so
// the reserved ports cannot collide with them either.
func reserveFreeTCPPorts(t *testing.T, n int) []int {
	t.Helper()
	listeners := make([]net.Listener, 0, n)
	ports := make([]int, 0, n)
	for i := 0; i < n; i++ {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			for _, open := range listeners {
				_ = open.Close()
			}
			t.Fatalf("reserve free TCP port %d/%d: %v", i+1, n, err)
		}
		listeners = append(listeners, ln)
		ports = append(ports, ln.Addr().(*net.TCPAddr).Port)
	}
	for _, ln := range listeners {
		if err := ln.Close(); err != nil {
			t.Fatalf("close reserved TCP listener: %v", err)
		}
	}
	return ports
}

// startTCPListener runs a TCP listener that accepts a connection and closes
// it immediately, which is enough for the tcping probe's connect handshake.
// Cleanup closes the listener and waits for the accept goroutine to exit.
func startTCPListener(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("start TCP listener: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	return ln.Addr().(*net.TCPAddr).Port
}

// startUDPEcho runs a UDP server that echoes each datagram back to its sender
// for the udping echo-mode probe. Cleanup closes the socket and waits for the
// reader goroutine to exit.
func startUDPEcho(t *testing.T) int {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("start UDP echo listener: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 65535)
		for {
			n, addr, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			if n > 0 {
				_, _ = conn.WriteTo(buf[:n], addr)
			}
		}
	}()
	t.Cleanup(func() {
		_ = conn.Close()
		<-done
	})
	return conn.LocalAddr().(*net.UDPAddr).Port
}

type webhookRecord struct {
	Method string
	Path   string
	Header http.Header
	Body   []byte
}

// webhookSink is an in-process webhook receiver. It records request headers
// and raw bodies so the test can verify the HMAC signature over the exact
// delivered bytes.
type webhookSink struct {
	mu      sync.Mutex
	records []webhookRecord
	srv     *httptest.Server
}

func newWebhookSink(t *testing.T) *webhookSink {
	t.Helper()
	sink := &webhookSink{}
	sink.srv = httptest.NewServer(http.HandlerFunc(sink.handle))
	t.Cleanup(sink.srv.Close)
	return sink
}

func (s *webhookSink) URL() string {
	return s.srv.URL + "/hook"
}

func (s *webhookSink) handle(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "cannot read body", http.StatusBadRequest)
		return
	}
	rec := webhookRecord{
		Method: r.Method,
		Path:   r.URL.Path,
		Header: r.Header.Clone(),
		Body:   append([]byte(nil), body...),
	}
	s.mu.Lock()
	s.records = append(s.records, rec)
	s.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain")
	_, _ = w.Write([]byte("ok"))
}

func (s *webhookSink) snapshot() []webhookRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]webhookRecord, len(s.records))
	copy(out, s.records)
	return out
}

type process struct {
	name     string
	cmd      *exec.Cmd
	logPath  string
	logFile  *os.File
	closeLog sync.Once
	done     chan struct{}
	exitErr  error
}

// startProcess launches one CLI subprocess with its combined output written to
// logPath. Cleanup terminates any still-running process (SIGTERM, then
// SIGKILL), waits for it, closes the log, and prints a log tail when the test
// has failed so failures are diagnosable.
func startProcess(t *testing.T, name, bin string, args []string, dir, logPath string) *process {
	t.Helper()
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("open %s log: %v", name, err)
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		t.Fatalf("start %s process: %v", name, err)
	}
	p := &process{
		name:    name,
		cmd:     cmd,
		logPath: logPath,
		logFile: logFile,
		done:    make(chan struct{}),
	}
	go func() {
		p.exitErr = cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() { p.cleanup(t) })
	return p
}

func (p *process) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *process) closeLogFile() {
	p.closeLog.Do(func() {
		if p.logFile != nil {
			_ = p.logFile.Close()
		}
	})
}

func (p *process) cleanup(t *testing.T) {
	if !p.exited() {
		_ = p.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
			_ = p.cmd.Process.Kill()
			select {
			case <-p.done:
			case <-time.After(5 * time.Second):
				t.Logf("%s: process did not exit after SIGKILL", p.name)
			}
		}
	}
	p.closeLogFile()
	if t.Failed() {
		if data, err := os.ReadFile(p.logPath); err == nil && len(data) > 0 {
			t.Logf("%s log tail:\n%s", p.name, tailString(data, 4096))
		}
	}
}

func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func (p *process) waitExit(timeout time.Duration) (int, error) {
	select {
	case <-p.done:
		return exitCodeOf(p.exitErr), nil
	case <-time.After(timeout):
		return -1, fmt.Errorf("%s did not exit within %s", p.name, timeout)
	}
}

// terminate sends SIGTERM and waits for exit. On timeout it kills the process
// and reports an error so the caller can record the graceful-stop failure.
func (p *process) terminate(timeout time.Duration) (int, error) {
	if p.exited() {
		return exitCodeOf(p.exitErr), nil
	}
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		if p.exited() {
			return exitCodeOf(p.exitErr), nil
		}
		return -1, fmt.Errorf("send SIGTERM to %s: %w", p.name, err)
	}
	code, err := p.waitExit(timeout)
	if err != nil {
		_ = p.cmd.Process.Kill()
		_, _ = p.waitExit(5 * time.Second)
		return -1, err
	}
	return code, nil
}

func (p *process) signal(t *testing.T, sig syscall.Signal) {
	t.Helper()
	if p.exited() {
		t.Fatalf("%s exited before signal %s could be sent", p.name, sig)
	}
	if err := p.cmd.Process.Signal(sig); err != nil {
		t.Fatalf("send %s to %s: %v", sig, p.name, err)
	}
}

// runCLI executes the built CLI to completion and returns stdout, stderr, and
// the process exit code. A non-zero exit code is not a Go error (unless the
// command could not be started or timed out).
func runCLI(t *testing.T, timeout time.Duration, bin string, args ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("command %s timed out after %s (stdout=%q stderr=%q)", strings.Join(args, " "), timeout, outBuf.String(), errBuf.String())
	}
	if err == nil {
		return outBuf.String(), errBuf.String(), 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return outBuf.String(), errBuf.String(), exitErr.ExitCode()
	}
	t.Fatalf("run %s %s: %v", bin, strings.Join(args, " "), err)
	return "", "", -1
}

type httpResponse struct {
	Status int
	Header http.Header
	Body   []byte
}

func newHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			Proxy:             nil, // keep the test loopback-only, never use env proxies
			DisableKeepAlives: true,
		},
	}
}

func doHTTP(client *http.Client, method, rawURL string, body []byte, headers map[string]string) (httpResponse, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, rawURL, reader)
	if err != nil {
		return httpResponse{}, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return httpResponse{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return httpResponse{Status: resp.StatusCode, Header: resp.Header.Clone()}, err
	}
	return httpResponse{Status: resp.StatusCode, Header: resp.Header.Clone(), Body: data}, nil
}

func getHTTP(client *http.Client, rawURL string) (httpResponse, error) {
	return doHTTP(client, http.MethodGet, rawURL, nil, nil)
}

func mustGet(t *testing.T, client *http.Client, rawURL string) httpResponse {
	t.Helper()
	resp, err := getHTTP(client, rawURL)
	if err != nil {
		t.Fatalf("GET %s: %v", rawURL, err)
	}
	return resp
}

func requireStatus(t *testing.T, resp httpResponse, want int, what string) {
	t.Helper()
	if resp.Status != want {
		t.Fatalf("%s: HTTP %d, want %d; body: %s", what, resp.Status, want, snippet(resp.Body))
	}
}

func getJSON[T any](client *http.Client, rawURL string) (T, httpResponse, error) {
	var zero T
	resp, err := getHTTP(client, rawURL)
	if err != nil {
		return zero, resp, err
	}
	if resp.Status != http.StatusOK {
		return zero, resp, fmt.Errorf("GET %s: HTTP %d: %s", rawURL, resp.Status, snippet(resp.Body))
	}
	var out T
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return zero, resp, fmt.Errorf("GET %s: decode JSON: %w (body: %s)", rawURL, err, snippet(resp.Body))
	}
	return out, resp, nil
}

// waitFor polls fn until it reports ok, a non-nil error is the latest
// diagnostic on timeout, or the timeout expires. All waits in this suite use
// it instead of fixed sleeps.
func waitFor[T any](t *testing.T, timeout, interval time.Duration, desc string, fn func() (T, bool, error)) T {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		v, ok, err := fn()
		if ok {
			return v
		}
		if err != nil {
			lastErr = err
		}
		if !time.Now().Before(deadline) {
			if lastErr != nil {
				t.Fatalf("timeout after %s waiting for %s (last error: %v)", timeout, desc, lastErr)
			}
			t.Fatalf("timeout after %s waiting for %s", timeout, desc)
		}
		time.Sleep(interval)
	}
}

func metricValue(body []byte, name string) (float64, bool) {
	prefix := name + " "
	for _, line := range strings.Split(string(body), "\n") {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(line, prefix)), 64)
		if err == nil {
			return v, true
		}
	}
	return 0, false
}

func snippet(body []byte) string {
	s := strings.TrimSpace(string(body))
	const max = 300
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
}

func tailString(data []byte, max int) string {
	if len(data) <= max {
		return string(data)
	}
	return "..." + string(data[len(data)-max:])
}

func shortHash(s string) string {
	const n = 12
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func lossString(p *float64) string {
	if p == nil {
		return "<nil>"
	}
	return strconv.FormatFloat(*p, 'f', 1, 64)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func logMatchingLines(t *testing.T, name, text string, match func(string) bool) {
	t.Helper()
	shown := 0
	for _, line := range strings.Split(text, "\n") {
		if !match(line) {
			continue
		}
		t.Logf("%s: %s", name, snippet([]byte(line)))
		shown++
		if shown >= 5 {
			t.Logf("%s: (more matching lines omitted)", name)
			return
		}
	}
}
