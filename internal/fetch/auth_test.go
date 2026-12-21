package fetch

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHeadersEnvValidationAndResolution(t *testing.T) {
	if err := ValidateHeadersEnv(map[string]string{"Authorization": "MY_API_AUTH"}); err != nil {
		t.Fatalf("valid headers_env rejected: %v", err)
	}
	for _, bad := range []map[string]string{
		{"Authorization": "Bearer literal-secret"}, // literal secret rejected
		{"Host": "MY_HOST"},                        // forbidden header
		{"User-Agent": "MY_UA"},                    // forbidden header
		{"If-None-Match": "MY_ETAG"},               // forbidden header
		{"X-Api-Key": "MY_A", "x-api-key": "MY_B"}, // case-insensitive duplicate
	} {
		if err := ValidateHeadersEnv(bad); err == nil {
			t.Fatalf("expected error for invalid headers_env %+v", bad)
		}
	}

	// Unset env var fails closed.
	if _, err := ResolveHeadersEnv(map[string]string{"Authorization": "TIDED_TEST_UNSET_SECRET_999"}); err == nil || !strings.Contains(err.Error(), "is not set") {
		t.Fatalf("expected fail-closed missing env error, got %v", err)
	}

	// CR/LF header injection rejected fail-closed.
	t.Setenv("TIDED_TEST_BAD_SECRET", "Bearer ok\r\nX-Injected: yes")
	if _, err := ResolveHeadersEnv(map[string]string{"Authorization": "TIDED_TEST_BAD_SECRET"}); err == nil {
		t.Fatalf("expected CR/LF rejection in env var")
	}

	// Valid env var resolves canonically.
	t.Setenv("TIDED_TEST_GOOD_SECRET", "Bearer tok-42")
	got, err := ResolveHeadersEnv(map[string]string{"x-api-key": "TIDED_TEST_GOOD_SECRET"})
	if err != nil || got["X-Api-Key"] != "Bearer tok-42" {
		t.Fatalf("ResolveHeadersEnv = (%+v, %v), want X-Api-Key=Bearer tok-42", got, err)
	}
}

func TestHeadersEnvSentInitialOriginStrippedOnCrossOriginAndBounce(t *testing.T) {
	if os.Getenv("TIDED_CI_SKIP_LOOPBACK") == "1" {
		t.Skip("requires loopback HTTP")
	}
	t.Setenv("TIDED_ALLOW_LOOPBACK", "1")
	const secret = "Bearer super-secret-r38-token"

	var robotsSawAuth atomic.Bool
	var targetBSawAuth atomic.Bool
	var bounceASawAuth atomic.Bool
	var initialASawAuth atomic.Bool

	var srvA, srvB *httptest.Server
	srvB = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			if r.Header.Get("Authorization") != "" {
				robotsSawAuth.Store(true)
			}
			_, _ = w.Write([]byte("User-agent: *\nAllow: /\n"))
			return
		}
		if r.Header.Get("Authorization") != "" {
			targetBSawAuth.Store(true)
		}
		if r.URL.Path == "/bounce" {
			http.Redirect(w, r, srvA.URL+"/after-bounce", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("origin B ok"))
	}))
	defer srvB.Close()

	srvA = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			if r.Header.Get("Authorization") != "" {
				robotsSawAuth.Store(true)
			}
			_, _ = w.Write([]byte("User-agent: *\nAllow: /\n"))
			return
		}
		switch r.URL.Path {
		case "/ok":
			if r.Header.Get("Authorization") == secret {
				initialASawAuth.Store(true)
			}
			_, _ = w.Write([]byte("protected ok"))
		case "/redir-b":
			http.Redirect(w, r, srvB.URL+"/landing", http.StatusFound)
		case "/bounce-start":
			http.Redirect(w, r, srvB.URL+"/bounce", http.StatusFound)
		case "/after-bounce":
			if r.Header.Get("Authorization") != "" {
				bounceASawAuth.Store(true)
			}
			_, _ = w.Write([]byte("after bounce"))
		}
	}))
	defer srvA.Close()

	c := NewClient()
	c.MinInterval = 0
	ctx := withRequestHeaders(context.Background(), map[string]string{"Authorization": secret})

	res, err := c.FetchConditionalWithOptions(ctx, srvA.URL+"/ok", MaxBytes, "", "", true)
	if err != nil {
		t.Fatalf("protected initial fetch: %v", err)
	}
	if !initialASawAuth.Load() {
		t.Fatalf("expected Authorization header on initial origin")
	}
	// Ensure redirect trace NEVER leaks the secret.
	if res.RedirectTrace != nil {
		if b, _ := res.RedirectTrace.MarshalCanonical(); strings.Contains(string(b), secret) {
			t.Fatalf("secret leaked into redirect trace")
		}
	}

	if _, err := c.FetchConditional(ctx, srvA.URL+"/redir-b", MaxBytes, "", ""); err != nil {
		t.Fatalf("cross-origin redirect fetch: %v", err)
	}
	if targetBSawAuth.Load() {
		t.Fatalf("Authorization header leaked to cross-origin redirect target B")
	}

	if _, err := c.FetchConditional(ctx, srvA.URL+"/bounce-start", MaxBytes, "", ""); err != nil {
		t.Fatalf("bounce fetch: %v", err)
	}
	if bounceASawAuth.Load() {
		t.Fatalf("Authorization header re-attached after A -> B -> A bounce")
	}
	if robotsSawAuth.Load() {
		t.Fatalf("Authorization header leaked onto /robots.txt fetch")
	}

	// Cleartext non-loopback HTTP target must refuse to transmit credentials fail-closed.
	plainU, _ := url.Parse("http://api.example.com/v1")
	if err := allowAuthTransport(plainU, true); err == nil {
		t.Fatalf("expected refusal for cleartext non-loopback HTTP with headers_env")
	}
}

