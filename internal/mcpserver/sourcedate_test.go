package mcpserver

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tided-io/tided/internal/store"
)

// An agent sees the date a source gives its content beside the time of the last check, and for an
// earlier capture the date of that capture.
func TestMCPShowsTheDateOfTheSource(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	for _, name := range []string{"fares", "undated"} {
		if err := store.Add(store.Module{Project: "p", Name: name, Source: "https://example.invalid/" + name, Schedule: "1h", Shape: "page"}); err != nil {
			t.Fatal(err)
		}
	}
	put := func(name, content string, meta store.PutMeta) {
		t.Helper()
		if _, err := store.PutFilesWithMeta("p", name, []store.File{{Path: store.Path, Content: []byte(content), MIMEType: "text/plain"}}, meta); err != nil {
			t.Fatal(err)
		}
	}
	may := time.Date(2026, 5, 4, 8, 0, 0, 0, time.UTC)
	put("fares", "Adult 190", store.PutMeta{SourceAsOf: may, SourceAsOfBasis: "last-modified"})
	put("fares", "Adult 200", store.PutMeta{SourceAsOf: may.AddDate(0, 1, 0), SourceAsOfBasis: "last-modified"})
	put("undated", "Adult 200", store.PutMeta{})

	sess, closeFn := connectInMemory(t, "p", "test-harness")
	defer closeFn()
	call := func(tool string, args map[string]any) []string {
		t.Helper()
		res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		return toolBlocks(t, res)
	}

	for _, line := range strings.Split(strings.TrimSpace(call("tided_list", map[string]any{})[0]), "\n") {
		want := "\tsource_as_of=2026-06-04T08:00:00Z\tstale="
		if strings.HasPrefix(line, "undated\t") {
			want = "\tsource_as_of=-\tstale="
		}
		if !strings.Contains(line, want) {
			t.Errorf("tided_list: %q, want %q in it", line, want)
		}
	}
	for _, tc := range []struct {
		tool string
		args map[string]any
		want string // "" for none
	}{
		{"tided_read", map[string]any{"module": "fares"}, `"source_as_of":"2026-06-04T08:00:00Z","source_as_of_basis":"last-modified"`},
		{"tided_read", map[string]any{"module": "fares", "version": 1}, `"source_as_of":"2026-05-04T08:00:00Z","source_as_of_basis":"last-modified"`},
		{"tided_read", map[string]any{"module": "undated"}, ""},
		{"tided_read", map[string]any{"module": "undated", "version": 1}, ""},
		{"tided_versions", map[string]any{"module": "fares", "limit": 1}, `"source_as_of":"2026-06-04T08:00:00Z","source_as_of_basis":"last-modified"`},
		{"tided_versions", map[string]any{"module": "undated"}, ""},
		{"tided_grep", map[string]any{"module": "fares", "pattern": "adult"}, `"source_as_of":"2026-06-04T08:00:00Z","source_as_of_basis":"last-modified"`},
		{"tided_grep", map[string]any{"module": "fares", "pattern": "adult", "framing": "none"}, "source_as_of=2026-06-04T08:00:00Z"},
		{"tided_grep", map[string]any{"module": "undated", "pattern": "adult"}, ""},
		{"tided_grep", map[string]any{"module": "undated", "pattern": "adult", "framing": "none"}, ""},
	} {
		got := strings.Join(strings.Fields(call(tc.tool, tc.args)[0]), "")
		if tc.want == "" && strings.Contains(got, "source_as_of") {
			t.Errorf("%s %v shows a date nobody gave: %s", tc.tool, tc.args, got)
		}
		if !strings.Contains(got, tc.want) {
			t.Errorf("%s %v: no %s in %s", tc.tool, tc.args, tc.want, got)
		}
	}
}
