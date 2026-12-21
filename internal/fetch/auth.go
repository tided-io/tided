package fetch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
)

var (
	headerNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)
	envVarNameRE = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)
)

var forbiddenAuthHeaders = map[string]bool{
	"host":                true,
	"user-agent":          true,
	"content-length":      true,
	"transfer-encoding":   true,
	"connection":          true,
	"keep-alive":          true,
	"proxy-authorization": true,
	"if-none-match":       true,
	"if-modified-since":   true,
	"te":                  true,
	"upgrade":             true,
}

// ValidateHeadersEnv checks a module's headers_env map (HTTP header name -> environment variable name).
// Literal secret values are rejected because every value must be a valid uppercase env var identifier
// and forbidden protocol/hop-by-hop headers are rejected fail-closed (R-38).
func ValidateHeadersEnv(m map[string]string) error {
	if len(m) > 16 {
		return fmt.Errorf("headers_env has %d entries (max 16)", len(m))
	}
	seenLower := map[string]string{}
	for rawName, rawEnv := range m {
		name := strings.TrimSpace(rawName)
		envName := strings.TrimSpace(rawEnv)
		if !headerNameRE.MatchString(name) {
			return fmt.Errorf("headers_env header %q: want RFC 7230 token [A-Za-z0-9-] (1-64 chars)", rawName)
		}
		lower := strings.ToLower(name)
		if forbiddenAuthHeaders[lower] {
			return fmt.Errorf("headers_env header %q is reserved and cannot be overridden", name)
		}
		if prev, dup := seenLower[lower]; dup {
			return fmt.Errorf("headers_env defines duplicate header %q and %q", prev, name)
		}
		seenLower[lower] = name
		if !envVarNameRE.MatchString(envName) {
			return fmt.Errorf("headers_env[%q] = %q: must be an environment variable name [A-Z_][A-Z0-9_]* (never a literal secret)", name, rawEnv)
		}
	}
	return nil
}

// ResolveHeadersEnv resolves a validated headers_env map from the current process environment at
// fetch time. Fails closed if any referenced variable is unset/empty or contains CR/LF/NUL (R-38).
func ResolveHeadersEnv(m map[string]string) (map[string]string, error) {
	if len(m) == 0 {
		return nil, nil
	}
	if err := ValidateHeadersEnv(m); err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]string, len(m))
	for _, k := range keys {
		name := strings.TrimSpace(k)
		envName := strings.TrimSpace(m[k])
		val, ok := os.LookupEnv(envName)
		if !ok || strings.TrimSpace(val) == "" {
			return nil, fmt.Errorf("errored: auth env var %q (for header %s) is not set", envName, name)
		}
		if strings.ContainsAny(val, "\r\n\x00") {
			return nil, fmt.Errorf("errored: auth env var %q contains forbidden control characters", envName)
		}
		out[http.CanonicalHeaderKey(name)] = val
	}
	return out, nil
}

// HeadersFingerprint returns a non-reversible SHA-256 digest of resolved headers for in-memory
// singleflight deduplication without ever placing plaintext secrets in cache keys or logs.
func HeadersFingerprint(h map[string]string) string {
	if len(h) == 0 {
		return ""
	}
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	sum := sha256.New()
	for _, k := range keys {
		_, _ = sum.Write([]byte(k))
		_, _ = sum.Write([]byte{0})
		_, _ = sum.Write([]byte(h[k]))
		_, _ = sum.Write([]byte{0})
	}
	return hex.EncodeToString(sum.Sum(nil))
}

type ctxHeadersKey struct{}

// withRequestHeaders binds per-request auth headers strictly to ctx so shared warm-pool Clients
// never store or leak credentials across concurrent requests (R-38).
func withRequestHeaders(ctx context.Context, headers map[string]string) context.Context {
	if len(headers) == 0 {
		return ctx
	}
	cp := make(map[string]string, len(headers))
	for k, v := range headers {
		cp[k] = v
	}
	return context.WithValue(ctx, ctxHeadersKey{}, cp)
}

func requestHeadersFromCtx(ctx context.Context) map[string]string {
	if v, ok := ctx.Value(ctxHeadersKey{}).(map[string]string); ok {
		return v
	}
	return nil
}

func validateResolvedHeaders(h map[string]string) error {
	if len(h) > 16 {
		return fmt.Errorf("request carries %d custom headers (max 16)", len(h))
	}
	for k, v := range h {
		name := strings.TrimSpace(k)
		if !headerNameRE.MatchString(name) {
			return fmt.Errorf("invalid header name %q", k)
		}
		if forbiddenAuthHeaders[strings.ToLower(name)] {
			return fmt.Errorf("header %q is reserved and cannot be overridden", name)
		}
		if strings.ContainsAny(v, "\r\n\x00") {
			return fmt.Errorf("header %q value contains forbidden control characters", name)
		}
	}
	return nil
}

func allowAuthTransport(u *url.URL, allowLoopback bool) error {
	if u.Scheme == "https" {
		return nil
	}
	if allowLoopback {
		host := strings.ToLower(u.Hostname())
		if host == "localhost" || host == "127.0.0.1" || host == "::1" || strings.HasPrefix(host, "127.") {
			return nil
		}
	}
	return fmt.Errorf("%s: refusing to send headers_env credentials over cleartext http (require https)", u.String())
}
