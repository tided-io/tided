package policy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/tided-io/tided/internal/fetch"
)

// Actions the fetch escalation policy can choose (examples/policy-gate/fetch-escalation.graphula.json).
const (
	ActionAdoptPage       = "adopt_page"
	ActionStopRobots      = "stop_robots_disallow"
	ActionInspectRobots   = "inspect_robots_block"
	ActionRelocate        = "run_relocate"
	ActionBackoff         = "backoff_retry"
	ActionStopRefused     = "stop_refused"
	ActionAdoptNonHTML    = "adopt_non_html"
	ActionFixConfig       = "fix_config"
	ActionEscalateBrowser = "escalate_browser_driver"
	ActionAdoptFeed       = "adopt_feed"
	ActionRunSurface      = "run_surface"
	ActionInstallBrowser  = "install_browser_driver"
	ActionKeepResult      = "keep_result"
)

// Next steps reported to the caller of `tided fetch` (docs/design/typed-fetch-results.md §3.5).
const (
	NextDone            = "done"
	NextRender          = "render"
	NextDriverPrefix    = "driver:"
	NextAuto            = "auto"
	NextDiscoverSurface = "discover_surface"
	NextRelocate        = "relocate"
	NextWait            = "wait"
	NextRetry           = "retry"
	NextReaderPDF       = "reader:pdf"
	NextReshapeRaw      = "reshape:raw"
	NextFixConfig       = "fix_config"
	NextStop            = "stop"
)

// DecidedByGraph and DecidedByTable name which evaluator produced a Decision.
const (
	DecidedByGraph = "graph"
	DecidedByTable = "table"
)

// FetchSituation is what is known after one fetch, plus the probe counts when a probe has run.
// A nil count means not observed; the policy treats it as missing, never as zero.
type FetchSituation struct {
	Outcome          string
	Reason           string
	RobotsOutcome    string
	BrowserAvailable bool // a browser driver that can take the next step is installed
	BrowserTried     bool // a browser fetch of this page already ran in this attempt
	FeedCount        *int
	SitemapCount     *int
}

// Decision is the policy's answer: one action, or the input it could not decide without.
type Decision struct {
	Action  string `json:"action,omitempty"`
	Missing string `json:"missing,omitempty"`
	By      string `json:"by"`
}

// Resolved reports whether the policy reached an action.
func (d Decision) Resolved() bool { return d.Action != "" }

func intParam(v *int) *string {
	if v == nil {
		return nil
	}
	s := strconv.Itoa(*v)
	return &s
}

// FeatureRow encodes the situation as the graph's declared inputs.
func (s FetchSituation) FeatureRow(id string) FeatureRow {
	orUnknown := func(v string) string {
		if v == "" {
			return "unknown"
		}
		return v
	}
	reason := s.Reason
	if reason == "" && (s.Outcome == fetch.OutcomeFetched || s.Outcome == fetch.OutcomeUnchanged) {
		reason = "none"
	}
	return FeatureRow{
		ID: id,
		Circumstances: map[string]string{
			"fetch_outcome":     orUnknown(s.Outcome),
			"fetch_reason":      orUnknown(reason),
			"robots_outcome":    orUnknown(s.RobotsOutcome),
			"browser_available": boolStr(s.BrowserAvailable),
			"browser_tried":     boolStr(s.BrowserTried),
		},
		Params: map[string]*string{
			"feed_count":    intParam(s.FeedCount),
			"sitemap_count": intParam(s.SitemapCount),
		},
	}
}

func reasonIn(reason string, set ...string) bool {
	for _, r := range set {
		if reason == r {
			return true
		}
	}
	return false
}

