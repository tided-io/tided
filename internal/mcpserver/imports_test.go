package mcpserver

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The default MCP server has no path to the network (DR-008 Layer 3, DR-012 item 1). These
// assertions hold that at the import graph: what this package imports from the module, what those
// packages reach, and that none of them can open a socket or start a process.

// serverDirectImports are the packages of this module internal/mcpserver may import.
var serverDirectImports = []string{
	"internal/budget",
	"internal/envelope",
	"internal/store",
}

// serverReachable are the packages of this module reachable from internal/mcpserver, itself
// excluded. Adding one is a decision: it must import none of dialingImports.
var serverReachable = []string{
	"internal/budget",
	"internal/envelope",
	"internal/freshness",
	"internal/newsconf",
	"internal/pagecomp",
	"internal/robots",
	"internal/store",
	"internal/weburl",
}

// dialingImports are the standard packages that open a socket or start a process.
var dialingImports = []string{"net", "net/http", "os/exec"}

// moduleRoot walks up from the package directory to the directory holding go.mod and returns it
// with the module path.
func moduleRoot(t *testing.T) (dir, modPath string) {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		b, rerr := os.ReadFile(filepath.Join(dir, "go.mod"))
		if rerr == nil {
			for _, line := range strings.Split(string(b), "\n") {
				if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
					return dir, strings.TrimSpace(rest)
				}
			}
			t.Fatalf("%s/go.mod has no module line", dir)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the package directory")
		}
		dir = parent
	}
}

// packageImports returns the import paths of every non-test Go file in dir, whatever its build
// constraints, so a file for another platform cannot add an import unseen.
func packageImports(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	files := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		files++
		f, perr := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, name), nil, parser.ImportsOnly)
		if perr != nil {
			t.Fatalf("parse %s: %v", name, perr)
		}
		for _, imp := range f.Imports {
			p, uerr := strconv.Unquote(imp.Path.Value)
			if uerr != nil {
				t.Fatalf("%s: import %s: %v", name, imp.Path.Value, uerr)
			}
			seen[p] = true
		}
	}
	if files == 0 {
		t.Fatalf("%s holds no Go files", dir)
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func TestServerPackageImportsOnlyStoreSidePackages(t *testing.T) {
	root, mod := moduleRoot(t)
	var got []string
	for _, imp := range packageImports(t, filepath.Join(root, "internal", "mcpserver")) {
		if rel, ok := strings.CutPrefix(imp, mod+"/"); ok {
			got = append(got, rel)
		}
	}
	if strings.Join(got, " ") != strings.Join(serverDirectImports, " ") {
		t.Fatalf("internal/mcpserver imports %v from this module, want exactly %v (DR-012 item 1)", got, serverDirectImports)
	}
}

func TestServerPackageReachesNoDialingPackage(t *testing.T) {
	root, mod := moduleRoot(t)
	dialing := map[string]bool{}
	for _, p := range dialingImports {
		dialing[p] = true
	}
	reached := map[string]bool{}
	queue := []string{"internal/mcpserver"}
	for len(queue) > 0 {
		pkg := queue[0]
		queue = queue[1:]
		for _, imp := range packageImports(t, filepath.Join(root, filepath.FromSlash(pkg))) {
			if dialing[imp] {
				t.Errorf("%s imports %q: a package the default MCP server links can open a socket or start a process", pkg, imp)
			}
			rel, ok := strings.CutPrefix(imp, mod+"/")
			if !ok || reached[rel] {
				continue
			}
			reached[rel] = true
			queue = append(queue, rel)
		}
	}
	got := make([]string, 0, len(reached))
	for p := range reached {
		got = append(got, p)
	}
	sort.Strings(got)
	if strings.Join(got, " ") != strings.Join(serverReachable, " ") {
		t.Fatalf("internal/mcpserver reaches %v in this module, want exactly %v (DR-012 item 1)", got, serverReachable)
	}
}
