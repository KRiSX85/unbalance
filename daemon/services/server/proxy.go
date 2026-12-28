package server

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

// Forwarded headers (X-Forwarded-Host, X-Forwarded-Proto and Forwarded) can be
// set by any client. They describe the public address of the page only when
// the connection comes from a proxy the administrator listed with
// --trusted-proxies. By default none is trusted and they are ignored.

// ParseTrustedProxies parses IP addresses and CIDR ranges. Any invalid entry,
// or a range that covers every address, rejects the whole list, so a mistake
// never widens trust.
func ParseTrustedProxies(entries []string) ([]netip.Prefix, error) {
	prefixes := make([]netip.Prefix, 0, len(entries))
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(entry)
		if err != nil {
			addr, addrErr := netip.ParseAddr(entry)
			if addrErr != nil || addr.Zone() != "" {
				return nil, fmt.Errorf("%q is not an IP address or CIDR range", entry)
			}
			addr = addr.Unmap()
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}
		if prefix.Bits() == 0 {
			return nil, fmt.Errorf("%q would trust every address", entry)
		}
		if prefix.Addr().Is4In6() {
			return nil, fmt.Errorf("%q: write IPv4 ranges in IPv4 form", entry)
		}
		prefixes = append(prefixes, prefix.Masked())
	}
	return prefixes, nil
}

// fromTrustedProxy reports whether the connection's own peer, never a
// forwarded address, is a listed proxy.
func (s *Server) fromTrustedProxy(r *http.Request) bool {
	if s.ctx == nil || len(s.ctx.TrustedProxies) == 0 {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap().WithZone("")
	for _, prefix := range s.ctx.TrustedProxies {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// checkOrigin gates every websocket upgrade, also while authentication is
// disabled: the page must have been loaded from this server's own address.
func (s *Server) checkOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, s.externalHost(r))
}

func (s *Server) externalOrigin(r *http.Request) string {
	host := s.externalHost(r)
	if host == "" {
		return ""
	}
	return s.externalProto(r) + "://" + host
}

func (s *Server) externalHost(r *http.Request) string {
	if s.fromTrustedProxy(r) {
		if host := forwardedValue(r, "X-Forwarded-Host", "host"); host != "" {
			return host
		}
	}
	return r.Host
}

func (s *Server) externalProto(r *http.Request) string {
	if s.fromTrustedProxy(r) {
		if proto := normalizeRequestProto(forwardedValue(r, "X-Forwarded-Proto", "proto")); proto != "" {
			return proto
		}
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

func (s *Server) externalSecure(r *http.Request) bool {
	return s.externalProto(r) == "https"
}

// forwardedValue reads name, or key from the standard Forwarded header when
// name is absent. A client can send its own copy ahead of the one a proxy
// appends, so a header with conflicting values is ambiguous and ignored.
func forwardedValue(r *http.Request, name, key string) string {
	if values := r.Header.Values(name); len(values) > 0 {
		return soleValue(splitForwarded(values))
	}
	found := []string{}
	for _, element := range splitForwarded(r.Header.Values("Forwarded")) {
		for _, part := range strings.Split(element, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), key) {
				found = append(found, strings.Trim(strings.TrimSpace(v), `"`))
			}
		}
	}
	return soleValue(found)
}

func splitForwarded(values []string) []string {
	out := []string{}
	for _, value := range strings.Split(strings.Join(values, ","), ",") {
		out = append(out, strings.TrimSpace(value))
	}
	return out
}

func soleValue(values []string) string {
	sole := ""
	for i, value := range values {
		value = strings.Trim(value, `"`)
		if i > 0 && !strings.EqualFold(value, sole) {
			return ""
		}
		sole = value
	}
	return sole
}

func normalizeRequestProto(proto string) string {
	switch strings.ToLower(strings.TrimSpace(proto)) {
	case "http", "https":
		return strings.ToLower(strings.TrimSpace(proto))
	case "ws":
		return "http"
	case "wss":
		return "https"
	default:
		return ""
	}
}
