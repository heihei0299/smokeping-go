package probe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

func baseRequest(host string, port int, mode string, timeout time.Duration) model.ProbeRequest {
	return model.ProbeRequest{
		Host: host, Family: model.FamilyIPv4, Port: port, Mode: mode,
		Samples: 2, Spacing: 20 * time.Millisecond, Timeout: timeout,
		PayloadSize: 32, Resolved: true, ResolvedIP: "127.0.0.1",
	}
}

func tcpListener(t *testing.T) (net.Listener, int) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	return ln, port
}

func TestTCPOpensMeasureHandshake(t *testing.T) {
	ln, port := tcpListener(t)
	defer ln.Close()
	p, err := New(model.ProbeTCP)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out := p.Measure(ctx, baseRequest("127.0.0.1", port, "", time.Second))
	if out.Infra {
		t.Fatalf("unexpected infrastructure failure: %s", out.ErrorDetail)
	}
	if out.Sent != 2 || out.Received != 2 || len(out.RTTs) != 2 {
		t.Fatalf("unexpected result: sent=%d recv=%d rtts=%d err=%s", out.Sent, out.Received, len(out.RTTs), out.Error)
	}
	for _, rtt := range out.RTTs {
		if rtt < 0 || rtt > time.Second {
			t.Fatalf("unreasonable RTT %s", rtt)
		}
	}
}

func TestTCPRefusedIsLossNotSuccess(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	p, _ := New(model.ProbeTCP)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out := p.Measure(ctx, baseRequest("127.0.0.1", port, "", 500*time.Millisecond))
	if out.Infra || out.Received != 0 || out.Sent != 2 || out.Error != model.ErrorRefused {
		t.Fatalf("expected refused loss, got %+v", out)
	}
}

func TestTCPUsesResolvedIPInsteadOfHost(t *testing.T) {
	ln, port := tcpListener(t)
	defer ln.Close()
	p, _ := New(model.ProbeTCP)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req := baseRequest("127.0.0.2", port, "", time.Second)
	req.Resolved = true
	req.ResolvedIP = "127.0.0.1"
	req.ResolvedZone = ""
	req.ResolvedV6 = false
	out := p.Measure(ctx, req)
	if out.Infra || out.Sent != 2 || out.Received != 2 || len(out.RTTs) != 2 {
		t.Fatalf("tcping should dial resolved IP, got %+v", out)
	}
}

func TestTCPTargetUsesResolvedZone(t *testing.T) {
	req := baseRequest("fe80::1", 443, "", time.Second)
	req.Resolved = true
	req.ResolvedIP = "fe80::1"
	req.ResolvedZone = "eth0"
	req.ResolvedV6 = true
	if got := tcpTarget(req, net.ParseIP("fe80::1"), "eth0"); got != "[fe80::1%eth0]:443" {
		t.Fatalf("tcpTarget with zone = %q", got)
	}
	req.Resolved = false
	req.ResolvedZone = ""
	if got := tcpTarget(req, net.ParseIP("fe80::1"), ""); got != "[fe80::1]:443" {
		t.Fatalf("unresolved tcpTarget = %q", got)
	}
}

func TestTCPTargetIgnoresZoneOnIPv4(t *testing.T) {
	req := baseRequest("127.0.0.1", 443, "", time.Second)
	if got := tcpTarget(req, net.ParseIP("127.0.0.1"), "lo"); got != "127.0.0.1:443" {
		t.Fatalf("IPv4 tcpTarget with zone = %q", got)
	}
	if strings.Contains(tcpTarget(req, net.ParseIP("127.0.0.1"), "lo"), "%") {
		t.Fatal("IPv4 tcpTarget must not contain a zone separator")
	}
	ip, zone, v6, err := requestTarget(model.ProbeRequest{
		Resolved: true, ResolvedIP: "127.0.0.1", ResolvedZone: "lo",
	})
	if err != nil || v6 || zone != "" || !ip.Equal(net.ParseIP("127.0.0.1")) {
		t.Fatalf("resolved IPv4 target kept zone: ip=%v zone=%q v6=%v err=%v", ip, zone, v6, err)
	}
	_, zone, v6, err = parseTarget("::ffff:127.0.0.1%lo", "auto")
	if err != nil || v6 || zone != "" {
		t.Fatalf("mapped literal target kept zone: zone=%q v6=%v err=%v", zone, v6, err)
	}
}

