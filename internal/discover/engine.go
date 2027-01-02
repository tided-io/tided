package discover

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/tided-io/tided/internal/charset"
	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/pagecomp"
)

// Execute runs a bounded discovery request using a fresh polite HTTP client that enforces
// robots.txt for every host. It is the form the keeper may call in its own process.
func Execute(ctx context.Context, req Request) (Report, error) {
	return ExecuteWithClient(ctx, fetch.NewClient(), req)
}

// ExecuteInWorker is Execute for the isolated discover-worker process: its client applies the
// operator's robots.txt opt-out (DR-011), and the report says so when a check was skipped. An
// invalid opt-out value is an error and nothing is fetched.
func ExecuteInWorker(ctx context.Context, req Request) (Report, error) {
	c, err := fetch.NewWorkerClient()
	if err != nil {
		return Report{}, err
	}
	return ExecuteWithClient(ctx, c, req)
}

// ExecuteWithClient runs a bounded discovery request against a supplied polite fetch.Client.
func ExecuteWithClient(ctx context.Context, c *fetch.Client, req Request) (Report, error) {
	norm, err := req.NormalizeAndValidate()
	if err != nil {
		return Report{}, err
	}
	if c == nil {
		c = fetch.NewClient()
	}
	if norm.HostIntervalMS > 0 {
		c.MinInterval = time.Duration(norm.HostIntervalMS) * time.Millisecond
	}

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(norm.TimeoutMS)*time.Millisecond)
	defer cancel()
	// A run makes many fetches, to every seed and to pages those lead to. The report is marked
	// when any of them skipped a robots.txt check under the operator opt-out (DR-011).
	runCtx, robotsPolicy := fetch.TrackRobotsPolicy(runCtx)

	allowedHosts := map[string]bool{}
	for _, su := range norm.SeedURLs {
		if u, err := url.Parse(su); err == nil && u.Host != "" {
			allowedHosts[u.Host] = true
		}
	}
	for _, h := range norm.AllowHosts {
		allowedHosts[h] = true
	}

	var matchRE *regexp.Regexp
	if strings.TrimSpace(norm.Match) != "" {
		matchRE, _ = regexp.Compile(norm.Match)
	}

	seedFirstSegsByHost := map[string]map[string]bool{}
	for _, rawSeed := range norm.SeedURLs {
		if u, perr := url.Parse(rawSeed); perr == nil {
			if seg := firstPathSegment(rawSeed); seg != "" {
				host := strings.ToLower(u.Host)
				if seedFirstSegsByHost[host] == nil {
					seedFirstSegsByHost[host] = map[string]bool{}
				}
				seedFirstSegsByHost[host][seg] = true
			}
		}
	}

	s := &session{
		ctx:                 runCtx,
		client:              c,
		req:                 norm,
		rep:                 newReport(norm),
		allowedHosts:        allowedHosts,
		seedFirstSegsByHost: seedFirstSegsByHost,
		matchRE:             matchRE,
		candByURL:           map[string]int{},
		relocByURL:          map[string]int{},
		apiSeen:             map[string]bool{},
		escSeen:             map[string]bool{},
		limitSeen:           map[string]bool{},
		sitemapURLs:         map[string]bool{},
		sitemapURLTitles:    map[string]string{},
		sitemapsProbed:      map[string]bool{},
		originFallbackDone:  map[string]bool{},
		robotsSitemapsSeen:  map[string]bool{},
		wellKnownProbed:     map[string]bool{},
	}

	if norm.SameOriginEnabled() {
		prevFilter := c.RedirectFilter
		c.RedirectFilter = func(next *url.URL) error {
			if prevFilter != nil {
				if err := prevFilter(next); err != nil {
					return err
				}
			}
			if !s.urlAllowed(next.String()) {
				s.addLimit("off_host_redirect_blocked")
				return fmt.Errorf("%s: redirect outside allowed origin", next.String())
			}
			return nil
		}
		defer func() { c.RedirectFilter = prevFilter }()
	}

	switch norm.Mode {
	case ModeProbe:
		s.runProbe()
	case ModeSurface:
		s.runSurface()
	case ModeRelocate:
		s.runRelocate()
	case ModeDig:
		s.runDig()
	}

	s.finalize()
	if policy := robotsPolicy(); policy != "" {
		s.rep.Robots.Policy = policy
	}
	return s.rep, nil
}

type session struct {
	ctx                 context.Context
	client              *fetch.Client
	req                 Request
	rep                 Report
	allowedHosts        map[string]bool
	seedFirstSegsByHost map[string]map[string]bool
	matchRE             *regexp.Regexp

	pagesFetched       int
	sitemapsFetched    int
	lastSeedDelay      time.Duration
	robotsSitemapsSeen map[string]bool

	candByURL          map[string]int
	relocByURL         map[string]int
	apiSeen            map[string]bool
	escSeen            map[string]bool
	limitSeen          map[string]bool
	sitemapURLs        map[string]bool
	sitemapURLTitles   map[string]string
	sitemapsProbed     map[string]bool
	originFallbackDone map[string]bool
	wellKnownProbed    map[string]bool
}

func (s *session) hostAllowed(host string) bool {
	if !s.req.SameOriginEnabled() {
		return true
	}
	return s.allowedHosts[strings.ToLower(strings.TrimSpace(host))]
}

func (s *session) urlAllowed(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	return s.hostAllowed(u.Host)
}

func (s *session) addLimit(lim string) {
	if !s.limitSeen[lim] {
		s.limitSeen[lim] = true
		s.rep.LimitsHit = append(s.rep.LimitsHit, lim)
	}
}

func (s *session) addEscalation(hint string) {
	if !s.escSeen[hint] {
		s.escSeen[hint] = true
		s.rep.EscalationHints = append(s.rep.EscalationHints, hint)
	}
}

func (s *session) addCandidate(c Candidate) {
	if idx, ok := s.candByURL[c.URL]; ok {
		// Prefer richer / higher-priority kind if discovered multiple ways.
		if candidateKindRank(c.Kind) < candidateKindRank(s.rep.Candidates[idx].Kind) {
			s.rep.Candidates[idx] = c
		}
		return
	}
	s.candByURL[c.URL] = len(s.rep.Candidates)
	s.rep.Candidates = append(s.rep.Candidates, c)
}

func (s *session) addRelocation(rc RelocationCandidate) {
	if idx, ok := s.relocByURL[rc.CandidateURL]; ok {
		if rc.Score > s.rep.RelocationCandidates[idx].Score {
			s.rep.RelocationCandidates[idx] = rc
		}
		return
	}
	s.relocByURL[rc.CandidateURL] = len(s.rep.RelocationCandidates)
	s.rep.RelocationCandidates = append(s.rep.RelocationCandidates, rc)
}

func (s *session) addAPIHints(hints []APIHint) {
	for _, h := range hints {
		k := h.URL + "\x00" + h.SourceURL
		if !s.apiSeen[k] {
			s.apiSeen[k] = true
			s.rep.APIHints = append(s.rep.APIHints, h)
		}
	}
}

// page is a response and its document in UTF-8. The text is what is read for links, feeds and
// titles; a digest is that of the body as it came.
type page struct {
	fetch.FetchResult
	text []byte // the body in UTF-8
	from string // the encoding it was converted from, "" when it is as it came
}

func (s *session) probePage(rawURL string, trace bool) (page, bool, error) {
	if s.ctx.Err() != nil {
		s.addLimit("timeout")
		return page{}, false, s.ctx.Err()
	}
	if !s.urlAllowed(rawURL) {
		s.addLimit("off_host_skipped")
		return page{}, false, nil
	}
	if s.pagesFetched >= s.req.MaxPages {
		s.addLimit("max_pages")
		return page{}, false, nil
	}
	s.pagesFetched++
	if s.req.Driver == "chrome" {
		body, ct, finalURL, rerr := s.client.FetchRenderedWithWait(s.ctx, rawURL, s.req.MaxBytes, s.req.BrowserPath, s.req.RenderWaitMS)
		if rerr != nil {
			if strings.Contains(rerr.Error(), "disallowed by robots.txt") {
				s.pagesFetched--
				s.addLimit("robots_disallowed")
			}
			return page{}, true, rerr
		}
		return page{fetch.FetchResult{
			Body:        body,
			ContentType: ct,
			FinalURL:    finalURL,
			StatusCode:  200,
		}, body, ""}, true, nil
	}
	res, err := s.client.Probe(s.ctx, rawURL, s.req.MaxBytes, trace)
	if err != nil {
		if strings.Contains(err.Error(), "disallowed by robots.txt") {
			s.pagesFetched--
			s.addLimit("robots_disallowed")
		}
		return page{}, true, err
	}
	text, from := res.Text()
	return page{res, text, from}, true, nil
}

