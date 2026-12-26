// Package netguard enforces dial-time SSRF protection (blocking loopback, RFC1918 private nets,
// link-local / cloud metadata IMDS, CGNAT, multicast, reserved, and DNS-rebinding targets) and
// provides cross-platform subprocess process-group cleanup helpers.
package netguard

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// BlockedError reports a host or address the SSRF policy refuses. Callers detect it with
// errors.As, so a refusal is told apart from a transport failure without reading the message.
type BlockedError struct{ msg string }

func (e *BlockedError) Error() string { return e.msg }

func blockedf(format string, a ...any) error {
	return &BlockedError{msg: fmt.Sprintf(format, a...)}
}

// EnvAllowLoopback is the explicit opt-in environment variable permitting loopback (127.0.0.0/8,
// ::1, localhost) targets for local test harnesses and development fixtures. Even when set to "1",
// cloud metadata (169.254.0.0/16), RFC1918 private LANs, CGNAT, and 0.0.0.0/8 remain strictly blocked.
const EnvAllowLoopback = "TIDED_ALLOW_LOOPBACK"

// Policy controls which IP ranges and hostnames SafeDialContext permits.
// Zero value is fail-closed public-internet only.
type Policy struct {
	// AllowLoopback permits 127.0.0.0/8, ::1, and localhost/.localhost (still blocking IMDS,
	// RFC1918 private LANs, CGNAT, 0.0.0.0/8, and reserved ranges).
	AllowLoopback bool
	// AllowPrivate permits RFC1918 / IPv6 ULA private networks (used only when an explicit
	// caller opts into local/private endpoints). Cloud metadata (169.254.0.0/16, fe80::/10,
	// 100.100.100.200) and 0.0.0.0/8 are ALWAYS blocked regardless of this flag.
	AllowPrivate bool
}

// DefaultPolicy returns the fail-closed public-only policy, honoring TIDED_ALLOW_LOOPBACK=1
// when explicitly configured for local fixtures.
func DefaultPolicy() Policy {
	return Policy{AllowLoopback: AllowLoopbackFromEnv()}
}

// AllowLoopbackFromEnv reports whether TIDED_ALLOW_LOOPBACK is explicitly set to "1" or "true".
func AllowLoopbackFromEnv() bool {
	v := strings.TrimSpace(os.Getenv(EnvAllowLoopback))
	return v == "1" || strings.EqualFold(v, "true")
}

var (
	blockedAlwaysV4 = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),       // "this network" (0.1.2.3 etc.)
		netip.MustParsePrefix("100.64.0.0/10"),   // CGNAT / shared address space (incl. 100.100.100.200)
		netip.MustParsePrefix("169.254.0.0/16"),  // Link-local & AWS/GCP/Azure/ECS IMDS
		netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
		netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
		netip.MustParsePrefix("198.18.0.0/15"),   // Benchmarking
		netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
		netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
		netip.MustParsePrefix("224.0.0.0/4"),     // Multicast
		netip.MustParsePrefix("240.0.0.0/4"),     // Reserved / Broadcast
	}
	privateV4 = []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
	}
	loopbackV4 = netip.MustParsePrefix("127.0.0.0/8")

	blockedAlwaysV6 = []netip.Prefix{
		netip.MustParsePrefix("::/128"),        // Unspecified
		netip.MustParsePrefix("100::/64"),      // Discard-only
		netip.MustParsePrefix("2001:db8::/32"), // Documentation
		netip.MustParsePrefix("fe80::/10"),     // Link-local
		netip.MustParsePrefix("ff00::/8"),      // Multicast
	}
	privateV6  = netip.MustParsePrefix("fc00::/7") // Unique local address (ULA)
	loopbackV6 = netip.MustParsePrefix("::1/128")
)

// ValidateAddr enforces SSRF IP policy on a single parsed IP address (unmapping IPv4-in-IPv6 first).
func ValidateAddr(addr netip.Addr, p Policy) error {
	if !addr.IsValid() {
		return errors.New("netguard: invalid IP address")
	}
	ip := addr.Unmap()
	if ip.Is4() {
		if loopbackV4.Contains(ip) {
			if p.AllowLoopback {
				return nil
			}
			return blockedf("netguard: loopback address %s is blocked", ip)
		}
		for _, pfx := range blockedAlwaysV4 {
			if pfx.Contains(ip) {
				return blockedf("netguard: restricted address %s (%s) is blocked", ip, pfx)
			}
		}
		for _, pfx := range privateV4 {
			if pfx.Contains(ip) {
				if p.AllowPrivate {
					return nil
				}
				return blockedf("netguard: private address %s is blocked", ip)
			}
		}
		return nil
	}
	if loopbackV6.Contains(ip) {
		if p.AllowLoopback {
			return nil
		}
		return blockedf("netguard: loopback address %s is blocked", ip)
	}
	for _, pfx := range blockedAlwaysV6 {
		if pfx.Contains(ip) {
			return blockedf("netguard: restricted address %s (%s) is blocked", ip, pfx)
		}
	}
	if privateV6.Contains(ip) {
		if p.AllowPrivate {
			return nil
		}
		return blockedf("netguard: private address %s is blocked", ip)
	}
	return nil
}

