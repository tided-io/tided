package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tided-io/tided/internal/store"
)

const (
	launchdLabel   = "io.tided.daemon"
	systemdService = "tided-daemon.service"
)

type serviceSpec struct {
	BinPath     string
	StoreRoot   string
	Env         []string // NAME=value, in the order it is written
	Tick        time.Duration
	Concurrency int
	Shard       string
	Quiet       bool
}

func (s serviceSpec) daemonArgs() []string {
	args := []string{s.BinPath, "daemon", "-tick", s.Tick.String(), "-concurrency", strconv.Itoa(normalizeConcurrency(s.Concurrency))}
	if strings.TrimSpace(s.Shard) != "" {
		args = append(args, "-shard", strings.TrimSpace(s.Shard))
	}
	if s.Quiet {
		args = append(args, "-quiet")
	}
	return args
}

// serviceEnv is what the service is started with: its store, and where this shell finds the programs
// a fetch can start. launchd and systemd give a service a PATH of system folders, and a browser
// driver, a document reader or the node a driver is written for is seldom in one of them. What changes
// the rules of a fetch, such as TIDED_ROBOTS_OPT_OUT, stays out: an operator writes it into the file.
func serviceEnv(storeRoot string, environ []string) []string {
	var found []string
	for _, entry := range environ {
		name, value, _ := strings.Cut(entry, "=")
		switch {
		case value == "":
		case name == "PATH", name == "NODE_PATH", name == "PLAYWRIGHT_BROWSERS_PATH", name == "TIDED_BROWSER",
			strings.HasPrefix(name, "TIDED_DRIVER_"), strings.HasPrefix(name, "TIDED_READER_"):
			found = append(found, entry)
		}
	}
	sort.Strings(found)
	return append([]string{"TIDED_HOME=" + storeRoot}, found...)
}

