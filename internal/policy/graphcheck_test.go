package policy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	policygate "github.com/tided-io/tided/examples/policy-gate"
)

func shippedGraphFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fetch-escalation.graphula.json")
	if err := os.WriteFile(p, policygate.FetchEscalationGraph, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadGraphSpecWantsASmallRegularFile(t *testing.T) {
	dir := t.TempDir()
	if _, err := LoadGraphSpec(filepath.Join(dir, "absent.json")); err == nil {
		t.Error("a path with no file was accepted")
	}
	if _, err := LoadGraphSpec(dir); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Errorf("a directory: err = %v, want a regular-file refusal", err)
	}
	big := filepath.Join(dir, "big.json")
	header := `{"schema":"graphula/v1","id":"big","pad":"`
	body := header + strings.Repeat("x", MaxGraphBytes) + `"}`
	if err := os.WriteFile(big, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadGraphSpec(big); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("a graph over the cap: err = %v, want a size refusal", err)
	}
	if spec, err := LoadGraphSpec(shippedGraphFile(t)); err != nil || spec.ID == "" {
		t.Errorf("the shipped graph: spec=%+v err=%v", spec, err)
	}
}
