package netguard

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os/exec"
	"runtime"
	"testing"
	"time"
)

func TestValidateAddrAndHost(t *testing.T) {
	strict := Policy{}
	blockedHosts := []string{
		"127.0.0.1",
		"127.255.255.254",
		"::1",
		"::ffff:127.0.0.1",
		"localhost",
		"foo.localhost",
		"169.254.169.254",
		"169.254.170.2",
		"::ffff:169.254.169.254",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.1",
		"0.0.0.0",
		"0.1.2.3",
		"100.64.0.1",
		"100.100.100.200",
		"2130706433",   // 127.0.0.1 decimal
		"0x7f000001",   // 127.0.0.1 hex
		"0177.0.0.1",   // 127.0.0.1 octal
		"127.1",        // 127.0.0.1 short
		"0x7f.0x.0x.1", // 127.0.0.1: a bare 0x is zero
		"0x.0x.0x.0x",  // 0.0.0.0
		"0xa9fea9fe",   // 169.254.169.254 hex
		"2852039166",   // 169.254.169.254 decimal
		"fe80::1",
		"fc00::1",
		"fd12:3456::1",
		"ff02::1",
		"metadata.google.internal",
		"metadata",
		"service.internal",
	}
	for _, h := range blockedHosts {
		if err := ValidateHost(h, strict); err == nil {
			t.Errorf("strict policy should block %q, got nil", h)
		}
	}

	publicHosts := []string{
		"1.1.1.1",
		"8.8.8.8",
		"93.184.216.34",
		"2606:2800:220:1:248:1893:25c8:1946",
		"example.com",
	}
	for _, h := range publicHosts {
		if err := ValidateHost(h, strict); err != nil {
			t.Errorf("strict policy should allow %q, got %v", h, err)
		}
	}

	loopbackOnly := Policy{AllowLoopback: true}
	for _, okHost := range []string{"127.0.0.1", "::1", "localhost", "2130706433", "127.1"} {
		if err := ValidateHost(okHost, loopbackOnly); err != nil {
			t.Errorf("AllowLoopback policy should allow %q, got %v", okHost, err)
		}
	}
	for _, stillBlocked := range []string{"169.254.169.254", "169.254.170.2", "10.0.0.1", "192.168.1.1", "0.1.2.3", "100.100.100.200", "metadata.google.internal", "2852039166"} {
		if err := ValidateHost(stillBlocked, loopbackOnly); err == nil {
			t.Errorf("AllowLoopback policy MUST STILL block %q, got nil", stillBlocked)
		}
	}

	if ip, ok := ParseAltIPv4("2130706433"); !ok || ip != netip.MustParseAddr("127.0.0.1") {
		t.Fatalf("ParseAltIPv4(2130706433) = (%v, %v), want 127.0.0.1", ip, ok)
	}
	if ip, ok := ParseAltIPv4("0xa9fea9fe"); !ok || ip != netip.MustParseAddr("169.254.169.254") {
		t.Fatalf("ParseAltIPv4(0xa9fea9fe) = (%v, %v), want 169.254.169.254", ip, ok)
	}
}

func TestSafeTransportBlocksLoopbackByDefault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("secret"))
	}))
	defer srv.Close()

	strictClient := &http.Client{Transport: NewSafeTransport(Policy{})}
	if _, err := strictClient.Get(srv.URL); err == nil {
		t.Fatalf("expected strict SafeTransport to block %s", srv.URL)
	}

	loopbackClient := &http.Client{Transport: NewSafeTransport(Policy{AllowLoopback: true})}
	resp, err := loopbackClient.Get(srv.URL)
	if err != nil {
		t.Fatalf("expected AllowLoopback SafeTransport to reach %s: %v", srv.URL, err)
	}
	resp.Body.Close()
}

func TestConfigureSubprocessKillsProcessGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix process group test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	// Spawn a shell that forks a sleeping grandchild holding stdout open.
	cmd := exec.CommandContext(ctx, "sh", "-c", "sleep 30 & wait")
	ConfigureSubprocess(cmd)
	start := time.Now()
	_ = cmd.Run()
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("ConfigureSubprocess took %v (likely leaked grandchild holding pipes open)", elapsed)
	}
}
