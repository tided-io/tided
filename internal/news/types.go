// Package news maintains bounded publisher items and evidence for the keeper.
// It does not summarize, rank, assign urgency or publish messages.
package news

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strings"

	"github.com/tided-io/tided/internal/newsconf"
)

const Schema = "tided.news/v1"
const MaxSnapshotBytes = 32 << 20
const MaxBodyBytes = 2 << 20
const MaxTextBytes = 128 << 10

// Config is the limits of a news module. The type lives in the leaf package newsconf so the
// store can record it without linking this package's fetcher.
type Config = newsconf.Config

type File struct {
	Path     string
	Content  []byte
	MIMEType string
}
type Snapshot struct {
	Schema        string    `json:"schema"`
	Source        string    `json:"source"`
	Sequence      uint64    `json:"sequence"`
	PrunedThrough uint64    `json:"pruned_through"`
	Items         []Item    `json:"items"`
	Skipped       []Skipped `json:"skipped,omitempty"`
	Limits        Config    `json:"limits"`
}
type Skipped struct {
	URL    string `json:"url"`
	Reason string `json:"reason"`
}
type Item struct {
	ID             string   `json:"id"`
	PublisherID    string   `json:"publisher_id"`
	IdentityMethod string   `json:"identity_method"`
	URL            string   `json:"url"`
	Title          string   `json:"title"`
	Published      string   `json:"published,omitempty"`
	Updated        string   `json:"publisher_updated,omitempty"`
	Selected       bool     `json:"selected_this_refresh"`
	Sequence       uint64   `json:"sequence"`
	ContentSHA256  string   `json:"content_sha256"`
	Revisions      []string `json:"revisions"`
}
type Revision struct {
	Schema           string            `json:"schema"`
	ItemID           string            `json:"item_id"`
	RevisionID       string            `json:"revision_id"`
	PreviousRevision string            `json:"previous_revision,omitempty"`
	Sequence         uint64            `json:"sequence"`
	ObservedAt       string            `json:"observed_at"`
	RequestedURL     string            `json:"requested_url"`
	ObservedURL      string            `json:"observed_url"`
	CanonicalURL     string            `json:"publisher_canonical_url,omitempty"`
	Redirects        []string          `json:"redirects,omitempty"`
	Title            string            `json:"title"`
	Published        string            `json:"published,omitempty"`
	Updated          string            `json:"publisher_updated,omitempty"`
	DateSources      map[string]string `json:"date_sources,omitempty"`
	Author           string            `json:"author,omitempty"`
	Text             string            `json:"text"`
	Extractor        string            `json:"extractor"`
	ContentSHA256    string            `json:"content_sha256"`
	ArticleCapture   string            `json:"article_capture"`
	DiscoveryCapture string            `json:"discovery_capture"`
}

func digest(b []byte) string              { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
func jsonBytes(v any) []byte              { b, _ := json.MarshalIndent(v, "", "  "); return append(b, '\n') }
func webURL(raw string) (*url.URL, error) { return newsconf.WebURL(raw) }
func origin(u *url.URL) string            { return strings.ToLower(u.Scheme + "://" + u.Host) }
