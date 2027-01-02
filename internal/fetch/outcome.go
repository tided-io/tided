package fetch

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"

	"github.com/tided-io/tided/internal/netguard"
	"github.com/tided-io/tided/internal/pagecomp"
	"github.com/tided-io/tided/internal/webdate"
)

// Outcomes a worker response can carry (docs/design/typed-fetch-results.md §3.2).
const (
	OutcomeFetched         = "fetched"
	OutcomeUnchanged       = "unchanged"
	OutcomeIncomplete      = "incomplete"
	OutcomeFailedRetryable = "failed_retryable"
	OutcomeFailedPermanent = "failed_permanent"
	OutcomeFailedConfig    = "failed_config"
)

// Reasons a worker response can carry (docs/design/typed-fetch-results.md §3.3).
const (
	ReasonAuthRequired     = "auth_required"
	ReasonForbidden        = "forbidden"
	ReasonNotFound         = "not_found"
	ReasonGone             = "gone"
	ReasonLegalBlock       = "legal_block"
	ReasonHTTPClientError  = "http_client_error"
	ReasonTimeout          = "timeout"
	ReasonTooEarly         = "too_early"
	ReasonRateLimited      = "rate_limited"
	ReasonServerError      = "server_error"
	ReasonDNSFailure       = "dns_failure"
	ReasonConnectionFailed = "connection_failed"
	ReasonTLSFailure       = "tls_failure"
	ReasonRobotsDisallow   = "robots_disallow"
	ReasonRobotsUnreach    = "robots_unreachable"
	ReasonCrawlDelay       = "crawl_delay_over_limit"
	ReasonRedirectRefused  = "redirect_refused"
	ReasonBlockedHost      = "blocked_host"
	ReasonTooLarge         = "too_large"
	ReasonNoBrowser        = "no_browser"
	ReasonDriverMissing    = "driver_unavailable"
	ReasonInvalidRequest   = "invalid_request"
	ReasonRenderFailed     = "render_failed"
	ReasonThinShell        = "thin_spa_shell"
	ReasonEmptyBody        = "empty_body"
	ReasonContentMismatch  = "content_type_mismatch"
	ReasonBelowMinBytes    = "below_min_bytes"
	ReasonUnclassified     = "unclassified"
)

// Thin-shell thresholds, shared with `tided discover` (diagnosis.thin_spa_shell).
const (
	ThinShellMaxVisibleBytes = 400
	ThinShellMaxLinks        = 2
)

// IsFailure reports whether outcome is one of the three failed classes.
func IsFailure(outcome string) bool {
	switch outcome {
	case OutcomeFailedRetryable, OutcomeFailedPermanent, OutcomeFailedConfig:
		return true
	}
	return false
}

func knownOutcome(outcome string) bool {
	switch outcome {
	case OutcomeFetched, OutcomeUnchanged, OutcomeIncomplete,
		OutcomeFailedRetryable, OutcomeFailedPermanent, OutcomeFailedConfig:
		return true
	}
	return false
}

// Reasons is the closed reason vocabulary, in the order of typed-fetch-results.md §3.3.
var Reasons = []string{
	ReasonAuthRequired, ReasonForbidden, ReasonNotFound, ReasonGone, ReasonLegalBlock,
	ReasonHTTPClientError, ReasonTimeout, ReasonTooEarly, ReasonRateLimited, ReasonServerError,
	ReasonDNSFailure, ReasonConnectionFailed, ReasonTLSFailure, ReasonRobotsDisallow,
	ReasonRobotsUnreach, ReasonCrawlDelay, ReasonRedirectRefused, ReasonBlockedHost, ReasonTooLarge,
	ReasonNoBrowser, ReasonDriverMissing, ReasonInvalidRequest, ReasonRenderFailed, ReasonThinShell,
	ReasonEmptyBody, ReasonContentMismatch, ReasonBelowMinBytes, ReasonUnclassified,
}

func knownReason(reason string) bool {
	for _, r := range Reasons {
		if r == reason {
			return true
		}
	}
	return false
}

// normalizeResponse holds a decoded worker response to the closed vocabulary before the keeper
// acts on it: a failure outcome always carries error text, and an outcome or reason outside the
// set is dropped so the keeper classifies the response from what it can see. A date of the source
// stays only with its basis, and only when it can be true (DR-007).
func normalizeResponse(resp WorkerResponse) WorkerResponse {
	if resp.Error == "" && IsFailure(resp.Outcome) {
		resp.Error = "fetcher reported " + resp.Outcome + " without an error message"
	}
	if resp.Outcome != "" && !knownOutcome(resp.Outcome) {
		resp.Outcome, resp.Reason = "", ""
	}
	if resp.Reason != "" && !knownReason(resp.Reason) {
		resp.Reason = ReasonUnclassified
	}
	if resp.Error == "" && resp.Outcome != OutcomeIncomplete {
		resp.Reason = ""
	}
	if t, err := time.Parse(time.RFC3339, resp.SourceAsOf); err != nil || !webdate.KnownBasis(resp.SourceAsOfBasis) || !webdate.Plausible(t, time.Now()) {
		resp.SourceAsOf, resp.SourceAsOfBasis = "", ""
	}
	return resp
}