func (s *session) inspectRobotsAndSitemaps(seedURL string) {
	_, _, _ = s.inspectRobotsAndSitemapsForSeed(seedURL, true)
}

func (s *session) inspectRobotsAndSitemapsForSeed(seedURL string, primary bool) (origin string, allowed bool, rerr error) {
	rr, err := s.client.RobotsInfo(s.ctx, seedURL)
	if primary {
		s.rep.Robots.Origin = rr.Origin
		s.rep.Robots.Allowed = rr.Allowed
		s.rep.Robots.Status = rr.StatusCode
		s.rep.Robots.ContentType = rr.ContentType
		s.rep.Robots.Outcome = rr.Outcome
		s.rep.Robots.Policy = rr.Policy
		s.rep.Robots.CrawlDelayMS = rr.CrawlDelay.Milliseconds()
		if rr.Sitemaps != nil {
			for _, sm := range rr.Sitemaps {
				s.recordRobotsSitemap(sm)
			}
		}
		if err != nil {
			s.rep.Robots.Error = err.Error()
		}
	} else {
		for _, sm := range rr.Sitemaps {
			s.recordRobotsSitemap(sm)
		}
	}
	if rr.Outcome == fetch.RobotsOutcomeHTMLNonRobots {
		s.addEscalation("robots_html_challenge")
	}
	if err != nil {
		if rr.Outcome == fetch.RobotsOutcomeHTTPError || rr.Outcome == fetch.RobotsOutcomeNetworkError {
			s.addEscalation("robots_blocked_or_error")
		}
		return rr.Origin, rr.Allowed, err
	}
	if !rr.Allowed {
		s.addLimit("robots_disallowed")
	}

	s.lastSeedDelay = rr.CrawlDelay
	queue := make([]string, 0, len(rr.Sitemaps)+1)
	queued := map[string]bool{}
	enqueue := func(u string) {
		if u == "" || queued[u] || s.sitemapsProbed[u] {
			return
		}
		queued[u] = true
		queue = append(queue, u)
	}
	for _, sm := range rr.Sitemaps {
		enqueue(sm)
	}
	var fallbackPaths []string
	if len(rr.Sitemaps) == 0 && !s.originFallbackDone[rr.Origin] && rr.Origin != "" && s.req.MaxSitemaps > 0 {
		s.originFallbackDone[rr.Origin] = true
		// Probe conventional sitemap index paths politely once per origin when robots.txt listed none,
		// stopping immediately on the first valid sitemap found. Multi-seed and high-delay origins stay
		// bounded to /sitemap.xml only.
		fallbackPaths = []string{"/sitemap.xml"}
		if rr.CrawlDelay < 2*time.Second && len(s.req.SeedURLs) == 1 {
			fallbackPaths = append(fallbackPaths,
				"/sitemap_index.xml",
				"/wp-sitemap.xml",
				"/sitemaps.xml",
				"/sitemap-index.xml",
				"/sitemap.txt",
			)
		}
	}
	// Cap sitemap fetches cleanly on high Crawl-delay origins so archived CMS child sitemaps
	// (such as Yoast post-sitemap2..N) cannot starve seed/feed discovery.
	seedCap := s.req.MaxSitemaps
	if rr.CrawlDelay >= 2*time.Second {
		delayCap := 2
		if s.req.Mode == ModeSurface {
			delayCap = 1
		}
		if delayCap < seedCap {
			seedCap = delayCap
		}
	}
	// Per-request timeout accounts for Crawl-delay sleep plus a 10s network I/O allowance.
	reqTimeout := rr.CrawlDelay + 10*time.Second
	smPhaseCtx := s.ctx
	smPhaseCancel := func() {}
	if dl, ok := s.ctx.Deadline(); ok {
		rem := time.Until(dl)
		budget := rem / 2
		minPhase := max(20*time.Second, reqTimeout)
		if budget > minPhase {
			budget = minPhase
		}
		if budget > time.Second {
			smPhaseCtx, smPhaseCancel = context.WithTimeout(s.ctx, budget)
		}
	}
	defer smPhaseCancel()

	// Prioritize sitemaps by seed-token match, CMS kind tier (news > index/post/page/blog/product >
	// generic > author/tag/category/attachment), locale/regional prefix penalty, and newest UTC <lastmod>.
	seedToks := map[string]bool{}
	localSeedSegs := map[string]bool{}
	if su, perr := url.Parse(seedURL); perr == nil {
		seedToks = splitSlugTokens(strings.Trim(su.Path, "/"))
	}
	if seg := firstPathSegment(seedURL); seg != "" {
		localSeedSegs[seg] = true
	}
	childLastMod := map[string]time.Time{}
	relCache := map[string]int{}
	relOf := func(u string) int {
		if len(seedToks) == 0 {
			return 0
		}
		if v, ok := relCache[u]; ok {
			return v
		}
		v := sitemapRelevance(u, seedToks)
		relCache[u] = v
		return v
	}
	sortQueue := func() {
		if len(queue) <= 1 {
			return
		}
		sort.SliceStable(queue, func(i, j int) bool {
			qi, qj := queue[i], queue[j]
			if len(seedToks) > 0 {
				si, sj := relOf(qi), relOf(qj)
				if si != sj {
					return si > sj
				}
			}
			ti, tj := sitemapKindRank(qi), sitemapKindRank(qj)
			if ti != tj {
				return ti < tj
			}
			pi, pj := sitemapLocalePenalty(qi, localSeedSegs), sitemapLocalePenalty(qj, localSeedSegs)
			if pi != pj {
				return pi < pj
			}
			li, lj := childLastMod[qi], childLastMod[qj]
			if !li.Equal(lj) {
				return li.After(lj)
			}
			return qi < qj
		})
	}
	sortQueue()
	seedFetched := 0
	foundValidForSeed := false
	for len(queue) > 0 || (!foundValidForSeed && len(fallbackPaths) > 0) {
		if s.ctx.Err() != nil {
			s.addLimit("timeout")
			break
		}
		if smPhaseCtx.Err() != nil {
			s.addLimit("sitemap_phase_timeout")
			break
		}
		isFallback := len(queue) == 0
		if s.sitemapsFetched >= s.req.MaxSitemaps {
			if !isFallback {
				s.addLimit("max_sitemaps")
			}
			break
		}
		if seedFetched >= seedCap {
			if !isFallback {
				s.addLimit("sitemap_crawl_delay_capped")
			}
			break
		}
		var smURL string
		if !isFallback {
			smURL = queue[0]
			queue = queue[1:]
		} else {
			smURL = rr.Origin + fallbackPaths[0]
			fallbackPaths = fallbackPaths[1:]
		}
		if s.sitemapsProbed[smURL] {
			continue
		}
		s.sitemapsProbed[smURL] = true
		if !s.urlAllowed(smURL) {
			s.addLimit("off_host_skipped")
			continue
		}
		if !isFallback {
			s.sitemapsFetched++
			seedFetched++
		}
		reqCtx, reqCancel := context.WithTimeout(smPhaseCtx, reqTimeout)
		res, err := s.client.Probe(reqCtx, smURL, s.req.MaxBytes, false)
		reqTimedOut := reqCtx.Err() != nil
		reqCancel()
		if err != nil {
			if s.ctx.Err() != nil {
				s.addLimit("timeout")
				break
			}
			if smPhaseCtx.Err() != nil || reqTimedOut {
				s.addLimit("sitemap_phase_timeout")
			}
			continue
		}
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			continue
		}
		gzLimit := maxSitemapDecompressedBytes
		if s.req.MaxBytes > 0 && s.req.MaxBytes < maxSitemapDecompressedBytes/2 {
			gzLimit = s.req.MaxBytes * 2
		}
		body, wasGzip, gzErr := decompressSitemapIfGzip(res.Body, gzLimit)
		if gzErr != nil {
			if errors.Is(gzErr, errSitemapGzipTooLarge) {
				s.addLimit("sitemap_gzip_limit")
			}
			continue
		}
		body, _ = charset.ToUTF8(body, res.ContentType)
		via := "robots_sitemap"
		if isFallback {
			via = "sitemap_fallback"
		}

		// 1. Try Sitemaps 0.9 XML (<urlset>, <sitemapindex>, Google News <news:news>).
		parsed := parseSitemapXML(body, 2000)
		if len(parsed.URLs) > 0 || len(parsed.ChildSitemaps) > 0 {
			if isFallback {
				s.sitemapsFetched++
				seedFetched++
			}
			foundValidForSeed = true
			fallbackPaths = nil
			s.recordRobotsSitemap(smURL)
			format := "xml"
			reason := "XML sitemap listing publisher URLs"
			if parsed.IsNewsSitemap {
				format = "news_xml"
				reason = "Google News XML sitemap (48h publication corridor)"
			}
			if wasGzip {
				format += "_gz"
				if !parsed.IsNewsSitemap {
					reason = "Gzipped XML sitemap listing publisher URLs"
				}
			}
			latestPub := ""
			if !parsed.LatestPublishedAt.IsZero() {
				latestPub = parsed.LatestPublishedAt.UTC().Format(time.RFC3339)
			}
			s.addCandidate(Candidate{
				URL:                   smURL,
				Kind:                  "sitemap",
				RecommendedShape:      "raw",
				DiscoveredVia:         via,
				ETagSupported:         res.ETag != "",
				LastModifiedSupported: res.LastModified != "",
				ContentType:           res.ContentType,
				SHA256:                digestHex(res.Body),
				Reason:                reason,
				SitemapFormat:         format,
				LatestPublishedAt:     latestPub,
				NewsItemCount:         parsed.NewsItemCount,
			})
			for _, child := range parsed.ChildSitemaps {
				if lmStr := parsed.ChildLastMod[child]; lmStr != "" {
					if ts, ok := parseSitemapLastMod(lmStr); ok {
						childLastMod[child] = ts
					}
				}
				s.recordRobotsSitemap(child)
				enqueue(child)
			}
			sortQueue()
			for _, u := range parsed.URLs {
				s.sitemapURLs[u] = true
				if title := parsed.URLTitles[u]; title != "" && s.sitemapURLTitles[u] == "" {
					s.sitemapURLTitles[u] = title
				}
			}
			continue
		}

		// 2. Support RSS/Atom/JSON Feed sitemaps (e.g., AIOSEO /sitemap.rss).
		if isFeedContent(res.ContentType, body) {
			if isFallback {
				s.sitemapsFetched++
				seedFetched++
			}
			foundValidForSeed = true
			fallbackPaths = nil
			s.recordRobotsSitemap(smURL)
			baseFmt := classifyFeedSitemapFormat(res.ContentType, body)
			feedURLs, feedTitles := parseFeedSitemapEntries(body, baseFmt, 2000)
			for _, u := range feedURLs {
				s.sitemapURLs[u] = true
				if title := feedTitles[u]; title != "" && s.sitemapURLTitles[u] == "" {
					s.sitemapURLTitles[u] = title
				}
			}
			kind := "feed"
			shape := "feed"
			format := baseFmt
			reason := "RSS sitemap (fast change corridor)"
			switch baseFmt {
			case "atom":
				reason = "Atom feed sitemap (fast change corridor)"
			case "json_feed":
				kind = "sitemap"
				shape = "json"
				reason = "JSON Feed sitemap (fast change corridor)"
			}
			if wasGzip {
				kind = "sitemap"
				shape = "raw"
				format = baseFmt + "_gz"
				reason = "Gzipped feed sitemap"
			}
			s.addCandidate(Candidate{
				URL:                   smURL,
				Kind:                  kind,
				RecommendedShape:      shape,
				DiscoveredVia:         via,
				ETagSupported:         res.ETag != "",
				LastModifiedSupported: res.LastModified != "",
				ContentType:           res.ContentType,
				SHA256:                digestHex(res.Body),
				Reason:                reason,
				SitemapFormat:         format,
			})
			continue
		}

		// 3. Support Sitemaps.org 0.9 plain-text sitemaps (sitemap.txt / sitemap.txt.gz).
		if parsedTxt := parseSitemapText(body, res.ContentType, 2000); len(parsedTxt.URLs) > 0 {
			if isFallback {
				s.sitemapsFetched++
				seedFetched++
			}
			foundValidForSeed = true
			fallbackPaths = nil
			s.recordRobotsSitemap(smURL)
			format := "txt"
			reason := "Plain-text sitemap listing publisher URLs"
			if wasGzip {
				format = "txt_gz"
				reason = "Gzipped plain-text sitemap listing publisher URLs"
			}
			s.addCandidate(Candidate{
				URL:                   smURL,
				Kind:                  "sitemap",
				RecommendedShape:      "raw",
				DiscoveredVia:         via,
				ETagSupported:         res.ETag != "",
				LastModifiedSupported: res.LastModified != "",
				ContentType:           res.ContentType,
				SHA256:                digestHex(res.Body),
				Reason:                reason,
				SitemapFormat:         format,
			})
			for _, u := range parsedTxt.URLs {
				s.sitemapURLs[u] = true
			}
		}
	}
	return rr.Origin, rr.Allowed, nil
}

