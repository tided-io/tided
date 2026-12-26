package mcpserver

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tided-io/tided/internal/envelope"
	"github.com/tided-io/tided/internal/store"
)

// The opt-in fetch tool (DR-012 item 2, docs/design/agent-attach.md §3.3). This package declares
// the tool and frames its answer. What a call does is a function the command package hands over
// when the operator starts `tided mcp -fetch`; without that function the tool is not registered
// and nothing in this package can reach the network.

// Fetcher performs one tided_fetch call and reports the result.
type Fetcher func(ctx context.Context, req FetchRequest) FetchAnswer

// FetchRequest is one tided_fetch call as the server passes it on.
type FetchRequest struct {
	URL     string // as the caller wrote it
	Harness string // the MCP client's declared name: the identity budgets are counted under
	Project string // the project the server serves: its budget bounds the fetch and the read
	Resume  bool   // the call continues an earlier answer (start > 0)
}

// FetchHop is one step the keeper took for a call.
type FetchHop struct {
	Step    string `json:"step"`
	Driver  string `json:"driver,omitempty"`
	Outcome string `json:"outcome,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Status  int    `json:"status,omitempty"`
	Action  string `json:"action,omitempty"`
}

// FetchFacts are the keeper's own statements about a call: tokens from its closed vocabularies,
// numbers, and text it built from the caller's URL. Nothing in it is written by a page or a server.
type FetchFacts struct {
	Outcome       string     `json:"outcome,omitempty"`
	Status        int        `json:"status,omitempty"`
	Reason        string     `json:"reason,omitempty"`
	RetryAfterS   int        `json:"retry_after_s,omitempty"`
	Next          string     `json:"next"`
	NextCommand   string     `json:"next_command,omitempty"`
	Refused       string     `json:"refused,omitempty"`
	Driver        string     `json:"driver,omitempty"`
	Cached        bool       `json:"cached"`
	Redirected    bool       `json:"redirected,omitempty"`
	RequestedURL  string     `json:"requested_url,omitempty"`
	FetchesToday  int        `json:"fetches_today"`
	FetchesPerDay int        `json:"fetches_per_day"`
	Hops          []FetchHop `json:"hops,omitempty"`
	Stored        string     `json:"stored,omitempty"`
	// More and NextStart are set by the server from the slice it returns: more text follows the
	// slice, and the offset to pass as start to read it.
	More                 bool   `json:"more"`
	NextStart            int    `json:"next_start,omitempty"`
	LocationsDelimiterID string `json:"locations_delimiter_id,omitempty"`
}

// FetchAnswer is what a Fetcher reports for one call.
type FetchAnswer struct {
	Facts FetchFacts
	// Project and Module name the stored copy to read back, when there is one.
	Project string
	Module  string
	// Locations are strings the page or its server wrote: the final URL after a redirect, the
	// feeds and sitemaps a probe found. They are returned inside a fence of their own.
	Locations []string
}

type fetchIn struct {
	URL      string `json:"url" jsonschema:"absolute http or https URL of the page, at most 2048 bytes"`
	Start    int    `json:"start,omitempty" jsonschema:"byte offset to continue from: the next_start of the previous answer; default 0"`
	MaxBytes int    `json:"max_bytes,omitempty" jsonschema:"most bytes of text to return in this call; the project's read ceilings bound it"`
}

const (
	maxLocations     = 8
	maxLocationBytes = 2048
)

// nextStop is the next step of an answer this server refuses: the caller reports it and uses
// another source.
const nextStop = "stop"

func addFetchTool(s *mcp.Server, project string, fetch Fetcher, note string) {
	desc := descFetch
	if note = strings.TrimSpace(note); note != "" {
		desc += " " + note
	}
	mcp.AddTool(s, &mcp.Tool{Name: "tided_fetch", Description: desc},
		func(ctx context.Context, req *mcp.CallToolRequest, in fetchIn) (*mcp.CallToolResult, any, error) {
			harness := clientName(req.Session)
			ans := fetch(ctx, FetchRequest{URL: in.URL, Harness: harness, Project: project, Resume: in.Start > 0})
			return fetchResult(ans, project, in.Start, in.MaxBytes, harness), nil, nil
		})
}

// fetchResult frames a fetch answer under DR-008 Layer 1, whatever the server's default framing:
// Block 1 is keeper metadata, Block 2 the stored page text inside a nonce fence, Block 3 the
// locations the page or its server reported inside a fence of their own. The stored page is read
// under the ceilings of the project the server serves, as tided_read reads that project's own
// sources; a read those ceilings refuse is a refused answer with next = stop.
func fetchResult(ans FetchAnswer, project string, start, maxBytes int, harness string) *mcp.CallToolResult {
	facts := ans.Facts
	locFenced := ""
	if lines := cleanLocations(ans.Locations); len(lines) > 0 {
		locMeta, fenced := envelope.FrameUntrustedText(nil, strings.Join(lines, "\n"))
		var meta struct {
			DelimiterID string `json:"delimiter_id"`
		}
		_ = json.Unmarshal([]byte(locMeta), &meta)
		facts.LocationsDelimiterID, locFenced = meta.DelimiterID, fenced
	}

	metaJSON, fencedBody := "", ""
	if ans.Module != "" {
		m, err := store.Get(ans.Project, ans.Module)
		var content []byte
		var mime string
		if err == nil {
			content, mime, err = store.Latest(m.Project, m.Name)
		}
		if err != nil {
			// The copy was stored and is gone again (another server's retention, a manual removal).
			// The typed result still stands; the caller fetches again to read it.
			facts.Stored = "unreadable"
		} else {
			env := envelope.ReadUnder(envelope.Ceilings(project), uriOf(m), m, content, mime, start, maxBytes, harness, false)
			if end := sliceEnd(content, start, len(env.Content)); len(env.Content) > 0 && end < len(content) {
				facts.More, facts.NextStart = true, end
			}
			if env.Refused != "" {
				facts.Refused, facts.Next = env.Refused, nextStop
			}
			metaJSON, fencedBody, _ = envelope.FrameDelimited(env)
		}
	}
	block1 := withFetchFacts(metaJSON, facts)
	out := []mcp.Content{&mcp.TextContent{Text: block1}}
	if fencedBody != "" {
		out = append(out, &mcp.TextContent{Text: fencedBody})
	}
	if locFenced != "" {
		out = append(out, &mcp.TextContent{Text: locFenced})
	}
	return &mcp.CallToolResult{Content: out}
}

// withFetchFacts puts the fetch object first in the envelope's metadata, keeping the envelope's
// own field order after it. Without an envelope the metadata is the fetch object with the schema
// and framing.
func withFetchFacts(envelopeJSON string, facts FetchFacts) string {
	fb, _ := json.MarshalIndent(facts, " ", " ")
	rest := strings.TrimSpace(envelopeJSON)
	if strings.HasPrefix(rest, "{") && strings.HasSuffix(rest, "}") {
		if inner := strings.TrimSpace(rest[1 : len(rest)-1]); inner != "" {
			return "{\n \"fetch\": " + string(fb) + ",\n " + inner + "\n}"
		}
	}
	schema, _ := json.Marshal(envelope.SchemaVersion)
	framing, _ := json.Marshal(envelope.FramingDelimited)
	return "{\n \"fetch\": " + string(fb) + ",\n \"schema\": " + string(schema) + ",\n \"framing\": " + string(framing) + "\n}"
}

// sliceEnd is the offset just past a slice of sliceLen bytes that a read cut from content at
// start. A read moves a start that falls inside a character forward to the next one, and so does
// this.
func sliceEnd(content []byte, start, sliceLen int) int {
	if start < 0 {
		start = 0
	}
	if start > len(content) {
		start = len(content)
	}
	for start > 0 && start < len(content) && content[start]&0xC0 == 0x80 {
		start++
	}
	return start + sliceLen
}

// cleanLocations keeps at most maxLocations single-line strings of bounded length.
func cleanLocations(in []string) []string {
	var out []string
	for _, raw := range in {
		line := strings.TrimSpace(strings.Map(func(r rune) rune {
			if r < 0x20 || r == 0x7f {
				return ' '
			}
			return r
		}, raw))
		if line == "" {
			continue
		}
		if len(line) > maxLocationBytes {
			cut := maxLocationBytes
			for cut > 0 && line[cut]&0xC0 == 0x80 {
				cut--
			}
			line = line[:cut]
		}
		out = append(out, line)
		if len(out) == maxLocations {
			break
		}
	}
	return out
}
