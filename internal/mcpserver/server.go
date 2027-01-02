// Package mcpserver serves the store over MCP on stdio: one resource per module and six read
// tools. The tools exist so a harness that only speaks tools (most local-model loops) gets the same
// bounded read a resources-aware client gets. The package imports nothing that can open a socket
// (imports_test.go); a seventh tool, tided_fetch, exists only when the command package hands the
// server a Fetcher (DR-012).
package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tided-io/tided/internal/budget"
	"github.com/tided-io/tided/internal/envelope"
	"github.com/tided-io/tided/internal/store"
)

// clientName is the harness identity for the budget: the MCP client's declared name.
func clientName(s *mcp.ServerSession) string {
	if s != nil {
		if p := s.InitializeParams(); p != nil && p.ClientInfo != nil && p.ClientInfo.Name != "" {
			return p.ClientInfo.Name
		}
	}
	return "unknown"
}

const grepMaxLines = 40

func uriOf(m store.Module) string {
	return "tided://" + m.Project + "/" + m.Name + "/" + store.Path
}

func fmtStamp(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

type listIn struct{}

type readIn struct {
	Module   string `json:"module" jsonschema:"module name as listed by tided_list"`
	Path     string `json:"path,omitempty" jsonschema:"one stored path; news defaults to its index with article and evidence paths"`
	Version  int    `json:"version,omitempty" jsonschema:"optional retained version number (from tided_versions); omit or 0 for latest"`
	AsOf     string `json:"as_of,omitempty" jsonschema:"optional RFC3339 UTC timestamp to read the newest retained version captured at or before as_of"`
	Start    int    `json:"start,omitempty" jsonschema:"byte offset to start the slice at; default 0"`
	MaxBytes int    `json:"max_bytes,omitempty" jsonschema:"most bytes to return; default and ceiling 262144"`
	Framing  string `json:"framing,omitempty" jsonschema:"DR-008 framing mode: delimited (default two-block nonce fence) or none (legacy single JSON)"`
}

type versionsIn struct {
	Module string `json:"module" jsonschema:"module name as listed by tided_list"`
	Limit  int    `json:"limit,omitempty" jsonschema:"maximum retained versions to return (default 50, max 500)"`
}

type diffIn struct {
	Module      string `json:"module" jsonschema:"module name as listed by tided_list"`
	Path        string `json:"path,omitempty" jsonschema:"optional stored path to diff (default index or joined module view)"`
	FromVersion int    `json:"from_version,omitempty" jsonschema:"older version number (omit for previous retained version)"`
	ToVersion   int    `json:"to_version,omitempty" jsonschema:"newer version number (omit for latest retained version)"`
	MaxBytes    int    `json:"max_bytes,omitempty" jsonschema:"maximum diff bytes to return (bounded by project budget)"`
	Framing     string `json:"framing,omitempty" jsonschema:"DR-008 framing mode: delimited (default two-block nonce fence) or none (legacy JSON)"`
}

type removalsIn struct {
	Module  string `json:"module" jsonschema:"module name as listed by tided_list"`
	Limit   int    `json:"limit,omitempty" jsonschema:"maximum removal records to return (default 50, max 500)"`
	Framing string `json:"framing,omitempty" jsonschema:"DR-008 framing mode: delimited (default two-block nonce fence) or none (legacy JSON)"`
}

type grepIn struct {
	Module  string `json:"module" jsonschema:"module name as listed by tided_list"`
	Pattern string `json:"pattern" jsonschema:"Go regular expression, matched per line, case-insensitive"`
	Path    string `json:"path,omitempty" jsonschema:"for a folder module, only paths under this prefix (a directory or one file); omit for the whole module"`
	Framing string `json:"framing,omitempty" jsonschema:"DR-008 framing mode: delimited (default two-block nonce fence) or none (legacy plain text)"`
}

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

func twoBlockText(metaJSON, fencedBody string) *mcp.CallToolResult {
	if fencedBody == "" {
		return text(metaJSON)
	}
	return &mcp.CallToolResult{Content: []mcp.Content{
		&mcp.TextContent{Text: metaJSON},
		&mcp.TextContent{Text: fencedBody},
	}}
}

func normalizeFraming(requested, defaultFraming string) string {
	f := strings.ToLower(strings.TrimSpace(requested))
	if f == "" {
		f = strings.ToLower(strings.TrimSpace(defaultFraming))
	}
	if f == envelope.FramingNone {
		return envelope.FramingNone
	}
	return envelope.FramingDelimited
}

// Options configures a server beyond the project it serves.
type Options struct {
	// Framing is the default framing of the read tools: "delimited" (default) or "none".
	Framing string
	// Fetch, when set, registers tided_fetch and lets the read tools resolve pages that tool
	// stored in the scratch project. The default server leaves it nil.
	Fetch Fetcher
	// FetchNote is an operator sentence added to the fetch tool's description and to the
	// instructions, such as the hosts the tool may request.
	FetchNote string
}

// moduleOf resolves a module name the way every tool does: in the server's project, and, when
// the fetch tool is on, among the pages that tool stored.
func moduleOf(project string, withScratch bool, name string) (store.Module, error) {
	m, err := store.Get(project, name)
	if err == nil {
		return m, nil
	}
	if withScratch && project != store.ScratchProject {
		if sm, serr := store.Get(store.ScratchProject, name); serr == nil {
			return sm, nil
		}
	}
	return m, fmt.Errorf("no module %q in project %q", name, project)
}

// NewServer constructs an MCP server serving the given project's stored modules with DR-008
// Layer 1 delimited nonce framing enabled by default.
func NewServer(project string) *mcp.Server {
	return NewServerWithFraming(project, envelope.FramingDelimited)
}

// NewServerWithFraming constructs an MCP server with an explicit default framing mode
// ("delimited" or "none").
func NewServerWithFraming(project, defaultFraming string) *mcp.Server {
	return newServerWithOptions(project, defaultFraming, defaultSubPollInterval)
}

// NewServerWithOptions constructs an MCP server for the project with the given options.
func NewServerWithOptions(project string, opts Options) *mcp.Server {
	return newServer(project, opts, defaultSubPollInterval)
}

func newServerWithOptions(project, defaultFraming string, subPollInterval time.Duration) *mcp.Server {
	return newServer(project, Options{Framing: defaultFraming}, subPollInterval)
}

func newServer(project string, opts Options, subPollInterval time.Duration) *mcp.Server {
	defaultFraming := normalizeFraming("", opts.Framing)
	withScratch := opts.Fetch != nil
	get := func(name string) (store.Module, error) { return moduleOf(project, withScratch, name) }
	var watcher *resourceWatcher
	s := mcp.NewServer(&mcp.Implementation{Name: "tided", Version: "0.1.0-dev"}, &mcp.ServerOptions{
		Instructions: Instructions(project, opts.Fetch != nil, opts.FetchNote),
		Capabilities: &mcp.ServerCapabilities{
			Resources: &mcp.ResourceCapabilities{ListChanged: true, Subscribe: true},
			Tools:     &mcp.ToolCapabilities{ListChanged: true},
		},
		SubscribeHandler: func(ctx context.Context, req *mcp.SubscribeRequest) error {
			return watcher.Subscribe(ctx, req)
		},
		UnsubscribeHandler: func(ctx context.Context, req *mcp.UnsubscribeRequest) error {
			return watcher.Unsubscribe(ctx, req)
		},
	})
	rs := &resourceSync{srv: s, project: project, defaultFraming: defaultFraming, have: map[string]string{}}
	watcher = newResourceWatcher(s, rs, project, subPollInterval)
	rs.sync()
	// The store changes while the server runs, so re-sync before answering any request that
	// depends on the resource set. The SDK then emits notifications/resources/list_changed
	// (debounced) to connected sessions whenever the set actually changed.
	s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "resources/list" || method == "resources/read" {
				rs.sync()
			}
			return next(ctx, method, req)
		}
	})
	mcp.AddTool(s, &mcp.Tool{Name: "tided_list", Description: descList},
		func(ctx context.Context, req *mcp.CallToolRequest, in listIn) (*mcp.CallToolResult, any, error) {
			var b strings.Builder
			line := func(m store.Module) {
				st := store.GetState(m.Project, m.Name)
				fmt.Fprintf(&b, "%s\tsource=%s\tfresh_as_of=%s\tchanged_since=%s\tsource_as_of=%s\tstale=%v\tversions=%d\n",
					m.Name, m.Source, fmtStamp(st.FreshAsOf), fmtStamp(st.ChangedSince), fmtStamp(st.SourceAsOf), store.Stale(m, st), st.Versions)
			}
			mods, _ := store.List(project)
			for _, m := range mods {
				line(m)
			}
			if b.Len() == 0 {
				b.WriteString("(no modules)\n")
			}
			if withScratch && project != store.ScratchProject {
				if pages, _ := store.List(store.ScratchProject); len(pages) > 0 {
					b.WriteString("# pages read with tided_fetch\n")
					for _, m := range pages {
						line(m)
					}
				}
			}
			return text(b.String()), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "tided_read", Description: descRead},
		func(ctx context.Context, req *mcp.CallToolRequest, in readIn) (*mcp.CallToolResult, any, error) {
			mode := normalizeFraming(in.Framing, defaultFraming)
			m, err := get(in.Module)
			if err != nil {
				return text("error: " + err.Error()), nil, nil
			}
			uri := uriOf(m)
			if in.Path != "" {
				uri = "tided://" + m.Project + "/" + m.Name + "/" + in.Path
				if m.Exposure == "structured" && envelope.IsRawProsePath(in.Path) {
					env := envelope.ReadWithOptions(uri, m, nil, "", in.Start, in.MaxBytes, clientName(req.Session), false)
					if mode == envelope.FramingDelimited {
						metaJSON, fencedBody, _ := envelope.FrameDelimited(env)
						return twoBlockText(metaJSON, fencedBody), nil, nil
					}
					env.Errors = envelope.SanitizeUntrustedErrors(env.Errors)
					return text(env.JSON()), nil, nil
				}
			}
			ver := in.Version
			if in.AsOf != "" {
				if ver > 0 {
					return text("error: pass either version or as_of, not both"), nil, nil
				}
				parsed, perr := time.Parse(time.RFC3339, strings.TrimSpace(in.AsOf))
				if perr != nil {
					return text("error: invalid as_of RFC3339 timestamp: " + perr.Error()), nil, nil
				}
				vmeta, rerr := store.ResolveVersionAt(m.Project, m.Name, parsed)
				if rerr != nil {
					return text("error: " + rerr.Error()), nil, nil
				}
				ver = vmeta.Version
			}
			var content []byte
			var mime string
			var vmeta store.VersionSummary
			if ver > 0 {
				content, mime, vmeta, err = store.ReadVersion(m.Project, m.Name, ver, in.Path)
				if err == nil {
					uri = fmt.Sprintf("%s?version=%d", uri, vmeta.Version)
				}
			} else if in.Path != "" {
				content, mime, err = store.LatestPath(m.Project, m.Name, in.Path)
			} else {
				content, mime, err = store.Latest(m.Project, m.Name)
			}
			if err != nil {
				return text("error: " + err.Error()), nil, nil
			}
			env := envelope.ReadWithOptions(uri, m, content, mime, in.Start, in.MaxBytes, clientName(req.Session), false)
			if ver > 0 {
				env = env.ForVersion(vmeta)
			}
			if mode == envelope.FramingDelimited {
				metaJSON, fencedBody, _ := envelope.FrameDelimited(env)
				return twoBlockText(metaJSON, fencedBody), nil, nil
			}
			env.Errors = envelope.SanitizeUntrustedErrors(env.Errors)
			return text(env.JSON()), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "tided_versions", Description: descVersions},
		func(ctx context.Context, req *mcp.CallToolRequest, in versionsIn) (*mcp.CallToolResult, any, error) {
			m, err := get(in.Module)
			if err != nil {
				return text("error: " + err.Error()), nil, nil
			}
			vers, err := store.ListVersions(m.Project, m.Name, in.Limit)
			if err != nil {
				return text("error: " + err.Error()), nil, nil
			}
			b, _ := json.MarshalIndent(map[string]any{
				"project":  m.Project,
				"module":   m.Name,
				"versions": vers,
			}, "", " ")
			return text(string(b)), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "tided_diff", Description: descDiff},
		func(ctx context.Context, req *mcp.CallToolRequest, in diffIn) (*mcp.CallToolResult, any, error) {
			mode := normalizeFraming(in.Framing, defaultFraming)
			m, err := get(in.Module)
			if err != nil {
				return text("error: " + err.Error()), nil, nil
			}
			if m.Exposure == "structured" && in.Path != "" && envelope.IsRawProsePath(in.Path) {
				uri := "tided://" + m.Project + "/" + m.Name + "/" + in.Path
				env := envelope.ReadWithOptions(uri, m, nil, "", 0, 0, clientName(req.Session), false)
				if mode == envelope.FramingDelimited {
					metaJSON, fencedBody, _ := envelope.FrameDelimited(env)
					return twoBlockText(metaJSON, fencedBody), nil, nil
				}
				return text(env.JSON()), nil, nil
			}
			harness := clientName(req.Session)
			now := time.Now().UTC()
			d := budget.Decide(envelope.Ceilings(m.Project), harness, now, in.MaxBytes, envelope.Estimate)
			if d.Refused != "" {
				metaJSON, _ := envelope.FrameUntrustedText(map[string]any{
					"module":  m.Name,
					"refused": d.Refused,
				}, "")
				return text(metaJSON), nil, nil
			}
			diffMax := d.MaxBytes
			if in.MaxBytes > 0 && in.MaxBytes < diffMax {
				diffMax = in.MaxBytes
			}
			res, err := store.DiffVersions(m.Project, m.Name, in.FromVersion, in.ToVersion, in.Path, diffMax)
			if err != nil {
				return text("error: " + err.Error()), nil, nil
			}
			_ = budget.Charge(harness, now, envelope.Estimate(len(res.Diff)))
			if mode == envelope.FramingDelimited {
				meta := map[string]any{
					"project":          res.Project,
					"module":           res.Module,
					"path":             res.Path,
					"from_version":     res.FromVersion,
					"to_version":       res.ToVersion,
					"from_captured_at": res.FromCapturedAt,
					"to_captured_at":   res.ToCapturedAt,
					"from_sha256":      res.FromSHA256,
					"to_sha256":        res.ToSHA256,
					"added_lines":      res.AddedLines,
					"removed_lines":    res.RemovedLines,
					"changed":          res.Changed,
					"binary":           res.Binary,
					"truncated":        res.Truncated,
				}
				if res.RobotsPolicy != "" {
					meta["robots_policy"] = res.RobotsPolicy
				}
				metaJSON, fenced := envelope.FrameUntrustedText(meta, res.Diff)
				return twoBlockText(metaJSON, fenced), nil, nil
			}
			b, _ := json.MarshalIndent(res, "", " ")
			return text(string(b)), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "tided_removals", Description: descRemovals},
		func(ctx context.Context, req *mcp.CallToolRequest, in removalsIn) (*mcp.CallToolResult, any, error) {
			mode := normalizeFraming(in.Framing, defaultFraming)
			m, err := get(in.Module)
			if err != nil {
				return text("error: " + err.Error()), nil, nil
			}
			rems, err := store.ListRemovals(m.Project, m.Name, in.Limit)
			if err != nil {
				return text("error: " + err.Error()), nil, nil
			}
			if mode == envelope.FramingDelimited {
				var lines strings.Builder
				for _, r := range rems {
					b, _ := json.Marshal(r)
					lines.Write(b)
					lines.WriteByte('\n')
				}
				meta := map[string]any{
					"project": m.Project,
					"module":  m.Name,
					"count":   len(rems),
				}
				for _, r := range rems {
					if r.RobotsPolicy != "" {
						meta["robots_policy"] = r.RobotsPolicy
						break
					}
				}
				metaJSON, fenced := envelope.FrameUntrustedText(meta, strings.TrimRight(lines.String(), "\n"))
				return twoBlockText(metaJSON, fenced), nil, nil
			}
			b, _ := json.MarshalIndent(map[string]any{
				"project":  m.Project,
				"module":   m.Name,
				"removals": rems,
			}, "", " ")
			return text(string(b)), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "tided_grep", Description: descGrep},
		func(ctx context.Context, req *mcp.CallToolRequest, in grepIn) (*mcp.CallToolResult, any, error) {
			mode := normalizeFraming(in.Framing, defaultFraming)
			m, err := get(in.Module)
			if err != nil {
				return text("error: " + err.Error()), nil, nil
			}
			content, mime, err := store.Latest(m.Project, m.Name)
			if err != nil {
				return text("error: " + err.Error()), nil, nil
			}
			if m.Exposure == "structured" && in.Path != "" && envelope.IsRawProsePath(in.Path) {
				uri := "tided://" + m.Project + "/" + m.Name + "/" + in.Path
				env := envelope.ReadWithOptions(uri, m, nil, "", 0, 0, clientName(req.Session), false)
				if mode == envelope.FramingDelimited {
					metaJSON, fencedBody, _ := envelope.FrameDelimited(env)
					return twoBlockText(metaJSON, fencedBody), nil, nil
				}
				return text(env.JSON()), nil, nil
			}
			harness := clientName(req.Session)
			now := time.Now().UTC()
			d := budget.Decide(envelope.Ceilings(m.Project), harness, now, 0, envelope.Estimate)
			if d.Refused != "" {
				refused := envelope.BuildWithMeta(uriOf(m), m, content, mime, 0, 1)
				refused.Content = ""
				refused.TokensEstimate = 0
				refused.Truncated = true
				refused.Refused = d.Refused
				if mode == envelope.FramingDelimited {
					metaJSON, fencedBody, _ := envelope.FrameDelimited(refused)
					return twoBlockText(metaJSON, fencedBody), nil, nil
				}
				return text(refused.JSON()), nil, nil
			}
			out := grepWithLimit(m, content, mime, in.Pattern, in.Path, d.MaxBytes, m.Exposure == "structured")
			if strings.HasPrefix(out, "error:") {
				return text(out), nil, nil
			}
			_ = budget.Charge(harness, now, envelope.Estimate(len(out)))
			if mode == envelope.FramingDelimited {
				st := store.GetState(m.Project, m.Name)
				body := out
				if nl := strings.IndexByte(out, '\n'); nl >= 0 {
					body = out[nl+1:]
				}
				meta := envelope.GrepMeta{Module: m.Name, FreshAsOf: fmtStamp(st.FreshAsOf), Stale: store.Stale(m, st), RobotsPolicy: st.RobotsPolicy}
				if !st.SourceAsOf.IsZero() {
					meta.SourceAsOf, meta.SourceAsOfBasis = fmtStamp(st.SourceAsOf), st.SourceAsOfBasis
				}
				metaJSON, fenced := envelope.FrameGrepDelimited(meta, body)
				return twoBlockText(metaJSON, fenced), nil, nil
			}
			return text(out), nil, nil
		})
	if opts.Fetch != nil {
		addFetchTool(s, project, opts.Fetch, opts.FetchNote)
	}
	return s
}