// runProbe executes strictly one atomic single-URL observation (robots.txt + 1 fetch of the seed)
// with zero automatic sitemap expansion, zero conventional feed probing, zero parent-path relocation
// walks, and zero multi-hop digging. Designed so external agents or Graphula formula policies can
// choose their own escalation maneuver from pure, null-honest structural signals.
func (s *session) runProbe() {
	seed := s.req.SeedURLs[0]
	rr, err := s.client.RobotsInfo(s.ctx, seed)
	s.rep.Robots.Origin = rr.Origin
	s.rep.Robots.Allowed = rr.Allowed
	s.rep.Robots.Status = rr.StatusCode
	s.rep.Robots.ContentType = rr.ContentType
	s.rep.Robots.Outcome = rr.Outcome
	s.rep.Robots.Policy = rr.Policy
	s.rep.Robots.CrawlDelayMS = rr.CrawlDelay.Milliseconds()
	if rr.Sitemaps != nil {
		s.rep.Robots.Sitemaps = append([]string{}, rr.Sitemaps...)
	}
	if err != nil {
		s.rep.Robots.Error = err.Error()
		s.addEscalation("robots_blocked_or_error")
		return
	}
	if rr.Outcome == fetch.RobotsOutcomeHTMLNonRobots {
		s.addEscalation("robots_html_challenge")
	}
	if !rr.Allowed {
		s.addLimit("robots_disallowed")
		s.addEscalation("robots_disallowed")
		return
	}

	res, ok, ferr := s.probePage(seed, true)
	if ferr != nil {
		s.rep.Error = ferr.Error()
		return
	}
	if !ok {
		return
	}

	s.rep.Diagnosis.InitialStatus = res.StatusCode
	s.rep.Diagnosis.FinalURL = res.FinalURL
	s.rep.Diagnosis.ContentType = res.ContentType
	s.rep.Diagnosis.RedirectTrace = res.RedirectTrace
	s.recordPermanentRedirectCandidate(seed, res.FetchResult)

	if res.StatusCode == 404 || res.StatusCode == 410 {
		s.addEscalation("run_relocate")
		return
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return
	}

	if isFeedContent(res.ContentType, res.text) {
		s.addCandidate(Candidate{
			URL:                   res.FinalURL,
			Kind:                  "feed",
			RecommendedShape:      "feed",
			DiscoveredVia:         "seed",
			ETagSupported:         res.ETag != "",
			LastModifiedSupported: res.LastModified != "",
			ContentType:           res.ContentType,
			SHA256:                digestHex(res.Body),
			Reason:                "Seed URL is already an RSS/Atom feed",
		})
		return
	}

	if strings.Contains(res.ContentType, "json") {
		s.addCandidate(Candidate{
			URL:                   res.FinalURL,
			Kind:                  "page",
			RecommendedShape:      "json",
			DiscoveredVia:         "seed",
			ETagSupported:         res.ETag != "",
			LastModifiedSupported: res.LastModified != "",
			ContentType:           res.ContentType,
			SHA256:                digestHex(res.Body),
			Reason:                "Seed URL returns structured JSON",
		})
		return
	}

	doc, meta, visBytes, linkCount := s.analyzeHTML(res, res.FinalURL)
	thinSPA := detectThinSPA(res.ContentType, res.text, visBytes, linkCount)
	s.rep.Diagnosis.VisibleTextBytes = visBytes
	s.rep.Diagnosis.StaticLinkCount = linkCount
	s.rep.Diagnosis.FrameGapCount = len(doc.Frames)
	s.rep.Diagnosis.ThinSPAShell = thinSPA

	hints := extractAPIHints(doc, res.text, res.FinalURL, s.hostAllowed)
	s.addAPIHints(hints)

	// Record declared <link rel="alternate"> feeds without issuing additional network fetches.
	declaredFeeds := 0
	for _, alt := range meta.Alternates {
		if !s.urlAllowed(alt.URL) {
			continue
		}
		declaredFeeds++
		s.addCandidate(Candidate{
			URL:              alt.URL,
			Kind:             "feed",
			RecommendedShape: "feed",
			DiscoveredVia:    "link_alternate_declared",
			ContentType:      alt.Type,
			Title:            alt.Title,
			Reason:           "Declared HTML <link rel=\"alternate\"> feed (not yet fetched in atomic probe mode)",
		})
	}

	if !thinSPA {
		kind := "page"
		shape := "page"
		reason := "Static HTML page suitable for boilerplate-stripped monitoring"
		if linkCount >= 5 {
			kind = "links_index"
			shape = "links"
			reason = "HTML page with structured hyperlinks suitable for chrome-invariant link monitoring"
		}
		s.addCandidate(Candidate{
			URL:                   res.FinalURL,
			Kind:                  kind,
			RecommendedShape:      shape,
			DiscoveredVia:         "seed",
			ETagSupported:         res.ETag != "",
			LastModifiedSupported: res.LastModified != "",
			ContentType:           res.ContentType,
			SHA256:                digestHex(res.Body),
			Title:                 meta.Title,
			Reason:                reason,
		})
	}

	if thinSPA {
		if declaredFeeds > 0 {
			s.addEscalation("use_discovered_feed")
		} else if len(s.rep.Robots.Sitemaps) > 0 {
			s.addEscalation("run_surface")
		} else if len(s.rep.APIHints) > 0 {
			s.addEscalation("browser_xhr")
		} else {
			s.addEscalation("browser_render")
		}
	}
	if len(doc.Frames) > 0 {
		s.addEscalation("inspect_frames")
	}
	if s.req.BaselineLinks > 0 && linkCount == 0 {
		s.addEscalation("link_collapse_detected")
	}
}