func TestTCPMeasureIgnoresResolvedIPv4Zone(t *testing.T) {
	ln, port := tcpListener(t)
	defer ln.Close()
	p, err := New(model.ProbeTCP)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req := baseRequest("127.0.0.1", port, "", time.Second)
	req.Resolved = true
	req.ResolvedIP = "127.0.0.1"
	req.ResolvedZone = "lo"
	req.ResolvedV6 = false
	out := p.Measure(ctx, req)
	if out.Infra || out.Sent != 2 || out.Received != 2 {
		t.Fatalf("IPv4 measurement with stray zone should succeed, got %+v", out)
	}
}

func TestExpiredContextBeforeSampleIsNotAttempted(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	called := false
	results, infra := runSamples(ctx, 3, 0, time.Second, func(context.Context) sampleResult {
		called = true
		return sampleResult{attempted: true}
	})
	if called {
		t.Fatal("probe function called for a sample whose context had already expired")
	}
	if infra {
		t.Fatalf("deadline before attempt should not be infrastructure: %+v", results)
	}
	for i, r := range results {
		if r.attempted || r.errCode != model.ErrorTimeout {
			t.Fatalf("result[%d] = %+v, want unattempted timeout", i, r)
		}
	}
	out := collectOutcome(results, infra, "")
	if out.Sent != 0 || out.Received != 0 || len(out.RTTs) != 0 {
		t.Fatalf("zero-attempt outcome = %+v, want Sent=0 Received=0 and no RTTs", out)
	}
	if !out.Infra || out.Error == "" || !strings.Contains(out.ErrorDetail, "no probe attempts") {
		t.Fatalf("zero-attempt outcome must be explicit infra failure, got %+v", out)
	}
}

func TestMeasureZeroAttemptIsExplicitInfraFailure(t *testing.T) {
	for _, typ := range []string{model.ProbePing, model.ProbeTCP, model.ProbeUDP} {
		t.Run(typ, func(t *testing.T) {
			p, err := New(typ)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			defer cancel()
			port := 80
			mode := model.UDPReply
			if typ == model.ProbePing {
				port, mode = 0, ""
			} else if typ == model.ProbeTCP {
				mode = ""
			}
			req := baseRequest("127.0.0.1", port, mode, time.Second)
			req.Samples = 3
			out := p.Measure(ctx, req)
			if !out.Infra || out.Sent != 0 || out.Received != 0 {
				t.Fatalf("measure with expired context = %+v, want Infra with sent=0 received=0", out)
			}
			if out.Error == "" || !strings.Contains(out.ErrorDetail, "no probe attempts") {
				t.Fatalf("zero-attempt measure missing explicit error/detail: %+v", out)
			}
		})
	}
}

func TestAttemptedSampleTimeoutRemainsAttempted(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	results, infra := runSamples(ctx, 1, 0, 40*time.Millisecond, func(sctx context.Context) sampleResult {
		res := sampleResult{attempted: true}
		<-sctx.Done()
		if out, ok := contextFailure(sctx, res, sctx.Err()); ok {
			return out
		}
		return res
	})
	if infra {
		t.Fatalf("sample timeout should not be infrastructure: %+v", results)
	}
	if len(results) != 1 || !results[0].attempted || results[0].errCode != model.ErrorTimeout {
		t.Fatalf("attempted timeout result = %+v", results)
	}
	out := collectOutcome(results, infra, "")
	if out.Infra {
		t.Fatalf("attempted timeout outcome must not be infrastructure: %+v", out)
	}
	if out.Sent != 1 || out.Received != 0 {
		t.Fatalf("attempted timeout outcome = %+v, want Sent=1 Received=0", out)
	}
	if out.Error != model.ErrorTimeout {
		t.Fatalf("attempted timeout error = %q, want %q", out.Error, model.ErrorTimeout)
	}
}

func TestPartialAttemptIncompleteRoundIsInfra(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	results, infra := runSamples(ctx, 3, 80*time.Millisecond, time.Second, func(context.Context) sampleResult {
		return sampleResult{attempted: true, ok: true, rtt: 5 * time.Millisecond}
	})
	if infra {
		t.Fatalf("partial deadline should not already be infrastructure: %+v", results)
	}
	attempted := 0
	for _, r := range results {
		if r.attempted {
			attempted++
		}
	}
	if attempted == 0 || attempted == len(results) {
		t.Fatalf("expected a partial round, got attempted=%d results=%+v", attempted, results)
	}
	out := collectOutcome(results, infra, "")
	if !out.Infra {
		t.Fatalf("partial round must be infrastructure: %+v", out)
	}
	if out.Sent != attempted || out.Received != attempted || len(out.RTTs) != attempted {
		t.Fatalf("partial round counts = sent %d received %d rtts %d, want %d", out.Sent, out.Received, len(out.RTTs), attempted)
	}
	if out.Error == "" {
		t.Fatalf("partial round must carry a non-empty error: %+v", out)
	}
	if !strings.Contains(out.ErrorDetail, "incomplete round") ||
		!strings.Contains(out.ErrorDetail, fmt.Sprintf("%d of %d", len(results)-attempted, len(results))) {
		t.Fatalf("partial round detail = %q, want incomplete round count", out.ErrorDetail)
	}
}

