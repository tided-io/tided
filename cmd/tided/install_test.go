package main

import (
	"bytes"
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRenderLaunchdPlistAndSystemdUnit(t *testing.T) {
	spec := serviceSpec{
		BinPath:     "/usr/local/bin/tided",
		StoreRoot:   "/tmp/tided-store",
		Env:         []string{"TIDED_HOME=/tmp/tided-store", "PATH=/opt/a & b/bin:/100%/bin:/usr/bin"},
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
	for _, want := range []string{launchdLabel, "/usr/local/bin/tided", "-tick", "15s", "-concurrency", "32", "-shard", "1/4", "-quiet",
		"<key>TIDED_HOME</key>\n    <string>/tmp/tided-store</string>",
		"<key>PATH</key>\n    <string>/opt/a &amp; b/bin:/100%/bin:/usr/bin</string>"} {
		if !strings.Contains(plist, want) {
			t.Fatalf("plist missing %q:\n%s", want, plist)
		}
	}

	if !strings.Contains(plist, "<key>MaterializeDatalessFiles</key>\n  <true/>") {
		t.Fatalf("the service does not ask macOS to bring a cloud folder's files back:\n%s", plist)
	}

	unit := renderSystemdUnit(spec)
	for _, want := range []string{"ExecStart=/usr/local/bin/tided daemon -tick 15s -concurrency 32 -shard 1/4 -quiet", "Restart=on-failure",
		`Environment="TIDED_HOME=/tmp/tided-store"`, `Environment="PATH=/opt/a & b/bin:/100%%/bin:/usr/bin"`} {
		if !strings.Contains(unit, want) {
			t.Fatalf("systemd unit missing %q:\n%s", want, unit)
		}
	}
}

// A kept source can name a browser driver or a document reader that is a program of its own. The
// service looks for it where the shell did that registered the service.
func TestServiceEnvNamesWhereProgramsAre(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("launchd/systemd per-user service is Unix-only")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	for _, name := range []string{"pdf", "playwright", "chromium"} {
		if err := os.WriteFile(name, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	got := serviceEnv("/store", []string{
		"TIDED_READER_PDF=" + dir + "/pdf",
		"TIDED_DRIVER_PLAYWRIGHT=./playwright",
		"TIDED_DRIVER_GONE=/opt/drivers/gone",
		"TIDED_DRIVER_KEY=secret",
		"TIDED_READER_DOCX=none",
		"TIDED_BROWSER=./chromium",
		"PATH=/opt/bin:/usr/bin",
		"NODE_PATH=/opt/node",
		"PLAYWRIGHT_BROWSERS_PATH=/opt/browsers",
		"TIDED_DRIVER_UNSET=",
		"TIDED_HOME=/another/store",
		"TIDED_ROBOTS_OPT_OUT=docs.example.org",
		"TIDED_ALLOW_LOOPBACK=1",
		"TIDED_WORKER_BIN=/tmp/worker",
		"BRAVE_API_KEY=secret",
		"HOME=/home/somebody",
	})
	want := []string{
		"TIDED_HOME=/store",
		"NODE_PATH=/opt/node",
		"PATH=/opt/bin:/usr/bin",
		"PLAYWRIGHT_BROWSERS_PATH=/opt/browsers",
		"TIDED_BROWSER=" + dir + "/chromium",
		"TIDED_DRIVER_PLAYWRIGHT=" + dir + "/playwright",
		"TIDED_READER_DOCX=none",
		"TIDED_READER_PDF=" + dir + "/pdf",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the service is started with\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	if got := serviceEnv("/store", []string{"TIDED_BROWSER=none"}); !slices.Contains(got, "TIDED_BROWSER=none") {
		t.Errorf("a service that is to use no browser is started with %q", got)
	}
}

// Another install replaces the variables it writes, and keeps every other one of the file.
func TestAnotherInstallKeepsWhatItDoesNotWrite(t *testing.T) {
	spec := serviceSpec{BinPath: "/opt/bin/tided", StoreRoot: "/store", Tick: time.Second, Env: []string{"TIDED_HOME=/store", "PATH=/new"}}
	path := filepath.Join(t.TempDir(), "service")
	for _, tc := range []struct {
		goos       string
		render     func(serviceSpec) string
		old        string
		want, gone []string
	}{
		{"linux", renderSystemdUnit, `[Service]
Environment=TIDED_HOME="/old"
Environment="PATH=/old"
Environment="TIDED_READER_PDF=/opt/pdf"
  Environment=TIDED_ROBOTS_OPT_OUT=docs.example.org
Environment="TIDED_HOME=/first" "SECOND=2" \
  THIRD=3
EnvironmentFile=-%h/keys
ExecStart=/old/tided daemon
`, []string{
			"Environment=\"TIDED_READER_PDF=/opt/pdf\"\nEnvironment=TIDED_ROBOTS_OPT_OUT=docs.example.org\n",
			"Environment=\"TIDED_HOME=/first\" \"SECOND=2\" \\\nTHIRD=3\nEnvironmentFile=-%h/keys\nEnvironment=\"TIDED_HOME=/store\"\nEnvironment=\"PATH=/new\"\nExecStart=",
		}, []string{"/old"}},
		{"darwin", renderLaunchdPlist, renderLaunchdPlist(serviceSpec{BinPath: "/old/tided", StoreRoot: "/old", Env: []string{
			"TIDED_HOME=/old", "PATH=/old", "TIDED_BROWSER=none", "TIDED_READER_PDF=/opt/pdf", "TIDED_ROBOTS_OPT_OUT=docs.example.org", "KEY=a & b <c>",
		}}), []string{
			"<key>PATH</key>\n    <string>/new</string>\n",
			"<key>KEY</key>\n    <string>a &amp; b &lt;c&gt;</string>\n    <key>TIDED_BROWSER</key>\n    <string>none</string>\n    <key>TIDED_READER_PDF</key>\n    <string>/opt/pdf</string>\n    <key>TIDED_ROBOTS_OPT_OUT</key>\n    <string>docs.example.org</string>\n  </dict>",
		}, []string{"/old"}},
	} {
		t.Run(tc.goos, func(t *testing.T) {
			if tc.goos == "darwin" && runtime.GOOS != "darwin" {
				t.Skip("plutil comes with macOS")
			}
			_ = os.Remove(path)
			if got := keptEnv(tc.goos, path, spec.Env); got != "" {
				t.Errorf("no file yet, and it kept %q", got)
			}
			if err := os.WriteFile(path, []byte(tc.old), 0o644); err != nil {
				t.Fatal(err)
			}
			for range 2 { // what is kept once is kept again
				spec.Kept = keptEnv(tc.goos, path, spec.Env)
				if err := os.WriteFile(path, []byte(tc.render(spec)), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range tc.want {
				if strings.Count(string(got), want) != 1 {
					t.Errorf("the new file lacks %q:\n%s", want, got)
				}
			}
			for _, gone := range tc.gone {
				if strings.Contains(string(got), gone) {
					t.Errorf("the new file still has %q:\n%s", gone, got)
				}
			}
		})
	}
}

func TestInstallAndUninstallDryRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("launchd/systemd per-user service is Unix-only")
	}
	t.Setenv("TIDED_HOME", t.TempDir())
	t.Setenv("PATH", "/folder/of/this/shell:"+os.Getenv("PATH"))
	var ibuf bytes.Buffer
	if err := installCommand([]string{"-tick", "5s", "-concurrency", "8", "-shard", "2/4", "-dry-run"}, &ibuf); err != nil {
		t.Fatalf("install -dry-run: %v", err)
	}
	if !strings.Contains(ibuf.String(), "dry-run:") || !strings.Contains(ibuf.String(), "2/4") || !strings.Contains(ibuf.String(), "/folder/of/this/shell:") {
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