func (s *session) runSurface() {
	multi := len(s.req.SeedURLs) > 1
	var firstErr error
	succeeded := 0
	for i, seed := range s.req.SeedURLs {
		if s.ctx.Err() != nil {
			s.addLimit("timeout")
			break
		}
		if err := s.runSurfaceSeed(seed, i == 0); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			if !multi {
				s.rep.Error = err.Error()
				return
			}
			continue
		}
		succeeded++
	}
	if multi && succeeded == 0 && firstErr != nil {
		s.rep.Error = firstErr.Error()
	}
}

func (s *session) runSurfaceSeed(seed string, primary bool) error {
	seedOrigin, allowed, rerr := s.inspectRobotsAndSitemapsForSeed(seed, primary)
	if !allowed && rerr == nil {
		s.addEscalation("robots_disallowed")
		return nil
	}

	res, ok, err := s.probePage(seed, true)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}

	if primary {
		s.rep.Diagnosis.InitialStatus = res.StatusCode
		s.rep.Diagnosis.FinalURL = res.FinalURL
		s.rep.Diagnosis.ContentType = res.ContentType
		s.rep.Diagnosis.RedirectTrace = res.RedirectTrace
	}

	// Permanent 301/308 redirect relocation candidate.
	s.recordPermanentRedirectCandidate(seed, res.FetchResult)

	// Automatic relocation recovery if seed returned 404/410.
	if res.StatusCode == 404 || res.StatusCode == 410 {
		s.recoverRelocations(seed, res)
		if len(s.rep.RelocationCandidates) > 0 {
			s.addEscalation("review_relocation")
		}
		return nil
	}

	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil
	}

	if isFeedContent(res.ContentType, res.text) {
		s.addCandidate(Candidate{
			URL:                   res.FinalURL,
			Kind:                  "feed",
			RecommendedShape:      "feed",
			DiscoveredVia:         "seed",
			ETagSupported:         res.ETag != "",
			LastModifiedSupported: res.LastModified != "",
			ContentType:           res.ContentType,
			SHA256:                digestHex(res.Body),
			Reason:                "Seed URL is already an RSS/Atom feed",
		})
		return nil
	}

	if strings.Contains(res.ContentType, "json") {
		s.addCandidate(Candidate{
			URL:                   res.FinalURL,
			Kind:                  "page",
			RecommendedShape:      "json",
			DiscoveredVia:         "seed",
			ETagSupported:         res.ETag != "",
			LastModifiedSupported: res.LastModified != "",
			ContentType:           res.ContentType,
			SHA256:                digestHex(res.Body),
			Reason:                "Seed URL returns structured JSON",
		})
		return nil
	}

	// HTML structural analysis via M2.5 pagecomp + HTML link relations.
	doc, meta, visBytes, linkCount := s.analyzeHTML(res, res.FinalURL)
	thinSPA := detectThinSPA(res.ContentType, res.text, visBytes, linkCount)
	if primary {
		s.rep.Diagnosis.VisibleTextBytes = visBytes
		s.rep.Diagnosis.StaticLinkCount = linkCount
		s.rep.Diagnosis.FrameGapCount = len(doc.Frames)
		s.rep.Diagnosis.ThinSPAShell = thinSPA
	}

	hints := extractAPIHints(doc, res.text, res.FinalURL, s.hostAllowed)
	s.addAPIHints(hints)

	// Probe discovered <link rel="alternate"> feeds prioritized by primary feed rank first.
	alts := append([]htmlAltLink{}, meta.Alternates...)
	sort.SliceStable(alts, func(i, j int) bool {
		ri, rj := feedCandidateRank(alts[i].URL, alts[i].Title), feedCandidateRank(alts[j].URL, alts[j].Title)
		if ri != rj {
			return ri < rj
		}
		return alts[i].URL < alts[j].URL
	})
	discoveredFeeds := 0
	for _, alt := range alts {
		if !s.urlAllowed(alt.URL) {
			continue
		}
		// Under high Crawl-delay, skip low-priority comment feeds once a primary feed is already verified.
		if s.lastSeedDelay >= 2*time.Second && discoveredFeeds > 0 && feedCandidateRank(alt.URL, alt.Title) >= 2 {
			continue
		}
		altRes, ok, aerr := s.probePage(alt.URL, false)
		if aerr != nil || !ok || altRes.StatusCode < 200 || altRes.StatusCode >= 300 {
			continue
		}
		if !isFeedContent(altRes.ContentType, altRes.text) {
			continue
		}
		discoveredFeeds++
		s.addCandidate(Candidate{
			URL:                   altRes.FinalURL,
			Kind:                  "feed",
			RecommendedShape:      "feed",
			DiscoveredVia:         "link_alternate",
			ETagSupported:         altRes.ETag != "",
			LastModifiedSupported: altRes.LastModified != "",
			ContentType:           altRes.ContentType,
			SHA256:                digestHex(altRes.Body),
			Title:                 alt.Title,
			Reason:                "Declared HTML <link rel=\"alternate\"> feed",
		})
	}

	// When a thin SPA shell omits <link rel="alternate">, politely probe conventional RSS/Atom paths
	// derived from the seed slug (strictly requiring real feed XML/JSON, rejecting SPA HTML catch-alls).
	if thinSPA && discoveredFeeds == 0 && seedOrigin != "" {
		for _, candFeed := range conventionalFeedCandidates(seed, seedOrigin) {
			if s.pagesFetched >= s.req.MaxPages {
				break
			}
			fRes, ok, ferr := s.probePage(candFeed, false)
			if ferr != nil || !ok || fRes.StatusCode < 200 || fRes.StatusCode >= 300 {
				continue
			}
			if !isFeedContent(fRes.ContentType, fRes.text) {
				continue
			}
			discoveredFeeds++
			s.addCandidate(Candidate{
				URL:                   fRes.FinalURL,
				Kind:                  "feed",
				RecommendedShape:      "feed",
				DiscoveredVia:         "conventional_feed_probe",
				ETagSupported:         fRes.ETag != "",
				LastModifiedSupported: fRes.LastModified != "",
				ContentType:           fRes.ContentType,
				SHA256:                digestHex(fRes.Body),
				Reason:                "Verified conventional RSS/Atom feed for thin SPA route",
			})
			break
		}
	}

	// Check if seed itself is a strong links index or standard page.
	if !thinSPA {
		kind := "page"
		shape := "page"
		reason := "Static HTML page suitable for boilerplate-stripped monitoring"
		if linkCount >= 5 {
			kind = "links_index"
			shape = "links"
			reason = "HTML page with structured hyperlinks suitable for chrome-invariant link monitoring"
		}
		s.addCandidate(Candidate{
			URL:                   res.FinalURL,
			Kind:                  kind,
			RecommendedShape:      shape,
			DiscoveredVia:         "seed",
			ETagSupported:         res.ETag != "",
			LastModifiedSupported: res.LastModified != "",
			ContentType:           res.ContentType,
			SHA256:                digestHex(res.Body),
			Title:                 meta.Title,
			Reason:                reason,
		})
	}

	// Probe optional well-known machine-readable surfaces once per origin if page budget allows
	// and the origin does not impose a heavy Crawl-delay (where 3 speculative probes burn 6-30s+).
	if seedOrigin != "" && !s.wellKnownProbed[seedOrigin] && s.pagesFetched+3 <= s.req.MaxPages && s.lastSeedDelay < 2*time.Second {
		s.wellKnownProbed[seedOrigin] = true
		for _, wk := range []struct {
			path  string
			shape string
			desc  string
		}{
			{"/llms.txt", "raw", "Machine-readable llms.txt index"},
			{"/openapi.json", "json", "OpenAPI JSON specification"},
			{"/.well-known/security.txt", "raw", "RFC 9116 security.txt disclosure"},
		} {
			wkURL := seedOrigin + wk.path
			wkRes, ok, werr := s.probePage(wkURL, false)
			if werr != nil || !ok || wkRes.StatusCode < 200 || wkRes.StatusCode >= 300 || len(wkRes.Body) == 0 {
				continue
			}
			// Guard against catch-all HTML 200 SPA fallback masquerading as llms.txt/openapi.json.
			if strings.Contains(wkRes.ContentType, "html") {
				continue
			}
			s.addCandidate(Candidate{
				URL:                   wkRes.FinalURL,
				Kind:                  "well_known",
				RecommendedShape:      wk.shape,
				DiscoveredVia:         "well_known_probe",
				ETagSupported:         wkRes.ETag != "",
				LastModifiedSupported: wkRes.LastModified != "",
				ContentType:           wkRes.ContentType,
				SHA256:                digestHex(wkRes.Body),
				Reason:                wk.desc,
			})
		}
	}

	if thinSPA {
		if discoveredFeeds > 0 {
			s.addEscalation("use_discovered_feed")
			s.addEscalation("browser_xhr_optional")
		} else if len(s.rep.APIHints) > 0 {
			s.addEscalation("browser_xhr")
		} else {
			s.addEscalation("browser_render")
		}
	}
	if len(doc.Frames) > 0 {
		s.addEscalation("inspect_frames")
	}
	if primary && s.req.BaselineLinks > 0 && linkCount == 0 {
		s.recoverRelocations(seed, res)
		s.addEscalation("link_collapse_detected")
	}
	return nil
}