// FetchError is a failed fetch as data. Callers read it with errors.As; the message is the same
// text the fetcher has always returned.
type FetchError struct {
	Class       string // OutcomeFailedRetryable, OutcomeFailedPermanent or OutcomeFailedConfig
	Reason      string
	Status      int // HTTP status of the final response, 0 when none was observed
	RetryAfterS int // seconds from Retry-After, 0 when absent
	Err         error
}

func (e *FetchError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *FetchError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// failed wraps err as a typed failure. An err that already carries a FetchError is returned as
// is, so the first, most specific classification wins.
func failed(class, reason string, status int, err error) error {
	if err == nil {
		return nil
	}
	var fe *FetchError
	if errors.As(err, &fe) {
		return err
	}
	return &FetchError{Class: class, Reason: reason, Status: status, Err: err}
}

func failedConfig(reason string, err error) error {
	return failed(OutcomeFailedConfig, reason, 0, err)
}

// StatusClass maps a non-2xx HTTP status to its outcome class and reason.
func StatusClass(status int) (class, reason string) {
	switch status {
	case http.StatusUnauthorized, http.StatusProxyAuthRequired:
		return OutcomeFailedPermanent, ReasonAuthRequired
	case http.StatusForbidden:
		return OutcomeFailedPermanent, ReasonForbidden
	case http.StatusNotFound:
		return OutcomeFailedPermanent, ReasonNotFound
	case http.StatusGone:
		return OutcomeFailedPermanent, ReasonGone
	case http.StatusUnavailableForLegalReasons:
		return OutcomeFailedPermanent, ReasonLegalBlock
	case http.StatusRequestTimeout:
		return OutcomeFailedRetryable, ReasonTimeout
	case http.StatusTooEarly:
		return OutcomeFailedRetryable, ReasonTooEarly
	case http.StatusTooManyRequests:
		return OutcomeFailedRetryable, ReasonRateLimited
	}
	switch {
	case status >= 500 && status <= 599:
		return OutcomeFailedRetryable, ReasonServerError
	case status >= 400 && status <= 499:
		return OutcomeFailedPermanent, ReasonHTTPClientError
	}
	return OutcomeFailedRetryable, ReasonUnclassified
}

// statusError types a non-2xx final response, reading Retry-After where the status defines it.
func statusError(status int, hdr http.Header, now time.Time, err error) error {
	class, reason := StatusClass(status)
	fe := &FetchError{Class: class, Reason: reason, Status: status, Err: err}
	if hdr != nil && (status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable) {
		fe.RetryAfterS = parseRetryAfter(hdr.Get("Retry-After"), now)
	}
	return fe
}

// maxRetryAfterS bounds a server-supplied Retry-After to one day.
const maxRetryAfterS = 24 * 60 * 60

// parseRetryAfter reads a Retry-After value (delta-seconds or an HTTP date, RFC 9110 §10.2.3) as
// whole seconds from now. A date is rounded up: a request a moment before it is refused again.
func parseRetryAfter(raw string, now time.Time) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	secs := 0
	if n, err := strconv.Atoi(raw); err == nil {
		secs = n
	} else if t, err := http.ParseTime(raw); err == nil {
		secs = int((t.Sub(now) + time.Second - 1) / time.Second)
	}
	if secs < 0 {
		return 0
	}
	if secs > maxRetryAfterS {
		return maxRetryAfterS
	}
	return secs
}

// robotsFailure types an error from fetching robots.txt itself. A transport failure keeps its own
// reason (the page would fail the same way); an HTTP answer is robots_unreachable.
func robotsFailure(status int, err error) error {
	if err == nil {
		return nil
	}
	var fe *FetchError
	if errors.As(err, &fe) {
		return err
	}
	if status == 0 {
		class, reason, _, _ := ClassifyError(err)
		if reason != ReasonUnclassified {
			return &FetchError{Class: class, Reason: reason, Err: err}
		}
		return &FetchError{Class: OutcomeFailedRetryable, Reason: ReasonRobotsUnreach, Err: err}
	}
	class := OutcomeFailedRetryable
	if status >= 400 && status <= 499 {
		class = OutcomeFailedPermanent
	}
	return &FetchError{Class: class, Reason: ReasonRobotsUnreach, Status: status, Err: err}
}

