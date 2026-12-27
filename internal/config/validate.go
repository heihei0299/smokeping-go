package config

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/heihei0299/smokeping-go/internal/probe"
)

// ValidateRuntime checks probe requirements that depend on the type and the
// current operating system. If localOnly is true, probes assigned to remote
// agents are skipped because those execute on the agent's platform.
func ValidateRuntime(rt *Runtime, localOnly bool) error {
	if rt == nil {
		return errors.New("nil configuration")
	}
	if localOnly {
		for i := range rt.Assignments {
			a := &rt.Assignments[i]
			if a.AgentID != "" {
				continue
			}
			if err := probe.ValidateSpec(a.Probe); err != nil {
				return err
			}
		}
		return nil
	}
	for _, p := range rt.Probes {
		if err := probe.ValidateSpec(p); err != nil {
			return err
		}
	}
	return nil
}

func validHost(h string) error {
	if len(h) > 253 || hasControl(h) || strings.ContainsAny(h, " \t\r\n/\\") {
		return errors.New("contains invalid characters")
	}
	if strings.Contains(h, ":") {
		if strings.HasPrefix(h, "[") || strings.TrimSpace(h) != h {
			return errors.New("IPv6 literals must be written without brackets")
		}
		addr, err := netip.ParseAddr(h)
		if err != nil || !addr.Is6() {
			return errors.New("invalid IP address")
		}
		if addr.Is4In6() && addr.Zone() != "" {
			return errors.New("IPv4-mapped IPv6 addresses must not include a zone")
		}
		if zone := addr.Zone(); zone != "" && !validZone(zone) {
			return errors.New("invalid IPv6 zone")
		}
		return nil
	}
	if isIP(h) {
		return nil
	}
	if strings.HasSuffix(h, ".") {
		h = strings.TrimSuffix(h, ".")
	}
	if h == "" || len(h) > 253 {
		return errors.New("invalid hostname")
	}
	for _, label := range strings.Split(h, ".") {
		if len(label) == 0 || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return errors.New("invalid hostname label")
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z') && !(r >= 'A' && r <= 'Z') && !(r >= '0' && r <= '9') && r != '-' && r != '_' {
				return errors.New("hostname contains unsupported characters; use an IP address for internationalized names")
			}
		}
	}
	return nil
}

func validZone(zone string) bool {
	if zone == "" || len(zone) > 64 {
		return false
	}
	for _, r := range zone {
		if !(r >= 'a' && r <= 'z') && !(r >= 'A' && r <= 'Z') && !(r >= '0' && r <= '9') &&
			r != '_' && r != '-' && r != '.' && r != ':' {
			return false
		}
	}
	return true
}

func isIP(h string) bool {
	// Avoid importing net here twice in other files; net.ParseIP is cheap for
	// configuration values. It accepts both IPv4 and IPv6.
	return parseIP(h)
}

func normalizeGroup(g string) string {
	g = strings.TrimSpace(g)
	g = strings.Trim(g, "/")
	if g == "" {
		return ""
	}
	parts := strings.Split(g, "/")
	out := parts[:0]
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "/")
}

func validGroup(g string) error {
	if len(g) > 256 || !utf8.ValidString(g) || hasControl(g) {
		return errors.New("invalid group path")
	}
	for _, segment := range strings.Split(g, "/") {
		if segment == "" || len(segment) > 64 {
			return errors.New("empty or overlong group segment")
		}
		for _, r := range segment {
			if !(unicode.IsLetter(r) || unicode.IsDigit(r)) && r != '_' && r != '-' && r != '.' && r != ' ' {
				return fmt.Errorf("unsupported character %q in group", r)
			}
		}
	}
	return nil
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return true
		}
	}
	return false
}
func validAlertField(f string) bool {
	switch f {
	case "loss_pct", "rtt_median_ms", "rtt_avg_ms", "rtt_max_ms", "rtt_stddev_ms":
		return true
	default:
		return false
	}
}
