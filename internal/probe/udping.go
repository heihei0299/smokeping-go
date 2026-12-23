package probe

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"syscall"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

type udpProber struct{}

func (udpProber) Measure(ctx context.Context, req model.ProbeRequest) model.Outcome {
	ip, zone, v6, err := requestTarget(req)
	if err != nil {
		return model.Outcome{Infra: true, ErrorDetail: err.Error()}
	}
	n := req.Samples
	if n < 1 {
		n = 1
	}
	results, infra := runSamples(ctx, n, req.Spacing, req.Timeout, func(sctx context.Context) sampleResult {
		return udpOne(sctx, ip, zone, v6, req.Port, req.Mode, req.PayloadSize)
	})
	if ctx.Err() != nil {
		return model.Outcome{Infra: true, ErrorDetail: ctx.Err().Error()}
	}
	return collectOutcome(results, infra, req.Host)
}

func udpOne(ctx context.Context, ip net.IP, zone string, v6 bool, port int, mode string, payloadSize int) sampleResult {
	if mode == "" {
		mode = model.UDPReply
	}
	if payloadSize < 16 {
		payloadSize = 16
	}
	network := "udp4"
	if v6 {
		network = "udp6"
	}
	raddr := &net.UDPAddr{IP: ip, Port: port, Zone: zone}
	conn, err := net.DialUDP(network, nil, raddr)
	if err != nil {
		return sampleResult{infra: true, detail: fmt.Sprintf("open UDP socket: %v", err)}
	}
	defer conn.Close()
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(2 * time.Second)
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return sampleResult{infra: true, detail: fmt.Sprintf("set UDP deadline: %v", err)}
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()

	payload := make([]byte, payloadSize)
	if _, err := rand.Read(payload); err != nil {
		return sampleResult{infra: true, detail: fmt.Sprintf("generate UDP payload: %v", err)}
	}
	nonce := payload[:16]
	res := sampleResult{attempted: true}
	start := time.Now()
	_, err = conn.Write(payload)
	if err != nil {
		if mode == model.UDPClosed && errors.Is(err, syscall.ECONNREFUSED) {
			res.ok = true
			res.rtt = nonNegativeSince(start)
			return res
		}
		return udpFailure(ctx, res, err)
	}

	buf := make([]byte, 65535)
	if mode == model.UDPReply {
		for {
			n, err := conn.Read(buf)
			if err != nil {
				return udpFailure(ctx, res, err)
			}
			if n >= len(nonce) && bytes.Equal(buf[:len(nonce)], nonce) {
				res.ok = true
				res.rtt = nonNegativeSince(start)
				return res
			}
		}
	}

	// Closed-port mode: an ICMP port-unreachable is surfaced by the connected
	// UDP socket as ECONNREFUSED on the next read. A real UDP reply indicates
	// an open service, not a closed-port response, so keep waiting until the
	// deadline instead of treating the reply as success.
	for {
		_, err := conn.Read(buf)
		if err != nil {
			if errors.Is(err, syscall.ECONNREFUSED) && ctx.Err() == nil {
				res.ok = true
				res.rtt = nonNegativeSince(start)
				return res
			}
			return udpFailure(ctx, res, err)
		}
	}
}

func udpFailure(ctx context.Context, res sampleResult, err error) sampleResult {
	if ctx.Err() != nil {
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			res.errCode = model.ErrorTimeout
			res.detail = err.Error()
			return res
		case errors.Is(ctx.Err(), context.Canceled):
			res.errCode = "canceled"
			res.infra = true
			res.detail = ctx.Err().Error()
			return res
		}
	}
	code, infra := classifyNetError(err)
	res.errCode = code
	res.infra = infra
	res.detail = err.Error()
	return res
}

func nonNegativeSince(start time.Time) time.Duration {
	d := time.Since(start)
	if d < 0 {
		return 0
	}
	return d
}
