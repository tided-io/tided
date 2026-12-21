package mcpserver

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tided-io/tided/internal/envelope"
	"github.com/tided-io/tided/internal/store"
)

const defaultSubPollInterval = 500 * time.Millisecond

type subTarget struct {
	project  string
	module   string
	path     string
	lastVer  int
	lastRoot string
	sessions map[*mcp.ServerSession]bool
}

// resourceWatcher tracks MCP resource subscriptions (R-13) and emits notifications/resources/updated
// whenever a subscribed module stores a new version on disk. The polling goroutine runs only while
// at least one subscription is active and cleans up automatically when client sessions disconnect.
type resourceWatcher struct {
	mu           sync.Mutex
	srv          *mcp.Server
	rs           *resourceSync
	project      string
	pollInterval time.Duration
	targets      map[string]*subTarget
	watchedSess  map[*mcp.ServerSession]bool
	stopCh       chan struct{}
	running      bool
}

func newResourceWatcher(srv *mcp.Server, rs *resourceSync, project string, interval time.Duration) *resourceWatcher {
	if interval <= 0 {
		interval = defaultSubPollInterval
	}
	return &resourceWatcher{
		srv:          srv,
		rs:           rs,
		project:      project,
		pollInterval: interval,
		targets:      map[string]*subTarget{},
		watchedSess:  map[*mcp.ServerSession]bool{},
	}
}

func parseTidedURI(uri string) (project, module, relPath string, ok bool) {
	if !strings.HasPrefix(uri, "tided://") {
		return "", "", "", false
	}
	rest := strings.TrimPrefix(uri, "tided://")
	parts := strings.SplitN(rest, "/", 3)
	if len(parts) < 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", "", false
	}
	return parts[0], parts[1], parts[2], true
}

func (w *resourceWatcher) Subscribe(ctx context.Context, req *mcp.SubscribeRequest) error {
	if req == nil || req.Params == nil {
		return mcp.ResourceNotFoundError("")
	}
	uri := req.Params.URI
	proj, modName, relPath, ok := parseTidedURI(uri)
	if !ok || proj != w.project {
		return mcp.ResourceNotFoundError(uri)
	}
	w.rs.sync()
	m, err := store.Get(proj, modName)
	if err != nil {
		return mcp.ResourceNotFoundError(uri)
	}
	if m.Exposure == "structured" && envelope.IsRawProsePath(relPath) {
		return mcp.ResourceNotFoundError(uri)
	}
	st := store.GetState(proj, modName)

	w.mu.Lock()
	t, exists := w.targets[uri]
	if !exists {
		t = &subTarget{
			project:  proj,
			module:   modName,
			path:     relPath,
			lastVer:  st.Versions,
			lastRoot: st.ContentRootSHA256,
			sessions: map[*mcp.ServerSession]bool{},
		}
		w.targets[uri] = t
	}
	if req.Session != nil {
		t.sessions[req.Session] = true
		if !w.watchedSess[req.Session] {
			w.watchedSess[req.Session] = true
			sess := req.Session
			go func() {
				_ = sess.Wait()
				w.removeSession(sess)
			}()
		}
	}
	if !w.running {
		w.stopCh = make(chan struct{})
		w.running = true
		go w.loop(w.stopCh)
	}
	w.mu.Unlock()
	return nil
}

func (w *resourceWatcher) Unsubscribe(ctx context.Context, req *mcp.UnsubscribeRequest) error {
	if req == nil || req.Params == nil {
		return nil
	}
	uri := req.Params.URI
	w.mu.Lock()
	defer w.mu.Unlock()
	if t, ok := w.targets[uri]; ok {
		if req.Session != nil {
			delete(t.sessions, req.Session)
		} else {
			t.sessions = nil
		}
		if len(t.sessions) == 0 {
			delete(w.targets, uri)
		}
	}
	w.maybeStopLocked()
	return nil
}

func (w *resourceWatcher) removeSession(sess *mcp.ServerSession) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.watchedSess, sess)
	for uri, t := range w.targets {
		delete(t.sessions, sess)
		if len(t.sessions) == 0 {
			delete(w.targets, uri)
		}
	}
	w.maybeStopLocked()
}

func (w *resourceWatcher) maybeStopLocked() {
	if len(w.targets) == 0 && w.running {
		close(w.stopCh)
		w.stopCh = nil
		w.running = false
	}
}

func (w *resourceWatcher) loop(stopCh <-chan struct{}) {
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			w.pollOnce()
		}
	}
}

func (w *resourceWatcher) pollOnce() {
	type checkItem struct {
		uri      string
		project  string
		module   string
		lastVer  int
		lastRoot string
	}
	w.mu.Lock()
	items := make([]checkItem, 0, len(w.targets))
	for uri, t := range w.targets {
		items = append(items, checkItem{
			uri:      uri,
			project:  t.project,
			module:   t.module,
			lastVer:  t.lastVer,
			lastRoot: t.lastRoot,
		})
	}
	w.mu.Unlock()

	var updated []string
	for _, it := range items {
		st := store.GetState(it.project, it.module)
		changed := st.Versions > it.lastVer || (st.ContentRootSHA256 != "" && it.lastRoot != "" && st.ContentRootSHA256 != it.lastRoot)
		if !changed {
			continue
		}
		w.mu.Lock()
		if t, ok := w.targets[it.uri]; ok {
			t.lastVer = st.Versions
			t.lastRoot = st.ContentRootSHA256
			updated = append(updated, it.uri)
		}
		w.mu.Unlock()
	}
	if len(updated) == 0 {
		return
	}
	w.rs.sync()
	for _, uri := range updated {
		_ = w.srv.ResourceUpdated(context.Background(), &mcp.ResourceUpdatedNotificationParams{URI: uri})
	}
}
