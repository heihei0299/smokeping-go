package probe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"syscall"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

type tcpProber struct{}

func (tcpProber) Measure(ctx context.Context, req model.ProbeRequest) model.Outcome {
	_, _, v6, err := requestTarget(req)
	if err != nil {
		return model.Outcome{Infra: true, ErrorDetail: err.Error()}
	}
	target := net.JoinHostPort(req.Host, strconv.Itoa(req.Port))
	network := "tcp4"
	if v6 {
		network = "tcp6"
	}
	n := req.Samples
	if n < 1 {
		n = 1
	}
	results, infra := runSamples(ctx, n, req.Spacing, req.Timeout, func(sctx context.Context) sampleResult {
		return tcpOne(sctx, network, target, req.Timeout)
	})
	if ctx.Err() != nil {
		return model.Outcome{Infra: true, ErrorDetail: ctx.Err().Error()}
	}
	return collectOutcome(results, infra, req.Host)
}

func tcpOne(ctx context.Context, network, target string, timeout time.Duration) sampleResult {
	res := sampleResult{attempted: true}
	dialer := net.Dialer{Timeout: timeout}
	start := time.Now()
	conn, err := dialer.DialContext(ctx, network, target)
	if err != nil {
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				res.errCode = model.ErrorTimeout
				res.detail = err.Error()
				return res
			}
			res.errCode = "canceled"
			res.infra = true
			res.detail = ctx.Err().Error()
			return res
		}
		if errors.Is(err, syscall.ECONNREFUSED) {
			res.errCode = model.ErrorRefused
			res.detail = err.Error()
			return res
		}
		code, infra := classifyNetError(err)
		res.errCode = code
		res.infra = infra
		res.detail = err.Error()
		return res
	}
	rtt := time.Since(start)
	if rtt < 0 {
		rtt = 0
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	_ = conn.Close()
	res.ok = true
	res.rtt = rtt
	res.errCode = ""
	res.detail = fmt.Sprintf("target %s", target)
	return res
}
