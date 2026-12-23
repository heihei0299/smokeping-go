package probe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"syscall"

	"github.com/heihei0299/smokeping-go/internal/model"
)

func parseTarget(host, family string) (net.IP, string, bool, error) {
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return nil, "", false, fmt.Errorf("probe target is not an IP address: %q", host)
	}
	addr = addr.Unmap()
	if family == model.FamilyIPv4 && !addr.Is4() {
		return nil, "", false, fmt.Errorf("target %s is not IPv4", host)
	}
	if family == model.FamilyIPv6 && !addr.Is6() {
		return nil, "", false, fmt.Errorf("target %s is not IPv6", host)
	}
	zone := addr.Zone()
	if !addr.Is6() {
		zone = ""
	}
	return net.IP(addr.AsSlice()), zone, addr.Is6(), nil
}

func requestTarget(req model.ProbeRequest) (net.IP, string, bool, error) {
	if req.Resolved {
		ip := net.ParseIP(req.ResolvedIP)
		if ip == nil {
			return nil, "", false, fmt.Errorf("invalid resolved IP %q", req.ResolvedIP)
		}
		v6 := ip.To4() == nil
		zone := ""
		if v6 {
			zone = req.ResolvedZone
		}
		return ip, zone, v6, nil
	}
	return parseTarget(req.Host, req.Family)
}

func isTimeout(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, syscall.ETIMEDOUT) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func isPermError(err error) bool {
	return errors.Is(err, os.ErrPermission) ||
		errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.EACCES)
}

func classifyNetError(err error) (code string, infra bool) {
	if err == nil {
		return "", false
	}
	if isTimeout(err) {
		return model.ErrorTimeout, false
	}
	if isPermError(err) {
		return "permission", true
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return model.ErrorRefused, false
	}
	if errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) {
		return "unreachable", false
	}
	if errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) || errors.Is(err, syscall.ENOBUFS) {
		return "resource", true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return model.ErrorTimeout, false
	}
	return "unreachable", false
}

// contextFailure classifies an operation interrupted by a context. A sample
// deadline is an ordinary target timeout; only caller cancellation is an
// infrastructure failure.
func contextFailure(ctx context.Context, res sampleResult, err error) (sampleResult, bool) {
	ctxErr := ctx.Err()
	if ctxErr == nil {
		return res, false
	}
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		res.errCode = model.ErrorTimeout
		res.infra = false
		res.attempted = true
		res.detail = err.Error()
		return res, true
	}
	res.ok = false
	res.errCode = "canceled"
	res.infra = true
	res.detail = ctxErr.Error()
	return res, true
}