// ClassifyError reads err as a typed failure. Typed fetch errors answer directly; otherwise the
// Go error types say what failed. Anything unrecognised is retryable and unclassified, so an
// unknown failure is never promoted to permanent.
func ClassifyError(err error) (class, reason string, status, retryAfterS int) {
	if err == nil {
		return "", "", 0, 0
	}
	var fe *FetchError
	if errors.As(err, &fe) && fe != nil {
		class, reason = fe.Class, fe.Reason
		if !IsFailure(class) {
			class = OutcomeFailedRetryable
		}
		if reason == "" {
			reason = ReasonUnclassified
		}
		return class, reason, fe.Status, fe.RetryAfterS
	}
	if errors.Is(err, ErrNoBrowser) {
		return OutcomeFailedConfig, ReasonNoBrowser, 0, 0
	}
	var blocked *netguard.BlockedError
	if errors.As(err, &blocked) {
		return OutcomeFailedConfig, ReasonBlockedHost, 0, 0
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return OutcomeFailedRetryable, ReasonTimeout, 0, 0
	}
	var certErr *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	var invalidCert x509.CertificateInvalidError
	if errors.As(err, &certErr) || errors.As(err, &unknownAuthority) || errors.As(err, &hostnameErr) || errors.As(err, &invalidCert) {
		return OutcomeFailedPermanent, ReasonTLSFailure, 0, 0
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return OutcomeFailedRetryable, ReasonDNSFailure, 0, 0
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return OutcomeFailedRetryable, ReasonTimeout, 0, 0
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return OutcomeFailedRetryable, ReasonConnectionFailed, 0, 0
	}
	return OutcomeFailedRetryable, ReasonUnclassified, 0, 0
}

// failResponse builds the worker response for a failed fetch.
func failResponse(err error) WorkerResponse {
	class, reason, status, retryAfter := ClassifyError(err)
	return WorkerResponse{
		Error:       err.Error(),
		Outcome:     class,
		Reason:      reason,
		Status:      status,
		RetryAfterS: retryAfter,
	}
}

// configFailure builds the worker response for a request the worker rejects before fetching.
func configFailure(reason, msg string) WorkerResponse {
	return WorkerResponse{Error: msg, Outcome: OutcomeFailedConfig, Reason: reason}
}

// ErrorFromResponse turns a failed worker response into a *FetchError on the keeper side. A
// response with no outcome from the closed set is classified by its HTTP status when it reports
// one; with error text alone it is retryable and unclassified.
func ErrorFromResponse(resp WorkerResponse) error {
	if resp.Error == "" {
		return nil
	}
	resp = normalizeResponse(resp)
	class, reason := resp.Outcome, resp.Reason
	if !IsFailure(class) {
		// No usable outcome: a reported HTTP status still says what happened; text alone does not.
		class, reason = OutcomeFailedRetryable, ReasonUnclassified
		if resp.Status >= 300 && resp.Status <= 599 {
			class, reason = StatusClass(resp.Status)
		}
	}
	if reason == "" {
		reason = ReasonUnclassified
	}
	retryAfter := resp.RetryAfterS
	if retryAfter < 0 {
		retryAfter = 0
	}
	if retryAfter > maxRetryAfterS {
		retryAfter = maxRetryAfterS
	}
	return &FetchError{
		Class:       class,
		Reason:      reason,
		Status:      resp.Status,
		RetryAfterS: retryAfter,
		Err:         errors.New(resp.Error),
	}
}

// Signals are counts the worker took from a single-document response
// (docs/design/typed-fetch-results.md §3.4).
type Signals struct {
	SourceContentType string       `json:"source_content_type,omitempty"`
	HTML              *HTMLSignals `json:"html,omitempty"`
}

// HTMLSignals are structural counts over an HTML document. ScriptCount counts the scripts a
// browser runs; data blocks and scripts of a type no browser runs are left out.
type HTMLSignals struct {
	VisibleTextBytes int `json:"visible_text_bytes"`
	LinkCount        int `json:"link_count"`
	ScriptCount      int `json:"script_count"`
}

// isHTMLType reports whether a normalised content type is parsed as an HTML document.
func isHTMLType(ct string) bool {
	return ct == "text/html" || ct == "application/xhtml+xml"
}

// readableAsPage reports whether a page-like shape can use a response of this content type: an
// untyped body, any text type, or a JSON or XML document. Anything else is bytes a reader or
// shape = "raw" should take.
func readableAsPage(ct string) bool {
	switch {
	case ct == "", strings.HasPrefix(ct, "text/"):
		return true
	case ct == "application/json", ct == "application/xml", ct == "application/xhtml+xml", ct == "application/javascript":
		return true
	case strings.HasSuffix(ct, "+json"), strings.HasSuffix(ct, "+xml"):
		return true
	}
	return false
}