func xmlEscapeString(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

func renderLaunchdPlist(spec serviceSpec) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString(`<plist version="1.0">` + "\n<dict>\n")
	b.WriteString("  <key>Label</key>\n  <string>" + launchdLabel + "</string>\n")
	b.WriteString("  <key>ProgramArguments</key>\n  <array>\n")
	for _, a := range spec.daemonArgs() {
		b.WriteString("    <string>" + xmlEscapeString(a) + "</string>\n")
	}
	b.WriteString("  </array>\n")
	if len(spec.Env) > 0 {
		b.WriteString("  <key>EnvironmentVariables</key>\n  <dict>\n")
		for _, entry := range spec.Env {
			name, value, _ := strings.Cut(entry, "=")
			b.WriteString("    <key>" + xmlEscapeString(name) + "</key>\n    <string>" + xmlEscapeString(value) + "</string>\n")
		}
		b.WriteString("  </dict>\n")
	}
	logPath := filepath.Join(spec.StoreRoot, "daemon.log")
	b.WriteString("  <key>RunAtLoad</key>\n  <true/>\n")
	b.WriteString("  <key>KeepAlive</key>\n  <true/>\n")
	// A folder the daemon reads can be a cloud folder. macOS refuses a background program a file
	// whose content is only in the cloud ("resource deadlock avoided"), unless its service file
	// asks for the content to be brought back.
	b.WriteString("  <key>MaterializeDatalessFiles</key>\n  <true/>\n")
	b.WriteString("  <key>StandardOutPath</key>\n  <string>" + xmlEscapeString(logPath) + "</string>\n")
	b.WriteString("  <key>StandardErrorPath</key>\n  <string>" + xmlEscapeString(logPath) + "</string>\n")
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

func renderSystemdUnit(spec serviceSpec) string {
	var quoted []string
	for _, a := range spec.daemonArgs() {
		if strings.ContainsAny(a, " \t\"") {
			quoted = append(quoted, strconv.Quote(a))
		} else {
			quoted = append(quoted, a)
		}
	}
	var b strings.Builder
	b.WriteString("[Unit]\nDescription=TIDED local context keeper daemon\nAfter=network-online.target\n\n")
	b.WriteString("[Service]\nType=simple\n")
	for _, entry := range spec.Env {
		// systemd reads a percent sign as the start of a specifier, such as %h for the home directory.
		b.WriteString("Environment=" + strconv.Quote(strings.ReplaceAll(entry, "%", "%%")) + "\n")
	}
	b.WriteString("ExecStart=" + strings.Join(quoted, " ") + "\n")
	b.WriteString("Restart=on-failure\nRestartSec=5s\n\n")
	b.WriteString("[Install]\nWantedBy=default.target\n")
	return b.String()
}

func defaultServicePath(goos, home string) (string, error) {
	switch goos {
	case "darwin":
		return filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist"), nil
	case "linux":
		return filepath.Join(home, ".config", "systemd", "user", systemdService), nil
	default:
		return "", fmt.Errorf("per-user daemon service registration is not supported on %s", goos)
	}
}

func installCommand(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	tick := fs.Duration("tick", 10*time.Second, "daemon schedule check interval")
	conc := fs.Int("concurrency", envConcurrency(), "max concurrent fetches across distinct origins")
	shardSpec := fs.String("shard", envShard(), "optional origin-hash shard i/N")
	quiet := fs.Bool("quiet", true, "emit one summary line per daemon pass")
	dryRun := fs.Bool("dry-run", false, "print the exact unit/plist and commands without modifying the host")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if _, err := store.ParseShard(*shardSpec); err != nil {
		return err
	}
	bin, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable: %w", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home dir: %w", err)
	}
	unitPath, err := defaultServicePath(runtime.GOOS, home)
	if err != nil {
		return err
	}
	spec := serviceSpec{
		BinPath:     bin,
		StoreRoot:   store.Root(),
		Env:         serviceEnv(store.Root(), os.Environ()),
		Tick:        *tick,
		Concurrency: *conc,
		Shard:       *shardSpec,
		Quiet:       *quiet,
	}

	var content string
	var activateCmd []string
	switch runtime.GOOS {
	case "darwin":
		content = renderLaunchdPlist(spec)
		domain := fmt.Sprintf("gui/%d", os.Getuid())
		activateCmd = []string{"launchctl", "bootstrap", domain, unitPath}
	case "linux":
		content = renderSystemdUnit(spec)
		activateCmd = []string{"systemctl", "--user", "enable", "--now", systemdService}
	}

	if *dryRun {
		fmt.Fprintf(stdout, "# dry-run: would write %s\n%s\n# dry-run: would run: %s\n", unitPath, content, strings.Join(activateCmd, " "))
		return nil
	}

	if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(spec.StoreRoot, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(unitPath, []byte(content), 0o644); err != nil {
		return err
	}

	switch runtime.GOOS {
	case "darwin":
		domain := fmt.Sprintf("gui/%d", os.Getuid())
		_ = exec.Command("launchctl", "bootout", domain, unitPath).Run()
		if out, err := exec.Command("launchctl", "bootstrap", domain, unitPath).CombinedOutput(); err != nil {
			return fmt.Errorf("launchctl bootstrap: %v (%s)", err, strings.TrimSpace(string(out)))
		}
	case "linux":
		_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
		if out, err := exec.Command("systemctl", "--user", "enable", "--now", systemdService).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl enable: %v (%s)", err, strings.TrimSpace(string(out)))
		}
	}
	label := launchdLabel
	if runtime.GOOS == "linux" {
		label = systemdService
	}
	fmt.Fprintf(stdout, "installed %s -> %s (store %s)\n", label, unitPath, spec.StoreRoot)
	return nil
}

func uninstallCommand(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	purge := fs.Bool("purge", false, "also delete the entire local TIDED store ($TIDED_HOME)")
	dryRun := fs.Bool("dry-run", false, "print planned removal actions without modifying the host")
	if err := fs.Parse(args); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home dir: %w", err)
	}
	unitPath, err := defaultServicePath(runtime.GOOS, home)
	if err != nil {
		return err
	}
	storeRoot := store.Root()
	if *dryRun {
		fmt.Fprintf(stdout, "# dry-run: would stop service and remove %s\n", unitPath)
		if *purge {
			fmt.Fprintf(stdout, "# dry-run: would purge store %s\n", storeRoot)
		} else {
			fmt.Fprintf(stdout, "# dry-run: would preserve store %s (pass --purge to delete)\n", storeRoot)
		}
		return nil
	}

	switch runtime.GOOS {
	case "darwin":
		domain := fmt.Sprintf("gui/%d", os.Getuid())
		_ = exec.Command("launchctl", "bootout", domain, unitPath).Run()
	case "linux":
		_ = exec.Command("systemctl", "--user", "disable", "--now", systemdService).Run()
	}
	if err := os.Remove(unitPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if pid, ok := daemonPID(""); ok {
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Kill()
		}
		_ = os.Remove(pidFile(""))
	}
	if *purge {
		if err := os.RemoveAll(storeRoot); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "uninstalled service (%s) and purged store %s\n", unitPath, storeRoot)
		return nil
	}
	fmt.Fprintf(stdout, "uninstalled service (%s); store preserved at %s\n", unitPath, storeRoot)
	return nil
}