// DecideFetchEscalation is the Go table that mirrors fetch-escalation.graphula.json case for case,
// in the same order. It decides on machines without a graphula binary; a test holds it equal to
// the graph.
func DecideFetchEscalation(s FetchSituation) Decision {
	act := func(a string) Decision { return Decision{Action: a, By: DecidedByTable} }
	needsScripts := reasonIn(s.Reason, fetch.ReasonThinShell, fetch.ReasonEmptyBody, fetch.ReasonForbidden)
	switch {
	case s.Outcome == fetch.OutcomeFetched || s.Outcome == fetch.OutcomeUnchanged:
		return act(ActionAdoptPage)
	case s.RobotsOutcome == fetch.RobotsOutcomeExplicitDisallow || s.Reason == fetch.ReasonRobotsDisallow:
		return act(ActionStopRobots)
	case s.Reason == fetch.ReasonRobotsUnreach ||
		s.RobotsOutcome == fetch.RobotsOutcomeHTMLNonRobots ||
		s.RobotsOutcome == fetch.RobotsOutcomeHTTPError ||
		s.RobotsOutcome == fetch.RobotsOutcomeNetworkError:
		return act(ActionInspectRobots)
	case reasonIn(s.Reason, fetch.ReasonNotFound, fetch.ReasonGone):
		return act(ActionRelocate)
	case reasonIn(s.Reason, fetch.ReasonRateLimited, fetch.ReasonTooEarly, fetch.ReasonServerError,
		fetch.ReasonTimeout, fetch.ReasonDNSFailure, fetch.ReasonConnectionFailed):
		return act(ActionBackoff)
	case reasonIn(s.Reason, fetch.ReasonAuthRequired, fetch.ReasonLegalBlock, fetch.ReasonTLSFailure,
		fetch.ReasonRedirectRefused, fetch.ReasonHTTPClientError):
		return act(ActionStopRefused)
	case s.Reason == fetch.ReasonContentMismatch:
		return act(ActionAdoptNonHTML)
	case s.Outcome == fetch.OutcomeFailedConfig:
		return act(ActionFixConfig)
	case needsScripts && s.BrowserAvailable && !s.BrowserTried:
		return act(ActionEscalateBrowser)
	case needsScripts && s.FeedCount == nil:
		return Decision{Missing: "feed_count", By: DecidedByTable}
	case needsScripts && *s.FeedCount >= 1:
		return act(ActionAdoptFeed)
	case needsScripts && s.SitemapCount == nil:
		return Decision{Missing: "sitemap_count", By: DecidedByTable}
	case needsScripts && *s.SitemapCount >= 1:
		return act(ActionRunSurface)
	case s.Reason == fetch.ReasonForbidden:
		// No browser that could answer is left and the probe found no other route.
		return act(ActionStopRefused)
	case needsScripts && s.BrowserTried:
		return act(ActionKeepResult)
	case needsScripts:
		return act(ActionInstallBrowser)
	}
	return act(ActionKeepResult)
}

type gateBatchDoc struct {
	Items []struct {
		ID      string `json:"id"`
		Outputs map[string]struct {
			Status  string `json:"status"`
			Sym     string `json:"sym"`
			Missing string `json:"missing"`
		} `json:"outputs"`
	} `json:"items"`
}

// GateFetchEscalation evaluates the situation through an operator-installed graphula binary. An
// empty graphPath selects graphJSON (the graph compiled into the binary), written to a private
// temporary file for the run. It returns ErrGraphulaNotInstalled when no binary is found.
func GateFetchEscalation(ctx context.Context, graphPath string, graphJSON []byte, s FetchSituation) (Decision, error) {
	if _, err := FindGraphula(""); err != nil {
		return Decision{}, err
	}
	if graphPath == "" {
		dir, err := os.MkdirTemp("", "tided-fetch-graph-*")
		if err != nil {
			return Decision{}, fmt.Errorf("fetch escalation graph: %w", err)
		}
		defer os.RemoveAll(dir)
		graphPath = filepath.Join(dir, "fetch-escalation.graphula.json")
		if err := os.WriteFile(graphPath, graphJSON, 0o600); err != nil {
			return Decision{}, fmt.Errorf("fetch escalation graph: %w", err)
		}
	}
	const rowID = "fetch"
	out, err := RunBatch(ctx, GateOptions{GraphPath: graphPath, Outputs: []string{"action"}}, []FeatureRow{s.FeatureRow(rowID)})
	if err != nil {
		return Decision{}, err
	}
	var doc gateBatchDoc
	if err := json.Unmarshal(out, &doc); err != nil {
		return Decision{}, fmt.Errorf("fetch escalation graph: decode result: %w", err)
	}
	for _, it := range doc.Items {
		if it.ID != rowID {
			continue
		}
		res, ok := it.Outputs["action"]
		if !ok {
			break
		}
		switch res.Status {
		case "determined":
			if !isToken(res.Sym) {
				return Decision{}, errors.New("fetch escalation graph: determined action is not a lowercase symbol such as adopt_page")
			}
			return Decision{Action: res.Sym, By: DecidedByGraph}, nil
		case "unresolved":
			if res.Missing != "" && !isToken(res.Missing) {
				return Decision{}, errors.New("fetch escalation graph: the missing input is not named by a lowercase symbol")
			}
			return Decision{Missing: res.Missing, By: DecidedByGraph}, nil
		default:
			return Decision{}, fmt.Errorf("fetch escalation graph: action status %q", res.Status)
		}
	}
	return Decision{}, errors.New("fetch escalation graph: no action output for the row")
}