func (s *session) runRelocate() {
	seed := s.req.SeedURLs[0]
	s.inspectRobotsAndSitemaps(seed)
	if !s.rep.Robots.Allowed && s.rep.Robots.Error == "" {
		s.addEscalation("robots_disallowed")
		return
	}

	res, ok, err := s.probePage(seed, true)
	if err != nil {
		s.rep.Error = err.Error()
		return
	}
	if !ok {
		return
	}

	s.rep.Diagnosis.InitialStatus = res.StatusCode
	s.rep.Diagnosis.FinalURL = res.FinalURL
	s.rep.Diagnosis.ContentType = res.ContentType
	s.rep.Diagnosis.RedirectTrace = res.RedirectTrace

	s.recordPermanentRedirectCandidate(seed, res.FetchResult)

	needRecovery := res.StatusCode == 404 || res.StatusCode == 410
	if res.StatusCode >= 200 && res.StatusCode < 300 && (res.ContentType == "" || strings.Contains(res.ContentType, "html")) {
		doc, _, visBytes, linkCount := s.analyzeHTML(res, res.FinalURL)
		s.rep.Diagnosis.VisibleTextBytes = visBytes
		s.rep.Diagnosis.StaticLinkCount = linkCount
		s.rep.Diagnosis.FrameGapCount = len(doc.Frames)
		s.rep.Diagnosis.ThinSPAShell = detectThinSPA(res.ContentType, res.text, visBytes, linkCount)
		if s.req.BaselineLinks > 0 && linkCount == 0 {
			needRecovery = true
			s.addEscalation("link_collapse_detected")
		}
	}
	if needRecovery || len(s.rep.RelocationCandidates) == 0 {
		s.recoverRelocations(seed, res)
	}
	if len(s.rep.RelocationCandidates) > 0 {
		s.addEscalation("review_relocation")
	}
}

func (s *session) recordPermanentRedirectCandidate(seed string, res fetch.FetchResult) {
	if res.RedirectTrace == nil || res.FinalURL == "" || res.FinalURL == seed {
		return
	}
	perm := false
	for _, h := range res.RedirectTrace.Hops {
		if h.Status == 301 || h.Status == 308 {
			perm = true
			break
		}
	}
	if !perm || res.StatusCode < 200 || res.StatusCode >= 300 {
		return
	}
	s.addRelocation(RelocationCandidate{
		OldURL:         seed,
		CandidateURL:   res.FinalURL,
		Status:         res.StatusCode,
		Score:          100,
		MatchSignals:   []string{"redirect_permanent"},
		ContentType:    res.ContentType,
		EvidenceSHA256: digestHex(res.Body),
	})
}

func (s *session) recoverRelocations(oldURL string, seed page) {
	ou, err := url.Parse(oldURL)
	if err != nil {
		return
	}

	type rawCand struct {
		url   string
		label string
		via   string
		score int
		sigs  []string
	}
	best := map[string]rawCand{}
	consider := func(candURL, label, via string) {
		if !s.urlAllowed(candURL) || candURL == oldURL {
			return
		}
		sc, sigs := scoreRelocation(oldURL, candURL, label, via)
		if sc <= 0 {
			return
		}
		if prev, ok := best[candURL]; !ok || sc > prev.score {
			best[candURL] = rawCand{url: candURL, label: label, via: via, score: sc, sigs: sigs}
		}
	}

	// 1. Score URLs discovered in robots.txt / sitemaps (including Google News & RSS sitemap titles).
	for smURL := range s.sitemapURLs {
		consider(smURL, s.sitemapURLTitles[smURL], "sitemap")
	}

	// 2. Inspect links inside the 404/410 HTML body itself (many real portals render live site navigation there).
	if len(seed.text) > 0 {
		meta404 := extractHTMLDiscoveryMeta(seed.text, seed.from, oldURL)
		for _, a := range meta404.Anchors {
			consider(a.URL, a.Label, "error_page_link")
		}
		for _, alt := range meta404.Alternates {
			consider(alt.URL, alt.Title, "link_alternate")
		}
	}

	// 3. Consider deterministic .html stem siblings for legacy extensions (.shtml/.htm/.php/.asp/.aspx).
	for _, leg := range legacyExtCandidates(ou) {
		consider(leg, "", "legacy_ext_probe")
	}

	// 4. Walk parent path segments on the same origin (/a/b/old.shtml -> /a/b/ -> /a/ -> /),
	// following a 1-hop <meta http-equiv="refresh"> shim if present on the parent page.
	parents := parentPaths(ou)
	inspectParent := func(res page) {
		meta := extractHTMLDiscoveryMeta(res.text, res.from, res.FinalURL)
		for _, a := range meta.Anchors {
			consider(a.URL, a.Label, "parent_index")
		}
		for _, alt := range meta.Alternates {
			consider(alt.URL, alt.Title, "link_alternate")
		}
	}
	for _, pURL := range parents {
		pRes, ok, perr := s.probePage(pURL, true)
		if perr != nil || !ok || pRes.StatusCode < 200 || pRes.StatusCode >= 300 {
			continue
		}
		if pRes.ContentType == "" || strings.Contains(pRes.ContentType, "html") {
			inspectParent(pRes)
			if pRes.RedirectTrace != nil && len(pRes.RedirectTrace.MetaRefreshTargets) > 0 {
				target := pRes.RedirectTrace.MetaRefreshTargets[0].ResolvedTarget
				if target != "" && target != pRes.FinalURL && s.urlAllowed(target) {
					if mRes, mok, merr := s.probePage(target, false); merr == nil && mok && mRes.StatusCode >= 200 && mRes.StatusCode < 300 {
						inspectParent(mRes)
					}
				}
			}
		}
	}

	// Sort and verify top candidates (up to 5) to confirm live 2xx status and compute evidence sha256.
	ranked := make([]rawCand, 0, len(best))
	for _, rc := range best {
		ranked = append(ranked, rc)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].url < ranked[j].url
	})

	verified := 0
	for _, rc := range ranked {
		if verified >= 5 {
			break
		}
		cRes, ok, cerr := s.probePage(rc.url, false)
		if cerr != nil || !ok {
			continue
		}
		if cRes.StatusCode < 200 || cRes.StatusCode >= 300 {
			continue
		}
		verified++
		s.addRelocation(RelocationCandidate{
			OldURL:         oldURL,
			CandidateURL:   cRes.FinalURL,
			Status:         cRes.StatusCode,
			Score:          rc.score,
			MatchSignals:   rc.sigs,
			ContentType:    cRes.ContentType,
			EvidenceSHA256: digestHex(cRes.Body),
		})
	}
}