func TestPartialCanceledRoundIsIncompleteInfra(t *testing.T) {
	out := collectOutcome([]sampleResult{
		{attempted: true, ok: true, rtt: time.Millisecond},
		{attempted: false, errCode: "canceled", detail: context.Canceled.Error()},
	}, true, "")
	if !out.Infra || out.Sent != 1 || out.Received != 1 || len(out.RTTs) != 1 {
		t.Fatalf("partial canceled round counts = %+v, want Infra with actual attempt counts", out)
	}
	if out.Error == "" || !strings.Contains(out.ErrorDetail, "incomplete round") ||
		!strings.Contains(out.ErrorDetail, "1 of 2") {
		t.Fatalf("partial canceled round must explain incompleteness: %+v", out)
	}
}

func TestTCPPartialRoundParentDeadlineIsInfra(t *testing.T) {
	ln, port := tcpListener(t)
	defer ln.Close()
	p, err := New(model.ProbeTCP)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	req := baseRequest("127.0.0.1", port, "", time.Second)
	req.Samples = 2
	req.Spacing = 200 * time.Millisecond
	out := p.Measure(ctx, req)
	if !out.Infra {
		t.Fatalf("partial TCP round must be infrastructure: %+v", out)
	}
	if out.Sent == 0 || out.Sent >= req.Samples {
		t.Fatalf("partial TCP round Sent = %d, want actual attempts below %d", out.Sent, req.Samples)
	}
	if out.Received > out.Sent || len(out.RTTs) != out.Received {
		t.Fatalf("partial TCP round fabricated loss: %+v", out)
	}
	if out.Error == "" || !strings.Contains(out.ErrorDetail, "incomplete round") {
		t.Fatalf("partial TCP round missing explicit incomplete details: %+v", out)
	}
}

func TestPingPartialRoundParentDeadlineIsInfra(t *testing.T) {
	p, err := New(model.ProbePing)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	req := baseRequest("127.0.0.1", 0, "", time.Second)
	req.Samples = 2
	req.Spacing = 200 * time.Millisecond
	out := p.Measure(ctx, req)
	if out.Sent == 0 {
		if strings.Contains(out.ErrorDetail, "ICMP") || strings.Contains(out.ErrorDetail, "socket") {
			t.Skipf("ICMP unavailable in this environment: %s", out.ErrorDetail)
		}
		t.Fatalf("expected first ping attempt before parent deadline: %+v", out)
	}
	if !out.Infra {
		t.Fatalf("partial ping round must be infrastructure: %+v", out)
	}
	if out.Sent >= req.Samples || out.Received > out.Sent || len(out.RTTs) != out.Received {
		t.Fatalf("partial ping round counts inconsistent: %+v", out)
	}
	if out.Error == "" || !strings.Contains(out.ErrorDetail, "incomplete round") {
		t.Fatalf("partial ping round missing explicit incomplete details: %+v", out)
	}
}

func TestUDPEchoMeasuresMatchingReply(t *testing.T) {
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	port := pc.LocalAddr().(*net.UDPAddr).Port
	go func() {
		buf := make([]byte, 2048)
		for {
			n, addr, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			_, _ = pc.WriteToUDP(buf[:n], addr)
		}
	}()

	p, _ := New(model.ProbeUDP)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req := baseRequest("127.0.0.1", port, model.UDPReply, time.Second)
	out := p.Measure(ctx, req)
	if out.Infra || out.Received != 2 || out.Error != "" {
		t.Fatalf("unexpected UDP echo result: %+v", out)
	}
}

func TestUDPEchoRejectsWrongNonce(t *testing.T) {
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	port := pc.LocalAddr().(*net.UDPAddr).Port
	go func() {
		buf := make([]byte, 2048)
		for {
			_, addr, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			_, _ = pc.WriteToUDP([]byte("not the nonce echoed"), addr)
		}
	}()
	p, _ := New(model.ProbeUDP)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	req := baseRequest("127.0.0.1", port, model.UDPReply, 80*time.Millisecond)
	out := p.Measure(ctx, req)
	if out.Infra || out.Received != 0 || out.Error == "" {
		t.Fatalf("wrong payload should not count as success: %+v", out)
	}
}