// ParseAltIPv4 detects alternate IPv4 host encodings accepted by OS resolvers (decimal integer
// 2130706433, hex 0x7f000001, octal 0177.0.0.1, and 2- or 3-part shorthand like 127.1 or
// 169.254.43518) that netip.ParseAddr rejects.
func ParseAltIPv4(host string) (netip.Addr, bool) {
	h := strings.TrimSpace(host)
	if h == "" {
		return netip.Addr{}, false
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return addr.Unmap(), true
	}
	parts := strings.Split(h, ".")
	if len(parts) < 1 || len(parts) > 4 {
		return netip.Addr{}, false
	}
	nums := make([]uint64, len(parts))
	for i, part := range parts {
		if part == "" {
			return netip.Addr{}, false
		}
		v, ok := parseIPv4Part(part)
		if !ok {
			return netip.Addr{}, false
		}
		nums[i] = v
	}
	var ip uint32
	switch len(nums) {
	case 1:
		if nums[0] > 0xffffffff {
			return netip.Addr{}, false
		}
		ip = uint32(nums[0])
	case 2:
		if nums[0] > 0xff || nums[1] > 0xffffff {
			return netip.Addr{}, false
		}
		ip = uint32(nums[0]<<24 | nums[1])
	case 3:
		if nums[0] > 0xff || nums[1] > 0xff || nums[2] > 0xffff {
			return netip.Addr{}, false
		}
		ip = uint32(nums[0]<<24 | nums[1]<<16 | nums[2])
	case 4:
		if nums[0] > 0xff || nums[1] > 0xff || nums[2] > 0xff || nums[3] > 0xff {
			return netip.Addr{}, false
		}
		ip = uint32(nums[0]<<24 | nums[1]<<16 | nums[2]<<8 | nums[3])
	}
	return netip.AddrFrom4([4]byte{byte(ip >> 24), byte(ip >> 16), byte(ip >> 8), byte(ip)}), true
}

func parseIPv4Part(s string) (uint64, bool) {
	low := strings.ToLower(s)
	switch {
	case strings.HasPrefix(low, "0x"):
		if len(low) < 3 {
			// "0x" with no digits is 0 to the clients that read hexadecimal parts (WHATWG URL,
			// IPv4 number parser), so 0x7f.0x.0x.1 is 127.0.0.1.
			return 0, true
		}
		v, err := strconv.ParseUint(low[2:], 16, 64)
		return v, err == nil
	case len(low) > 1 && low[0] == '0':
		v, err := strconv.ParseUint(low[1:], 8, 64)
		return v, err == nil
	default:
		v, err := strconv.ParseUint(low, 10, 64)
		return v, err == nil
	}
}

// ValidateHost checks a hostname or IP literal (without port) before DNS resolution.
// Always rejects cloud metadata hostnames and non-canonical IPv4 encodings pointing to blocked IPs.
func ValidateHost(host string, p Policy) error {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return errors.New("netguard: empty host")
	}
	if h == "metadata.google.internal" || h == "metadata" || h == "metadata.goog" {
		return blockedf("netguard: metadata host %q is blocked", host)
	}
	if !p.AllowPrivate && strings.HasSuffix(h, ".internal") {
		return blockedf("netguard: internal host %q is blocked", host)
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		if p.AllowLoopback {
			return nil
		}
		return blockedf("netguard: loopback host %q is blocked", host)
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return ValidateAddr(addr, p)
	}
	if addr, ok := ParseAltIPv4(h); ok {
		return ValidateAddr(addr, p)
	}
	if ip := net.ParseIP(h); ip != nil {
		if addr, ok := netip.AddrFromSlice(ip); ok {
			return ValidateAddr(addr, p)
		}
	}
	return nil
}