func parentPaths(u *url.URL) []string {
	origin := u.Scheme + "://" + u.Host
	cur := u.Path
	if cur == "" || cur == "/" {
		return []string{origin + "/"}
	}
	var out []string
	seen := map[string]bool{}
	for {
		dir := path.Dir(strings.TrimSuffix(cur, "/"))
		var p string
		if dir == "." || dir == "/" {
			p = origin + "/"
		} else {
			p = origin + dir + "/"
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
		if dir == "." || dir == "/" {
			break
		}
		cur = dir
	}
	return out
}

type digItem struct {
	url      string
	depth    int
	priority int // 0=seed, 1=pagination/feed, 2=main/table matched, 3=other matched, 4=main/table unmatched
}

func (s *session) runDig() {
	s.inspectRobotsAndSitemaps(s.req.SeedURLs[0])

	visited := map[string]bool{}
	enqueued := map[string]bool{}
	frontier := make([]digItem, 0, len(s.req.SeedURLs))
	for _, su := range s.req.SeedURLs {
		enqueued[su] = true
		frontier = append(frontier, digItem{url: su, depth: 0, priority: 0})
	}

	edgeSeen := map[string]bool{}
	addEdge := func(e GraphEdge) {
		k := e.From + "\x00" + e.To + "\x00" + e.Kind
		if !edgeSeen[k] {
			edgeSeen[k] = true
			s.rep.Edges = append(s.rep.Edges, e)
		}
	}

	multiSeeds := len(s.req.SeedURLs) > 1
	var firstSeedErr error

	for len(frontier) > 0 {
		// Deterministic priority pop: lowest (priority, depth, url).
		bestIdx := 0
		for i := 1; i < len(frontier); i++ {
			a, b := frontier[i], frontier[bestIdx]
			if a.priority < b.priority ||
				(a.priority == b.priority && a.depth < b.depth) ||
				(a.priority == b.priority && a.depth == b.depth && a.url < b.url) {
				bestIdx = i
			}
		}
		item := frontier[bestIdx]
		frontier = append(frontier[:bestIdx], frontier[bestIdx+1:]...)

		if visited[item.url] {
			continue
		}
		if s.pagesFetched >= s.req.MaxPages {
			s.addLimit("max_pages")
			break
		}
		visited[item.url] = true

		res, ok, err := s.probePage(item.url, item.depth == 0)
		if err != nil {
			if item.depth == 0 && !strings.Contains(err.Error(), "disallowed by robots.txt") {
				if !multiSeeds {
					if s.rep.Error == "" {
						s.rep.Error = err.Error()
					}
					break
				}
				if firstSeedErr == nil {
					firstSeedErr = err
				}
			}
			if s.ctx.Err() != nil {
				break
			}
			continue
		}
		if !ok {
			continue
		}

		if item.depth == 0 && s.rep.Diagnosis.InitialStatus == 0 {
			s.rep.Diagnosis.InitialStatus = res.StatusCode
			s.rep.Diagnosis.FinalURL = res.FinalURL
			s.rep.Diagnosis.ContentType = res.ContentType
			s.rep.Diagnosis.RedirectTrace = res.RedirectTrace
			s.recordPermanentRedirectCandidate(item.url, res.FetchResult)
		}
		if res.FinalURL != "" && res.FinalURL != item.url {
			addEdge(GraphEdge{From: item.url, To: res.FinalURL, Kind: "redirect"})
		}

		node := GraphNode{
			URL:         res.FinalURL,
			Depth:       item.depth,
			Status:      res.StatusCode,
			ContentType: res.ContentType,
			Kind:        "page",
			Matched:     s.matchesQuery(res.FinalURL, ""),
			SHA256:      digestHex(res.Body),
		}
		if node.URL == "" {
			node.URL = item.url
		}

		if res.StatusCode < 200 || res.StatusCode >= 300 {
			node.Kind = "error"
			s.rep.Nodes = append(s.rep.Nodes, node)
			continue
		}

		if isFeedContent(res.ContentType, res.text) {
			node.Kind = "feed"
			s.rep.Nodes = append(s.rep.Nodes, node)
			s.addCandidate(Candidate{
				URL:                   node.URL,
				Kind:                  "feed",
				RecommendedShape:      "feed",
				DiscoveredVia:         "dig",
				ETagSupported:         res.ETag != "",
				LastModifiedSupported: res.LastModified != "",
				ContentType:           res.ContentType,
				SHA256:                node.SHA256,
			})
			continue
		}

		if res.ContentType != "" && !strings.Contains(res.ContentType, "html") {
			node.Kind = "artifact"
			s.rep.Nodes = append(s.rep.Nodes, node)
			s.addCandidate(Candidate{
				URL:                   node.URL,
				Kind:                  "raw_artifact",
				RecommendedShape:      "raw",
				DiscoveredVia:         "dig",
				ETagSupported:         res.ETag != "",
				LastModifiedSupported: res.LastModified != "",
				ContentType:           res.ContentType,
				SHA256:                node.SHA256,
			})
			continue
		}

		doc, meta, visBytes, linkCount := s.analyzeHTML(res, node.URL)
		node.Title = meta.Title
		node.VisibleTextBytes = visBytes
		node.LinkCount = linkCount
		if s.matchesQuery(node.URL, meta.Title) {
			node.Matched = true
		}
		thinSPA := detectThinSPA(res.ContentType, res.text, visBytes, linkCount)
		if item.depth == 0 {
			s.rep.Diagnosis.VisibleTextBytes = visBytes
			s.rep.Diagnosis.StaticLinkCount = linkCount
			s.rep.Diagnosis.FrameGapCount = len(doc.Frames)
			s.rep.Diagnosis.ThinSPAShell = thinSPA
		}
		if thinSPA {
			s.addEscalation("browser_xhr")
		}
		if len(doc.Frames) > 0 {
			s.addEscalation("inspect_frames")
		}

		hints := extractAPIHints(doc, res.text, node.URL, s.hostAllowed)
		s.addAPIHints(hints)

		s.rep.Nodes = append(s.rep.Nodes, node)
		if node.Matched || item.depth == 0 {
			shape := "page"
			kind := "page"
			if linkCount >= 5 {
				shape = "links"
				kind = "links_index"
			}
			s.addCandidate(Candidate{
				URL:                   node.URL,
				Kind:                  kind,
				RecommendedShape:      shape,
				DiscoveredVia:         "dig",
				ETagSupported:         res.ETag != "",
				LastModifiedSupported: res.LastModified != "",
				ContentType:           res.ContentType,
				SHA256:                node.SHA256,
				Title:                 meta.Title,
			})
		}

		// Record alternate feeds regardless of depth.
		for _, alt := range meta.Alternates {
			if !s.urlAllowed(alt.URL) {
				s.addLimit("off_host_skipped")
				continue
			}
			addEdge(GraphEdge{From: node.URL, To: alt.URL, Kind: "feed_link", Label: alt.Title})
			s.addCandidate(Candidate{
				URL:              alt.URL,
				Kind:             "feed",
				RecommendedShape: "feed",
				DiscoveredVia:    "link_alternate",
				ContentType:      alt.Type,
				Title:            alt.Title,
			})
		}

		// Enqueue prioritized child links up to MaxDepth.
		nextDepth := item.depth + 1
		enqueue := func(target string, prio int) {
			if visited[target] || enqueued[target] {
				return
			}
			if !s.urlAllowed(target) {
				s.addLimit("off_host_skipped")
				return
			}
			if nextDepth > s.req.MaxDepth {
				s.addLimit("max_depth")
				return
			}
			enqueued[target] = true
			frontier = append(frontier, digItem{url: target, depth: nextDepth, priority: prio})
		}

		for _, nxt := range meta.NextLinks {
			if !s.urlAllowed(nxt) {
				s.addLimit("off_host_skipped")
				continue
			}
			addEdge(GraphEdge{From: node.URL, To: nxt, Kind: "pagination", Label: "next"})
			enqueue(nxt, 1)
		}

		for _, a := range meta.Anchors {
			if !s.urlAllowed(a.URL) {
				s.addLimit("off_host_skipped")
				continue
			}
			matched := s.matchesQuery(a.URL, a.Label)
			if s.isArtifactURL(a.URL) {
				addEdge(GraphEdge{From: node.URL, To: a.URL, Kind: "artifact_link", Label: a.Label})
				s.addCandidate(Candidate{
					URL:              a.URL,
					Kind:             "raw_artifact",
					RecommendedShape: "raw",
					DiscoveredVia:    "dig_artifact_link",
					Title:            a.Label,
					Reason:           "Linked primary artifact discovered during bounded dig",
				})
				continue
			}
			// Skip boilerplate <nav>/<footer>/<aside> links during dig unless explicitly matching -match.
			if a.Boilerplate && !matched {
				continue
			}
			if s.matchRE != nil && !matched && !a.InMain && !a.InTable && !a.IsNext {
				continue
			}
			addEdge(GraphEdge{From: node.URL, To: a.URL, Kind: "content_link", Label: a.Label})
			prio := 4
			switch {
			case a.IsNext:
				prio = 1
			case (a.InMain || a.InTable) && matched:
				prio = 2
			case matched:
				prio = 3
			case a.InMain || a.InTable:
				prio = 3
			}
			enqueue(a.URL, prio)
		}
	}
	if multiSeeds && len(s.rep.Nodes) == 0 && firstSeedErr != nil && s.rep.Error == "" {
		s.rep.Error = firstSeedErr.Error()
	}
}

func (s *session) analyzeHTML(res page, pageURL string) (pagecomp.Document, htmlDiscoveryMeta, int, int) {
	doc, _ := pagecomp.Extract(s.ctx, pagecomp.Input{
		Body:           res.text,
		DocumentURL:    pageURL,
		ContentType:    res.ContentType,
		Charset:        res.from,
		Representation: pagecomp.RepHTTPHTML,
	}, pagecomp.DefaultOptions())
	meta := extractHTMLDiscoveryMeta(res.text, res.from, pageURL)
	vis := len(strings.TrimSpace(fetch.HTMLToText(string(res.text))))
	return doc, meta, vis, len(meta.Anchors)
}

func (s *session) matchesQuery(rawURL, label string) bool {
	if s.matchRE == nil {
		return false
	}
	return s.matchRE.MatchString(rawURL) || (label != "" && s.matchRE.MatchString(label))
}

func (s *session) isArtifactURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	ext := strings.ToLower(path.Ext(u.Path))
	if ext == "" {
		return false
	}
	if len(s.req.ArtifactExts) > 0 {
		for _, want := range s.req.ArtifactExts {
			if ext == want {
				return true
			}
		}
		return false
	}
	switch ext {
	case ".pdf", ".zip", ".gz", ".tgz", ".tar", ".xz", ".7z", ".csv", ".xlsx", ".docx":
		return true
	default:
		return false
	}
}