func TestUDPClosedPortReturnsReachableResponse(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("closed-port UDP mode is implemented for Linux only")
	}
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	port := pc.LocalAddr().(*net.UDPAddr).Port
	_ = pc.Close()
	p, _ := New(model.ProbeUDP)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out := p.Measure(ctx, baseRequest("127.0.0.1", port, model.UDPClosed, 500*time.Millisecond))
	if out.Infra {
		t.Skipf("OS did not expose ICMP error queue without privileges: %s", out.ErrorDetail)
	}
	if out.Received != 2 {
		t.Fatalf("expected two reachable closed-port responses, got %+v", out)
	}
}

func TestPingLoopback(t *testing.T) {
	p, _ := New(model.ProbePing)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req := baseRequest("127.0.0.1", 0, "", 800*time.Millisecond)
	req.Samples = 2
	out := p.Measure(ctx, req)
	if out.Infra {
		// Containers and unprivileged CI may prohibit ICMP sockets. The
		// implementation reports this rather than faking packet loss.
		if errors.Is(ctx.Err(), context.Canceled) {
			t.Fatalf("unexpected cancellation: %s", out.ErrorDetail)
		}
		t.Skipf("ICMP unavailable in this environment: %s", out.ErrorDetail)
	}
	if out.Sent != 2 || out.Received != 2 || len(out.RTTs) != 2 {
		t.Fatalf("unexpected ping result: %+v", out)
	}
	for _, rtt := range out.RTTs {
		if rtt < 0 || rtt > 800*time.Millisecond {
			t.Fatalf("unreasonable RTT %s", rtt)
		}
	}
}

func TestCanceledContextIsInfrastructure(t *testing.T) {
	p, _ := New(model.ProbeTCP)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out := p.Measure(ctx, baseRequest("127.0.0.1", 1, "", time.Second))
	if !out.Infra {
		t.Fatalf("canceled measurement must be infrastructure, got %+v", out)
	}
}

func TestContextDeadlineIsTargetTimeoutNotInfrastructure(t *testing.T) {
	deadlineCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	res, ok := contextFailure(deadlineCtx, sampleResult{attempted: true}, errors.New("i/o timeout"))
	if !ok || res.errCode != model.ErrorTimeout || res.infra || !res.attempted {
		t.Fatalf("deadline classification = %+v ok=%v", res, ok)
	}

	cancelCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	res, ok = contextFailure(cancelCtx, sampleResult{attempted: true}, context.Canceled)
	if !ok || res.errCode != "canceled" || !res.infra {
		t.Fatalf("cancel classification = %+v ok=%v", res, ok)
	}
}

func TestPingExpiredDeadlineIsTimeoutNotInfrastructure(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	res := pingOne(ctx, net.ParseIP("127.0.0.1"), "", false, 32)
	if res.infra {
		if strings.Contains(res.detail, "ICMP") || strings.Contains(res.detail, "socket") {
			t.Skipf("ICMP unavailable in this environment: %s", res.detail)
		}
		t.Fatalf("expired ping deadline must not be infrastructure: %+v", res)
	}
	if res.errCode != model.ErrorTimeout || !res.attempted {
		t.Fatalf("expired ping deadline = %+v", res)
	}
}

func TestValidateSpecPlatformRules(t *testing.T) {
	cases := []struct {
		name string
		p    model.ProbeSpec
		ok   bool
	}{
		{"ping", model.ProbeSpec{Name: "p", Type: model.ProbePing}, true},
		{"tcp-no-port", model.ProbeSpec{Name: "t", Type: model.ProbeTCP}, false},
		{"udp-echo", model.ProbeSpec{Name: "u", Type: model.ProbeUDP, Port: 7, Mode: model.UDPReply}, true},
		{"udp-bad-mode", model.ProbeSpec{Name: "u", Type: model.ProbeUDP, Port: 7, Mode: "x"}, false},
		{"unknown", model.ProbeSpec{Name: "x", Type: "x"}, false},
	}
	for _, tc := range cases {
		err := ValidateSpec(tc.p)
		if (err == nil) != tc.ok {
			t.Errorf("%s: expected ok=%v, got err=%v", tc.name, tc.ok, err)
		}
	}
	if runtime.GOOS != "linux" {
		if err := ValidateSpec(model.ProbeSpec{Name: "u", Type: model.ProbeUDP, Port: 7, Mode: model.UDPClosed}); err == nil {
			t.Error("closed UDP mode should be rejected outside Linux")
		}
	}
}
