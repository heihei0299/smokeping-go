package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
)

func parseIP(s string) bool {
	_, err := netip.ParseAddr(s)
	return err == nil
}

func parseHTTPURL(raw string) (*url.URL, error) {
	if len(raw) > 2048 {
		return nil, errors.New("URL is too long")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("invalid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, errors.New("URL host is required")
	}
	if u.User != nil {
		return nil, errors.New("credentials in URLs are not accepted; use dedicated fields")
	}
	if u.Fragment != "" {
		return nil, errors.New("URL fragments are not accepted")
	}
	if strings.ContainsAny(raw, "\r\n\t ") {
		return nil, errors.New("URL contains whitespace")
	}
	return u, nil
}

func isLoopbackURL(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
