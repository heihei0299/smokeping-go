package probe

import (
	"context"
	"errors"
	"net"
	"runtime"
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