func (s *session) finalize() {
	sort.Strings(s.rep.Robots.Sitemaps)
	sort.Strings(s.rep.EscalationHints)
	sort.Strings(s.rep.LimitsHit)
	sort.Slice(s.rep.Candidates, func(i, j int) bool {
		ci, cj := s.rep.Candidates[i], s.rep.Candidates[j]
		ri, rj := candidateKindRank(ci.Kind), candidateKindRank(cj.Kind)
		if ri != rj {
			return ri < rj
		}
		si, sj := s.candidateSubRank(ci), s.candidateSubRank(cj)
		if si != sj {
			return si < sj
		}
		return ci.URL < cj.URL
	})
	sort.Slice(s.rep.RelocationCandidates, func(i, j int) bool {
		if s.rep.RelocationCandidates[i].Score != s.rep.RelocationCandidates[j].Score {
			return s.rep.RelocationCandidates[i].Score > s.rep.RelocationCandidates[j].Score
		}
		return s.rep.RelocationCandidates[i].CandidateURL < s.rep.RelocationCandidates[j].CandidateURL
	})
	sort.Slice(s.rep.APIHints, func(i, j int) bool {
		if s.rep.APIHints[i].URL != s.rep.APIHints[j].URL {
			return s.rep.APIHints[i].URL < s.rep.APIHints[j].URL
		}
		return s.rep.APIHints[i].SourceURL < s.rep.APIHints[j].SourceURL
	})
	sort.Slice(s.rep.Nodes, func(i, j int) bool {
		if s.rep.Nodes[i].Depth != s.rep.Nodes[j].Depth {
			return s.rep.Nodes[i].Depth < s.rep.Nodes[j].Depth
		}
		return s.rep.Nodes[i].URL < s.rep.Nodes[j].URL
	})
	sort.Slice(s.rep.Edges, func(i, j int) bool {
		if s.rep.Edges[i].From != s.rep.Edges[j].From {
			return s.rep.Edges[i].From < s.rep.Edges[j].From
		}
		if s.rep.Edges[i].To != s.rep.Edges[j].To {
			return s.rep.Edges[i].To < s.rep.Edges[j].To
		}
		return s.rep.Edges[i].Kind < s.rep.Edges[j].Kind
	})
}

func candidateKindRank(kind string) int {
	switch kind {
	case "feed":
		return 0
	case "links_index":
		return 1
	case "page":
		return 2
	case "well_known":
		return 3
	case "raw_artifact":
		return 4
	case "sitemap":
		return 5
	default:
		return 6
	}
}

func (s *session) candidateSubRank(c Candidate) int {
	switch c.Kind {
	case "feed":
		return feedCandidateRank(c.URL, c.Title)
	case "sitemap":
		rank := sitemapKindRank(c.URL)
		if c.SitemapFormat == "news_xml" || c.SitemapFormat == "news_xml_gz" {
			rank = 0
		}
		var hostSegs map[string]bool
		if u, err := url.Parse(c.URL); err == nil {
			hostSegs = s.seedFirstSegsByHost[strings.ToLower(u.Host)]
		}
		return rank*2 + sitemapLocalePenalty(c.URL, hostSegs)
	default:
		return 0
	}
}

