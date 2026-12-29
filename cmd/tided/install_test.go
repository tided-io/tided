package main

import (
	"bytes"
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestRenderLaunchdPlistAndSystemdUnit(t *testing.T) {
	spec := serviceSpec{
		BinPath:     "/usr/local/bin/tided",
		StoreRoot:   "/tmp/tided-store",
		Tick:        15 * time.Second,
		Concurrency: 32,
		Shard:       "1/4",
		Quiet:       true,
	}

	plist := renderLaunchdPlist(spec)
	var parsed any
	if err := xml.Unmarshal([]byte(plist), &parsed); err != nil {
		t.Fatalf("launchd plist is not valid XML: %v\n%s", err, plist)
	}
	for _, want := range []string{launchdLabel, "/usr/local/bin/tided", "-tick", "15s", "-concurrency", "32", "-shard", "1/4", "-quiet", "TIDED_HOME"} {
		if !strings.Contains(plist, want) {
			t.Fatalf("plist missing %q:\n%s", want, plist)
		}
	}

	if !strings.Contains(plist, "<key>MaterializeDatalessFiles</key>\n  <true/>") {
		t.Fatalf("the service does not ask macOS to bring a cloud folder's files back:\n%s", plist)
	}

	unit := renderSystemdUnit(spec)
	for _, want := range []string{"ExecStart=/usr/local/bin/tided daemon -tick 15s -concurrency 32 -shard 1/4 -quiet", "TIDED_HOME=", "Restart=on-failure"} {
		if !strings.Contains(unit, want) {
			t.Fatalf("systemd unit missing %q:\n%s", want, unit)
		}
	}
}

func TestInstallAndUninstallDryRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("launchd/systemd per-user service is Unix-only")
	}
	t.Setenv("TIDED_HOME", t.TempDir())
	var ibuf bytes.Buffer
	if err := installCommand([]string{"-tick", "5s", "-concurrency", "8", "-shard", "2/4", "-dry-run"}, &ibuf); err != nil {
		t.Fatalf("install -dry-run: %v", err)
	}
	if !strings.Contains(ibuf.String(), "dry-run:") || !strings.Contains(ibuf.String(), "2/4") {
		t.Fatalf("unexpected install dry-run output:\n%s", ibuf.String())
	}

	var ubuf bytes.Buffer
	if err := uninstallCommand([]string{"-dry-run"}, &ubuf); err != nil {
		t.Fatalf("uninstall -dry-run: %v", err)
	}
	if !strings.Contains(ubuf.String(), "preserve store") {
		t.Fatalf("expected preserve store note without --purge, got:\n%s", ubuf.String())
	}

	var pbuf bytes.Buffer
	if err := uninstallCommand([]string{"-purge", "-dry-run"}, &pbuf); err != nil {
		t.Fatalf("uninstall -purge -dry-run: %v", err)
	}
	if !strings.Contains(pbuf.String(), "purge store") {
		t.Fatalf("expected purge store note with --purge, got:\n%s", pbuf.String())
	}
}

func TestInstallScriptDryRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell install.sh test")
	}
	script := filepath.Join("..", "..", "install.sh")
	if _, err := os.Stat(script); err != nil {
		t.Fatalf("install.sh missing: %v", err)
	}
	cmd := exec.Command("sh", script, "--dry-run", "--version", "v0.1.0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("install.sh --dry-run failed: %v\n%s", err, out)
	}
	s := string(out)
	for _, want := range []string{"tided v0.1.0", "SHA256SUMS", "dry-run"} {
		if !strings.Contains(s, want) {
			t.Fatalf("install.sh --dry-run output missing %q:\n%s", want, s)
		}
	}
}
