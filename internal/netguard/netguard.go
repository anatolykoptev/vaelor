// Package netguard refuses caller-supplied target URLs that would make a
// downstream fetcher reach internal infrastructure (SSRF, #853).
//
// It is a pre-dispatch check for URLs vaelor hands to an out-of-process
// fetcher (ox-browser). It is NOT a dial-time guard: DNS can change between
// this resolution and the fetcher's own, so the fetcher must still guard its
// own dials. The block list and the fail-closed rules mirror go-kit
// httputil.CheckURL (v0.97.20+); vaelor still pins go-kit v0.97.18, whose
// vendored tree lacks httputil, and moving to v0.97.20+ also raises the go
// directive to 1.27. Once go-kit is bumped, replace this package with
// httputil.CheckRawURL.
//
// Stdlib-only leaf package: it imports nothing from this module.
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
)

// ErrBlocked wraps every refusal CheckURL returns.
var ErrBlocked = errors.New("netguard: target URL blocked")

// Resolver resolves a host name to IP addresses. *net.Resolver satisfies it;
// tests pass a fake so no check ever touches the network.
type Resolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

// blockedPrefixes are the ranges netip.Addr predicates do not cover (IANA
// special-purpose registries, RFC 6890 and updates, plus IPv6 transition
// prefixes that embed an IPv4 address). Whole prefixes are blocked.
var blockedPrefixes = mustPrefixes(
	"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24",
	"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
	"::/96", "::ffff:0:0:0/96", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64",
	"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20", "5f00::/16", "fec0::/10",
)

func mustPrefixes(cidrs ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}

// IsBlockedIP reports whether ip is loopback, private, link-local (incl. the
// 169.254.169.254 cloud metadata address), unspecified, multicast, or in a
// reserved/transition range. A nil or malformed IP is blocked (fail closed);
// an IPv4-mapped IPv6 address is judged by the IPv4 it carries.
func IsBlockedIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap().WithZone("")
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsUnspecified() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() || addr.IsMulticast() {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// CheckURL parses raw and refuses it unless it is an http(s) URL whose host
// is a public address. A literal IP is judged directly; a name is resolved
// with the default resolver and refused if ANY answer is blocked. Resolver
// errors and empty answers are refusals (fail closed).
func CheckURL(ctx context.Context, raw string) error {
	return CheckURLWith(ctx, raw, net.DefaultResolver)
}

// CheckURLWith is CheckURL with an injectable resolver.
func CheckURLWith(ctx context.Context, raw string, res Resolver) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: parse %q: %w", ErrBlocked, raw, err)
	}
	if s := strings.ToLower(u.Scheme); s != "http" && s != "https" {
		return fmt.Errorf("%w: scheme %q not allowed (http/https only)", ErrBlocked, u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("%w: empty host", ErrBlocked)
	}
	if ip := net.ParseIP(host); ip != nil {
		if IsBlockedIP(ip) {
			return fmt.Errorf("%w: %s", ErrBlocked, ip)
		}
		return nil
	}
	if looksLikeNumericIP(host) {
		return fmt.Errorf("%w: host %q looks like a non-standard IP encoding", ErrBlocked, host)
	}
	addrs, err := res.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("%w: resolve %q: %w", ErrBlocked, host, err)
	}
	if len(addrs) == 0 {
		return fmt.Errorf("%w: %q resolved to no addresses", ErrBlocked, host)
	}
	for _, a := range addrs {
		if IsBlockedIP(a.IP) {
			return fmt.Errorf("%w: %s resolves to %s", ErrBlocked, host, a.IP)
		}
	}
	return nil
}

// maxNumericParts is how many dot-separated parts inet_aton accepts.
const maxNumericParts = 4

// looksLikeNumericIP reports whether host is made only of 1-4 dot-separated
// decimal, octal or 0x-hex parts — a form net.ParseIP rejects but a permissive
// resolver (glibc inet_aton: "2130706433", "0x7f000001", "127.1", "0177.0.0.1")
// still reads as an IPv4 literal. Such a host is never a DNS name, so refusing
// it cannot reject a legitimate target.
func looksLikeNumericIP(host string) bool {
	parts := strings.Split(strings.TrimSuffix(host, "."), ".")
	if len(parts) > maxNumericParts {
		return false
	}
	for _, p := range parts {
		if !isNumericPart(p) {
			return false
		}
	}
	return true
}

func isNumericPart(p string) bool {
	if p == "" {
		return false
	}
	if strings.HasPrefix(p, "0x") || strings.HasPrefix(p, "0X") {
		return strings.IndexFunc(p[2:], notHexDigit) < 0 // bare "0x" parses as zero in glibc
	}
	return strings.IndexFunc(p, notDecimalDigit) < 0
}

func notDecimalDigit(r rune) bool { return r < '0' || r > '9' }

func notHexDigit(r rune) bool {
	return notDecimalDigit(r) && (r < 'a' || r > 'f') && (r < 'A' || r > 'F')
}