// feedCandidateRank ranks primary site syndication feeds (0) ahead of topical/podcast sub-feeds (1)
// and comment feeds (2) so WordPress /comments/feed/ never outranks /feed/.
func feedCandidateRank(rawURL, title string) int {
	lowURL := strings.ToLower(rawURL)
	lowTitle := strings.ToLower(title)
	if strings.Contains(lowURL, "/comments/feed") || strings.Contains(lowURL, "/comments.xml") ||
		strings.Contains(lowURL, "feed=comments") || strings.Contains(lowTitle, "comments feed") ||
		strings.Contains(lowTitle, "comment feed") {
		return 2
	}
	u, err := url.Parse(lowURL)
	if err == nil {
		p := strings.TrimSuffix(u.Path, "/")
		if strings.Contains(p, "/podcast") || strings.Contains(p, "/category/") || strings.Contains(p, "/tag/") || strings.Contains(p, "/author/") {
			return 1
		}
		switch p {
		case "/feed", "/rss", "/rss.xml", "/feed.xml", "/atom.xml", "/index.xml", "/feed.json", "/rss/index.xml":
			return 0
		}
		if strings.HasPrefix(p, "/rss/") || strings.HasPrefix(p, "/feeds/") {
			return 0
		}
	}
	return 1
}

// sitemapKindRank ranks news corridors (0) ahead of primary CMS content/index sitemaps (1),
// generic/numbered chunks (2), and low-signal taxonomy/media/collection sitemaps (3).
func sitemapKindRank(rawURL string) int {
	low := strings.ToLower(rawURL)
	p := low
	if u, err := url.Parse(low); err == nil {
		p = u.Path
	}
	p = strings.TrimSuffix(p, ".gz")
	base := path.Base(p)
	for _, lowSig := range []string{
		"author-sitemap", "authors-sitemap", "sitemap-authors", "sitemap_authors",
		"tag-sitemap", "tags-sitemap", "post_tag-sitemap", "sitemap-tags", "sitemap_tags",
		"category-sitemap", "categories-sitemap", "blog-categories-sitemap", "blog-tags-sitemap",
		"attachment-sitemap", "media-sitemap", "audio-sitemap",
		"video-sitemap", "videos-sitemap", "sitemap-video", "sitemap_video",
		"image-sitemap", "images-sitemap", "sitemap-image", "sitemap_image",
		"local-sitemap", "product_tag-sitemap", "product_cat-sitemap",
		"wp-sitemap-taxonomies-", "wp-sitemap-users-", "sitemap_collections_",
	} {
		if strings.Contains(p, lowSig) {
			return 3
		}
	}
	for _, mediaTok := range []string{
		"video-", "videos-", "-video", "_video",
		"image-", "images-", "-image", "_image",
		"audio-", "-audio", "_audio", "media-",
	} {
		if strings.HasPrefix(base, mediaTok) || strings.Contains(base, mediaTok) {
			return 3
		}
	}
	if strings.HasSuffix(p, "/sitemap.rss") {
		return 0
	}
	for _, newsSig := range []string{
		"news-sitemap", "news_sitemap", "sitemap-news", "sitemap_news",
	} {
		if strings.Contains(p, newsSig) {
			return 0
		}
	}
	for _, rootSuffix := range []string{
		"/sitemap.xml", "/wp-sitemap.xml", "/sitemaps.xml",
		"/sitemap_index.xml", "/sitemap-index.xml", "/sitemap.txt",
	} {
		if strings.HasSuffix(p, rootSuffix) {
			return 1
		}
	}
	for _, highSig := range []string{
		"sitemap_index", "sitemap-index",
		"post-sitemap", "posts-sitemap", "article-sitemap", "articles-sitemap",
		"page-sitemap", "pages-sitemap", "wp-sitemap-posts-",
		"sitemap-posts", "sitemap-pages",
		"sitemap_blogs_", "sitemap_pages_", "sitemap_products_",
		"blog-posts-sitemap", "store-products-sitemap", "event-pages-sitemap",
	} {
		if strings.Contains(p, highSig) {
			return 1
		}
	}
	return 2
}

var sitemapContainerDirs = map[string]bool{
	"sitemap":    true,
	"sitemaps":   true,
	"xml":        true,
	"seo":        true,
	"rss":        true,
	"feeds":      true,
	"feed":       true,
	"bulkdata":   true,
	"wp-content": true,
	"static":     true,
	"assets":     true,
}

func firstPathSegment(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	trimmed := strings.Trim(u.Path, "/")
	if trimmed == "" {
		return ""
	}
	if idx := strings.IndexByte(trimmed, '/'); idx >= 0 {
		return strings.ToLower(trimmed[:idx])
	}
	return strings.ToLower(trimmed)
}

// sitemapLocalePenalty returns 1 for nested regional/locale subsite sitemaps (e.g., /ltamex/page-sitemap.xml
// or /es/sitemap.xml) when the seed URL did not target that prefix, keeping root sitemaps and standard
// container directories (/sitemaps/, /sitemap/) at 0.
func sitemapLocalePenalty(rawURL string, seedFirstSegs map[string]bool) int {
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0
	}
	trimmed := strings.Trim(u.Path, "/")
	if trimmed == "" {
		return 0
	}
	idx := strings.IndexByte(trimmed, '/')
	if idx < 0 {
		// Root-level sitemap (/post-sitemap.xml, /sitemap.xml).
		return 0
	}
	first := strings.ToLower(trimmed[:idx])
	if seedFirstSegs[first] || sitemapContainerDirs[first] {
		return 0
	}
	return 1
}

const maxRobotsSitemapsInventory = 500

func (s *session) recordRobotsSitemap(smURL string) {
	if smURL == "" || s.robotsSitemapsSeen[smURL] {
		return
	}
	if len(s.rep.Robots.Sitemaps) >= maxRobotsSitemapsInventory {
		s.addLimit("sitemap_inventory_capped")
		return
	}
	s.robotsSitemapsSeen[smURL] = true
	s.rep.Robots.Sitemaps = append(s.rep.Robots.Sitemaps, smURL)
}

var sitemapDateLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02T15:04Z07:00",
	"2006-01-02",
	"2006-01",
	"2006",
}

func parseSitemapLastMod(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range sitemapDateLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func isFeedContent(ct string, body []byte) bool {
	low := strings.ToLower(ct)
	head := strings.ToLower(string(body[:minInt(len(body), 2048)]))
	if strings.Contains(low, "rss") || strings.Contains(low, "atom") || strings.Contains(low, "feed+json") {
		return true
	}
	if strings.Contains(low, "rdf+xml") || strings.Contains(head, "<rdf:rdf") {
		if strings.Contains(head, "purl.org/rss/") || strings.Contains(head, "<channel") {
			return true
		}
	}
	if strings.Contains(head, "<rss") || strings.Contains(head, "<feed") || strings.Contains(head, "<atom:feed") {
		return true
	}
	if strings.Contains(low, "json") || strings.HasPrefix(strings.TrimSpace(head), "{") {
		if strings.Contains(head, "https://jsonfeed.org/version/") || strings.Contains(head, "http://jsonfeed.org/version/") {
			return true
		}
	}
	return false
}

func digestHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func containsString(items []string, want string) bool {
	for _, s := range items {
		if s == want {
			return true
		}
	}
	return false
}

func sitemapRelevance(smURL string, seedToks map[string]bool) int {
	u, err := url.Parse(smURL)
	if err != nil {
		return 0
	}
	smToks := splitSlugTokens(strings.Trim(u.Path, "/"))
	return tokenOverlap(smToks, seedToks)
}

func conventionalFeedCandidates(seedURL, origin string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		u := origin + p
		if !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	if u, err := url.Parse(seedURL); err == nil {
		base := strings.TrimSuffix(u.Path, "/")
		if base != "" && base != "/" {
			slug := sanitizeModuleSlug(stripKnownExt(path.Base(base)))
			if slug != "" {
				add("/rss/" + slug + ".xml")
				add("/feeds/" + slug + ".xml")
				add("/feed/" + slug + ".xml")
			}
		}
	}
	add("/rss.xml")
	add("/feed.xml")
	add("/atom.xml")
	return out
}

func legacyExtCandidates(ou *url.URL) []string {
	origin := ou.Scheme + "://" + ou.Host
	base := path.Base(strings.TrimSuffix(ou.Path, "/"))
	ext := strings.ToLower(path.Ext(base))
	switch ext {
	case ".shtml", ".htm", ".php", ".asp", ".aspx":
	default:
		return nil
	}
	stem := strings.TrimSuffix(base, path.Ext(base))
	if stem == "" {
		return nil
	}
	dir := path.Dir(ou.Path)
	var out []string
	if dir != "/" && dir != "." {
		out = append(out, origin+strings.TrimSuffix(dir, "/")+"/"+stem+".html")
	}
	out = append(out, origin+"/"+stem+".html")
	return out
}