// normalizeMediaType lowercases a content type and drops its parameters.
func normalizeMediaType(ct string) string {
	if i := strings.Index(ct, ";"); i >= 0 {
		ct = ct[:i]
	}
	return strings.ToLower(strings.TrimSpace(ct))
}

// CountHTML takes the structural counts for one HTML document in a single tokenizer pass. What a
// <template> holds is no part of the page, and is not counted.
func CountHTML(body []byte) HTMLSignals {
	return countHTML(string(body), HTMLToText(string(body)))
}

// countHTML is CountHTML for a document whose visible text is known.
func countHTML(body, text string) HTMLSignals {
	sig := HTMLSignals{VisibleTextBytes: len(strings.TrimSpace(text))}
	z := html.NewTokenizer(strings.NewReader(body))
	templates := 0 // how many are open
	for {
		switch z.Next() {
		case html.ErrorToken:
			return sig
		case html.EndTagToken:
			if name, _ := z.TagName(); string(name) == "template" && templates > 0 {
				templates--
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			if string(name) == "template" {
				templates++
			}
			if templates > 0 {
				continue
			}
			switch string(name) {
			case "script":
				// Only a script a browser runs can still build the page. A data block (JSON-LD and
				// the like) is content the document already holds.
				typ := ""
				for hasAttr {
					var key, val []byte
					key, val, hasAttr = z.TagAttr()
					if string(key) == "type" {
						typ = string(val)
						break
					}
				}
				if pagecomp.ScriptKind(typ) == "javascript" {
					sig.ScriptCount++
				}
			case "a":
				for hasAttr {
					var key, val []byte
					key, val, hasAttr = z.TagAttr()
					if string(key) == "href" && len(strings.TrimSpace(string(val))) > 0 {
						sig.LinkCount++
						break
					}
				}
			}
		}
	}
}

// IsThinShell reports whether counts describe an unrendered script shell: little visible text, few
// links and at least one script a browser runs.
func (s HTMLSignals) IsThinShell() bool {
	return s.VisibleTextBytes < ThinShellMaxVisibleBytes && s.LinkCount <= ThinShellMaxLinks && s.ScriptCount >= 1
}

// observe builds the signals for a single-document response.
func observe(body []byte, contentType string) *Signals {
	sig := &Signals{SourceContentType: normalizeMediaType(contentType)}
	if IsHTMLDocument(contentType, body) {
		counts := CountHTML(body)
		sig.HTML = &counts
	}
	return sig
}

// IsHTMLDocument reports whether a response is an HTML document: by its media type, or by how its
// body starts when the source sent no type.
func IsHTMLDocument(contentType string, body []byte) bool {
	ct := normalizeMediaType(contentType)
	return isHTMLType(ct) || (ct == "" && looksLikeHTML(body))
}

// looksLikeHTML reports whether an untyped body starts with an HTML document or element.
func looksLikeHTML(body []byte) bool {
	head := body
	if len(head) > 512 {
		head = head[:512]
	}
	return strings.HasPrefix(http.DetectContentType(head), "text/html")
}

// IsThinShellDocument reports whether body is an HTML document that reads as an unrendered script
// shell. It is the check `tided agent hook` makes on the output of another program's fetch.
func IsThinShellDocument(body []byte) bool {
	return looksLikeHTML(body) && CountHTML(body).IsThinShell()
}

// PageLikeShape reports whether a shape reads its source as a document a browser could render:
// the default, "page", "components" and "links".
func PageLikeShape(shape string) bool {
	return shape == "" || shape == "page" || shape == "components" || shape == "links"
}

// assess sets outcome and reason on a successful single-document response from its signals.
// contentBytes is the shaped content's length without surrounding whitespace.
func assess(resp *WorkerResponse, shape string, rendered bool, contentBytes int) {
	resp.Outcome = OutcomeFetched
	sig := resp.Signals
	pageLike := PageLikeShape(shape)
	switch {
	case pageLike && sig != nil && sig.HTML != nil && !rendered && sig.HTML.IsThinShell():
		// Checked before emptiness: a script shell usually shapes to nothing, and the shell is
		// the fact a caller can act on.
		resp.Outcome, resp.Reason = OutcomeIncomplete, ReasonThinShell
	case contentBytes == 0:
		resp.Outcome, resp.Reason = OutcomeIncomplete, ReasonEmptyBody
	case pageLike && sig != nil && sig.HTML == nil && !readableAsPage(sig.SourceContentType):
		resp.Outcome, resp.Reason = OutcomeIncomplete, ReasonContentMismatch
	}
}