// resourceSync keeps the server's resource list equal to the store: it adds resources for new
// modules and paths, and removes those that are gone.
type resourceSync struct {
	mu             sync.Mutex
	srv            *mcp.Server
	project        string
	defaultFraming string
	have           map[string]string // uri -> source, for what is currently registered
}

func (r *resourceSync) sync() {
	r.mu.Lock()
	defer r.mu.Unlock()
	mods, _ := store.List(r.project)
	want := map[string]string{}
	for _, m := range mods {
		m := m
		paths := store.Paths(m.Project, m.Name)
		if len(paths) == 0 {
			paths = []string{store.Path}
		}
		for _, p := range paths {
			p := p
			if m.Exposure == "structured" && envelope.IsRawProsePath(p) {
				continue
			}
			uri := "tided://" + m.Project + "/" + m.Name + "/" + p
			want[uri] = m.Source
			if src, ok := r.have[uri]; ok && src == m.Source {
				continue
			}
			proj, modName := m.Project, m.Name
			r.srv.AddResource(&mcp.Resource{URI: uri, Name: proj + "/" + modName + "/" + p, MIMEType: "application/json",
				Description: "stored content of " + m.Source + " wrapped in the DR-008 trust envelope"},
				func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
					liveMod, gerr := store.Get(proj, modName)
					if gerr != nil {
						return nil, mcp.ResourceNotFoundError(req.Params.URI)
					}
					if liveMod.Exposure == "structured" && envelope.IsRawProsePath(p) {
						return nil, mcp.ResourceNotFoundError(req.Params.URI)
					}
					content, mime, err := store.LatestPath(proj, modName, p)
					if err != nil {
						return nil, mcp.ResourceNotFoundError(req.Params.URI)
					}
					env := envelope.ReadWithOptions(uri, liveMod, content, mime, 0, 0, clientName(req.Session), false)
					if r.defaultFraming == envelope.FramingNone {
						env.Errors = envelope.SanitizeUntrustedErrors(env.Errors)
						return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: uri, MIMEType: "application/json", Text: env.JSON()}}}, nil
					}
					metaJSON, fencedBody, _ := envelope.FrameDelimited(env)
					contents := []*mcp.ResourceContents{{URI: uri, MIMEType: "application/json", Text: metaJSON}}
					if fencedBody != "" {
						contents = append(contents, &mcp.ResourceContents{URI: uri + "#content", MIMEType: "text/plain", Text: fencedBody})
					}
					return &mcp.ReadResourceResult{Contents: contents}, nil
				})
		}
	}
	var gone []string
	for uri := range r.have {
		if _, ok := want[uri]; !ok {
			gone = append(gone, uri)
		}
	}
	if len(gone) > 0 {
		r.srv.RemoveResources(gone...)
	}
	r.have = want
}