// isToken reports whether s is a lowercase symbol of the form the shipped graph uses for an action
// or an input name: a letter, then letters, digits and underscores, 64 bytes at most. A decision
// is printed and returned as data, so nothing else from a graph's output is carried into one.
func isToken(s string) bool {
	if s == "" || len(s) > 64 || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') && c != '_' {
			return false
		}
	}
	return true
}

// CheckFetchGraph answers, before any page is requested, whether the graph the operator named can
// decide a fetch: the file is a graphula/v1 graph within the size cap, a graphula binary is
// installed, and the graph evaluates one sample situation to an action or to a named missing
// input. An operator's graph is never replaced by the built-in table, so what would fail after
// the request is found here.
func CheckFetchGraph(ctx context.Context, graphPath string) error {
	if _, err := LoadGraphSpec(graphPath); err != nil {
		return err
	}
	if _, err := FindGraphula(""); err != nil {
		return fmt.Errorf("graph %q needs a graphula binary: %w", graphPath, err)
	}
	sample := FetchSituation{Outcome: fetch.OutcomeFetched}
	if _, err := GateFetchEscalation(ctx, graphPath, nil, sample); err != nil {
		return fmt.Errorf("graph %q: %w", graphPath, err)
	}
	return nil
}

// NextStep turns a decision into the one token `tided fetch` reports as `next`. browserDrivers
// lists the browser drivers that are installed and not yet tried, in preference order ("chrome"
// is the built-in one). afterProbe says whether the probe counts were already consulted.
func NextStep(d Decision, s FetchSituation, sourceContentType string, browserDrivers []string, afterProbe bool) string {
	if !d.Resolved() {
		// The counts are what is missing. After the probe nothing more can supply them, and after
		// a browser fetch -auto has no step left that this result has not already had.
		if afterProbe || s.BrowserTried {
			return NextStop
		}
		return NextAuto
	}
	switch d.Action {
	case ActionAdoptPage:
		if s.Outcome != fetch.OutcomeFetched && s.Outcome != fetch.OutcomeUnchanged {
			// A custom graph that adopts a fetch that did not succeed is reported, never acted on.
			return NextStop
		}
		return NextDone
	case ActionEscalateBrowser:
		if len(browserDrivers) == 0 {
			return NextFixConfig
		}
		if browserDrivers[0] == "chrome" {
			return NextRender
		}
		return NextDriverPrefix + browserDrivers[0]
	case ActionAdoptFeed, ActionRunSurface:
		return NextDiscoverSurface
	case ActionRelocate:
		return NextRelocate
	case ActionBackoff:
		if reasonIn(s.Reason, fetch.ReasonRateLimited, fetch.ReasonTooEarly) {
			return NextWait
		}
		return NextRetry
	case ActionAdoptNonHTML:
		if sourceContentType == "application/pdf" {
			return NextReaderPDF
		}
		return NextReshapeRaw
	case ActionFixConfig, ActionInstallBrowser:
		return NextFixConfig
	case ActionInspectRobots:
		if s.Outcome == fetch.OutcomeFailedRetryable {
			// robots.txt answered with a server error or the network failed: a later attempt can
			// read it.
			return NextRetry
		}
		return NextStop
	case ActionStopRobots, ActionStopRefused:
		return NextStop
	case ActionKeepResult:
		switch s.Outcome {
		case fetch.OutcomeFetched, fetch.OutcomeUnchanged:
			return NextDone
		case fetch.OutcomeFailedRetryable:
			return NextRetry
		}
		return NextStop
	}
	// An action this binary does not know (a custom graph) is reported, never acted on.
	return NextStop
}
