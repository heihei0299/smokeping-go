// Package probe contains the native ICMP, TCP and UDP measurement engines.
package probe

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

// ValidateSpec performs requirements that depend on the probe type and the
// current operating system. Syntax checks already happen during config load.
func ValidateSpec(p model.ProbeSpec) error {
	switch p.Type {
	case model.ProbePing:
		if p.Port != 0 || p.Mode != "" {
			return fmt.Errorf("probe %q: ping does not accept port or mode", p.Name)
		}
	case model.ProbeTCP:
		if p.Port < 1 || p.Port > 65535 {
			return fmt.Errorf("probe %q: tcping requires a port between 1 and 65535", p.Name)
		}
		if p.Mode != "" {
			return fmt.Errorf("probe %q: tcping does not accept mode", p.Name)
		}
	case model.ProbeUDP:
		if p.Port < 1 || p.Port > 65535 {
			return fmt.Errorf("probe %q: udping requires a port between 1 and 65535", p.Name)
		}
		switch p.Mode {
		case model.UDPReply, model.UDPClosed:
		default:
			return fmt.Errorf("probe %q: udping mode must be echo or closed", p.Name)
		}
		if p.Mode == model.UDPClosed && runtime.GOOS != "linux" {
			return fmt.Errorf("probe %q: udping mode closed is currently supported only on Linux", p.Name)
		}
	default:
		return fmt.Errorf("probe %q: unknown type %q", p.Name, p.Type)
	}
	return nil
}

// New returns a Prober for the validated probe type.
func New(probeType string) (model.Prober, error) {
	switch probeType {
	case model.ProbePing:
		return pingProber{}, nil
	case model.ProbeTCP:
		return tcpProber{}, nil
	case model.ProbeUDP:
		return udpProber{}, nil
	default:
		return nil, fmt.Errorf("probe: unknown type %q", probeType)
	}
}

type sampleResult struct {
	rtt       time.Duration
	ok        bool
	attempted bool
	errCode   string
	detail    string
	infra     bool
}

// runSamples launches one bounded goroutine per scheduled sample. Samples are
// spaced relative to a shared start time. Any collector-local failure makes
// the whole round infrastructure-failed so it cannot be reported as loss.
func runSamples(ctx context.Context, n int, spacing, timeout time.Duration, fn func(context.Context) sampleResult) ([]sampleResult, bool) {
	results := make([]sampleResult, n)
	start := time.Now()
	done := make(chan struct{})
	finished := make(chan struct{}, n)
	for i := 0; i < n; i++ {
		i := i
		go func() {
			defer func() { finished <- struct{}{} }()
			at := start.Add(time.Duration(i) * spacing)
			if d := time.Until(at); d > 0 {
				timer := time.NewTimer(d)
				select {
				case <-ctx.Done():
					timer.Stop()
					results[i] = contextSampleResult(ctx)
					return
				case <-timer.C:
				}
			}
			if err := ctx.Err(); err != nil {
				results[i] = contextSampleResult(ctx)
				return
			}
			sctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			r := fn(sctx)
			if err := ctx.Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
				r.ok = false
				r.infra = true
				r.errCode = "canceled"
				r.detail = err.Error()
			}
			results[i] = r
		}()
	}
	go func() {
		for i := 0; i < n; i++ {
			<-finished
		}
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		<-done
	}
	infra := false
	for _, r := range results {
		if r.infra || r.errCode == "canceled" {
			infra = true
			break
		}
	}
	return results, infra
}

func contextSampleResult(ctx context.Context) sampleResult {
	err := ctx.Err()
	if errors.Is(err, context.DeadlineExceeded) {
		// The sample never entered the probe function, so it must not be
		// reported as a sent packet or as target loss.
		return sampleResult{attempted: false, errCode: model.ErrorTimeout, detail: err.Error()}
	}
	return sampleResult{attempted: false, errCode: "canceled", detail: err.Error()}
}

func collectOutcome(results []sampleResult, infra bool, resolved string) model.Outcome {
	out := model.Outcome{ResolvedAddr: resolved}
	attempted := 0
	unattempted := 0
	for _, r := range results {
		if r.attempted {
			attempted++
		} else {
			unattempted++
		}
	}
	if infra && !(attempted > 0 && unattempted > 0) {
		out.Infra = true
		for _, r := range results {
			if r.infra || r.errCode == "canceled" {
				out.ErrorDetail = r.detail
				if out.ErrorDetail == "" {
					out.ErrorDetail = r.errCode
				}
				break
			}
		}
		if out.ErrorDetail == "" {
			out.ErrorDetail = "collector failure"
		}
		return out
	}
	if attempted == 0 {
		// No sample entered its probe function (for example because the
		// round deadline expired first). Report this explicitly as an
		// infrastructure failure so callers cannot mistake the empty
		// Sent/Received counts for a successful zero-loss round or target
		// packet loss.
		out.Infra = true
		out.Error = model.ErrorTimeout
		detail := "no probe attempts"
		for _, r := range results {
			switch {
			case r.detail != "":
				detail += ": " + r.detail
			case r.errCode != "":
				detail += ": " + r.errCode
			default:
				continue
			}
			break
		}
		out.ErrorDetail = detail
		return out
	}
	for _, r := range results {
		if r.attempted {
			out.Sent++
		}
		if r.ok {
			out.Received++
			out.RTTs = append(out.RTTs, r.rtt)
			continue
		}
		if out.Error == "" && r.attempted {
			out.Error = r.errCode
			if out.Error == "" {
				out.Error = "unreachable"
			}
		}
	}
	if unattempted > 0 {
		// Some samples ran and some never entered their probe function (for
		// example because the round deadline expired partway through). The
		// round is incomplete: keep only actual attempts/counts, but mark it
		// as infrastructure so the unattempted samples are not mistaken for
		// target packet loss or a successful round.
		out.Infra = true
		out.Error = ""
		out.ErrorDetail = fmt.Sprintf("incomplete round: %d of %d samples not attempted", unattempted, len(results))
		for _, r := range results {
			if r.attempted {
				continue
			}
			if r.errCode != "" {
				out.Error = r.errCode
			}
			if r.detail != "" {
				out.ErrorDetail += ": " + r.detail
			}
			break
		}
		if out.Error == "" {
			out.Error = "incomplete"
		}
		return out
	}
	if out.Error == "" && out.Received < out.Sent {
		out.Error = model.ErrorTimeout
	}
	return out
}