func TestCorporateRootTLSCAFixtureWithWorkerSubprocess(t *testing.T) {
	if os.Getenv("TIDED_CI_SKIP_LOOPBACK") == "1" {
		t.Skip("requires loopback TCP")
	}
	t.Setenv("TIDED_ALLOW_LOOPBACK", "1")

	// Generate an ephemeral self-signed corporate root CA + 127.0.0.1 leaf certificate.
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "TIDED Test Corporate Root CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	tlsCert := tls.Certificate{
		Certificate: [][]byte{leafDER, caDER},
		PrivateKey:  leafKey,
	}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			_, _ = w.Write([]byte("User-agent: *\nAllow: /\n"))
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><body><h1>Corporate TLS OK</h1></body></html>"))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCert}}
	srv.StartTLS()
	defer srv.Close()

	// 1. Without SSL_CERT_FILE trusting the corporate root CA, fetch MUST fail closed.
	t.Setenv("SSL_CERT_FILE", "")
	if resp := ExecuteWorker(context.Background(), WorkerRequest{Source: srv.URL + "/doc", Shape: "page"}); resp.Error == "" {
		t.Fatalf("expected TLS verification failure without corporate root CA, got success")
	}

	// 2. With SSL_CERT_FILE pointing to the corporate root CA PEM, fetch succeeds cleanly.
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caFile := filepath.Join(t.TempDir(), "corp-root-ca.pem")
	if err := os.WriteFile(caFile, caPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", caFile)
	// Also verify sanitizedWorkerEnv forwards SSL_CERT_FILE into isolated child workers!
	envHasCA := false
	for _, kv := range sanitizedWorkerEnv(t.TempDir()) {
		if kv == "SSL_CERT_FILE="+caFile {
			envHasCA = true
		}
	}
	if !envHasCA {
		t.Fatalf("sanitizedWorkerEnv did not forward SSL_CERT_FILE")
	}
	resp := ExecuteWorker(context.Background(), WorkerRequest{Source: srv.URL + "/doc", Shape: "page"})
	if resp.Error != "" {
		t.Fatalf("corporate TLS fetch with SSL_CERT_FILE failed: %s", resp.Error)
	}
	if len(resp.Files) == 0 || !strings.Contains(string(resp.Files[0].Content), "Corporate TLS OK") {
		t.Fatalf("unexpected corporate TLS content: %+v", resp.Files)
	}
}