// ResolveAndValidate resolves host (with optional port stripped) and checks every returned IP
// against p. Returns the validated IPs in resolver order.
func ResolveAndValidate(ctx context.Context, host string, p Policy) ([]netip.Addr, error) {
	if err := ValidateHost(host, p); err != nil {
		return nil, err
	}
	h := strings.TrimSpace(host)
	if addr, ok := ParseAltIPv4(h); ok {
		if err := ValidateAddr(addr, p); err != nil {
			return nil, err
		}
		return []netip.Addr{addr}, nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, h)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("netguard: no IP addresses resolved for %q", host)
	}
	out := make([]netip.Addr, 0, len(ips))
	for _, ipa := range ips {
		addr, ok := netip.AddrFromSlice(ipa.IP)
		if !ok {
			return nil, fmt.Errorf("netguard: unparseable resolved IP for %q", host)
		}
		if err := ValidateAddr(addr, p); err != nil {
			return nil, fmt.Errorf("netguard: host %q resolved to blocked address: %w", host, err)
		}
		out = append(out, addr.Unmap())
	}
	return out, nil
}

// SafeDialContext returns a net.Dialer-compatible DialContext that resolves DNS once, validates
// EVERY resolved IP against policy p, and dials the validated IP literal directly so DNS rebinding
// between lookup and connect is impossible.
func SafeDialContext(base *net.Dialer, p Policy) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return SafeDialContextFunc(base, func() Policy { return p })
}

// SafeDialContextFunc resolves DNS once, validates EVERY resolved IP against policyFn(), and
// dials the validated IP literal directly so DNS rebinding between lookup and connect is impossible.
func SafeDialContextFunc(base *net.Dialer, policyFn func() Policy) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if base == nil {
		base = &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	}
	if policyFn == nil {
		policyFn = DefaultPolicy
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("netguard: invalid dial address %q: %w", address, err)
		}
		addrs, err := ResolveAndValidate(ctx, host, policyFn())
		if err != nil {
			return nil, err
		}
		var lastErr error
		for _, ip := range addrs {
			conn, dialErr := base.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
}

// NewSafeTransport constructs an *http.Transport with dial-time SSRF enforcement, HTTP/2 pooling,
// and conservative connection reuse settings suitable for single-host and multi-origin fetching.
func NewSafeTransport(p Policy) *http.Transport {
	return newSafeTransportFunc(func() Policy { return p })
}

// NewDefaultSafeTransport constructs an *http.Transport that enforces DefaultPolicy() dynamically
// at dial time (fail-closed public internet by default; loopback permitted only when
// TIDED_ALLOW_LOOPBACK=1 is set explicitly).
func NewDefaultSafeTransport() *http.Transport {
	return newSafeTransportFunc(DefaultPolicy)
}

func newSafeTransportFunc(policyFn func() Policy) *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = SafeDialContextFunc(&net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}, policyFn)
	tr.ForceAttemptHTTP2 = true
	tr.MaxIdleConns = 256
	tr.MaxIdleConnsPerHost = 32
	tr.IdleConnTimeout = 90 * time.Second
	if pool := loadExtraRootCAs(); pool != nil {
		if tr.TLSClientConfig == nil {
			tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		tr.TLSClientConfig.RootCAs = pool
	}
	return tr
}

// loadExtraRootCAs appends corporate/custom root CA PEM bundles from $SSL_CERT_FILE and
// $SSL_CERT_DIR onto the OS system cert pool so custom CAs work uniformly across macOS
// (where Security.framework otherwise ignores $SSL_CERT_FILE), Linux, and Windows.
func loadExtraRootCAs() *x509.CertPool {
	certFile := strings.TrimSpace(os.Getenv("SSL_CERT_FILE"))
	certDir := strings.TrimSpace(os.Getenv("SSL_CERT_DIR"))
	if certFile == "" && certDir == "" {
		return nil
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	added := false
	if certFile != "" {
		if pemBytes, rerr := os.ReadFile(certFile); rerr == nil && pool.AppendCertsFromPEM(pemBytes) {
			added = true
		}
	}
	if certDir != "" {
		if entries, derr := os.ReadDir(certDir); derr == nil {
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				name := strings.ToLower(e.Name())
				if !strings.HasSuffix(name, ".pem") && !strings.HasSuffix(name, ".crt") && !strings.HasSuffix(name, ".cer") {
					continue
				}
				if pemBytes, rerr := os.ReadFile(filepath.Join(certDir, e.Name())); rerr == nil && pool.AppendCertsFromPEM(pemBytes) {
					added = true
				}
			}
		}
	}
	if !added {
		return nil
	}
	return pool
}