// Run serves the given project over stdio until the client disconnects using DR-008 delimited framing.
func Run(ctx context.Context, project string) error {
	return RunWithFraming(ctx, project, envelope.FramingDelimited)
}

// RunWithFraming serves the given project over stdio using the specified default framing mode.
func RunWithFraming(ctx context.Context, project, framing string) error {
	return NewServerWithFraming(project, framing).Run(ctx, &mcp.StdioTransport{})
}

// RunWithOptions serves the given project over stdio with the given options.
func RunWithOptions(ctx context.Context, project string, opts Options) error {
	return NewServerWithOptions(project, opts).Run(ctx, &mcp.StdioTransport{})
}

// Grep returns up to grepMaxLines matching lines, prefixed by the freshness line. A module with
// several stored paths reports path:line:text; a single-path module reports line:text.
func Grep(m store.Module, content []byte, pattern string) string {
	return GrepPath(m, content, pattern, "")
}

// GrepPath is Grep limited to stored paths under prefix (a directory or one file) when prefix is set.
func GrepPath(m store.Module, content []byte, pattern, prefix string) string {
	return grepWithLimit(m, content, "", pattern, prefix, 0, false)
}

func grepWithLimit(m store.Module, content []byte, mime, pattern, prefix string, maxBytes int, excludeRaw bool) string {
	prefix = strings.TrimPrefix(strings.TrimPrefix(prefix, "./"), "/")
	if prefix == "." {
		prefix = ""
	}
	re, err := regexp.Compile("(?i)" + pattern)
	if err != nil {
		return "error: bad pattern: " + err.Error()
	}
	st := store.GetState(m.Project, m.Name)
	var b strings.Builder
	fmt.Fprintf(&b, "fresh_as_of=%s stale=%v", fmtStamp(st.FreshAsOf), store.Stale(m, st))
	if !st.SourceAsOf.IsZero() {
		fmt.Fprintf(&b, " source_as_of=%s", fmtStamp(st.SourceAsOf))
	}
	if st.RobotsPolicy != "" {
		// The lines below were fetched with a robots.txt check skipped (DR-011).
		fmt.Fprintf(&b, " robots_policy=%s", st.RobotsPolicy)
	}
	b.WriteByte('\n')
	paths := store.Paths(m.Project, m.Name)
	if len(paths) <= 1 && envelope.IsBinary(mime, content) {
		sum := sha256.Sum256(content)
		ct := mime
		if ct == "" {
			ct = "application/octet-stream"
		}
		fmt.Fprintf(&b, "(binary content: %s, %d bytes, sha256=%s; grep skipped)\n", ct, len(content), hex.EncodeToString(sum[:]))
		return b.String()
	}
	n := 0
	cutByBudget := false
	scan := func(pPrefix string, text []byte) bool {
		for i, line := range strings.Split(string(text), "\n") {
			if re.MatchString(line) {
				entry := fmt.Sprintf("%s%d:%s\n", pPrefix, i+1, line)
				if maxBytes > 0 && b.Len()+len(entry) > maxBytes {
					cutByBudget = true
					return false
				}
				b.WriteString(entry)
				n++
				if n >= grepMaxLines {
					b.WriteString("(more matches cut)\n")
					return false
				}
			}
		}
		return true
	}
	if len(paths) > 1 {
		for _, p := range paths {
			if excludeRaw && envelope.IsRawProsePath(p) {
				continue
			}
			if prefix != "" && p != prefix && !strings.HasPrefix(p, strings.TrimSuffix(prefix, "/")+"/") {
				continue
			}
			c, pMime, err := store.LatestPath(m.Project, m.Name, p)
			if err != nil || envelope.IsBinary(pMime, c) {
				continue
			}
			if !scan(p+":", c) {
				break
			}
		}
	} else {
		scan("", content)
	}
	if cutByBudget {
		b.WriteString("(budget limit reached)\n")
	} else if n == 0 {
		b.WriteString("(no matches)\n")
	}
	return b.String()
}
