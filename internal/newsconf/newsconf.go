// Package newsconf holds the limits of a news module: the part of the news feature the store and
// the manifest record. It imports nothing that opens a socket or starts a process, so a package
// that only stores and reads modules does not link the news fetcher (DR-012).
package newsconf

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/tided-io/tided/internal/weburl"
)

// Config is the [module.news] table of a manifest and the news member of a stored module.
type Config struct {
	MaxItems         int      `json:"max_items,omitempty" toml:"max_items"`
	MaxRetainedItems int      `json:"max_retained_items,omitempty" toml:"max_retained_items"`
	MaxRevisions     int      `json:"max_revisions,omitempty" toml:"max_revisions"`
	AllowedOrigins   []string `json:"allowed_origins,omitempty" toml:"allowed_origins"`
	ArticleSelector  string   `json:"article_selector,omitempty" toml:"article_selector"`
	MinInterval      string   `json:"min_interval,omitempty" toml:"min_interval"`
}

func (c Config) Defaults() Config {
	if c.MaxItems == 0 {
		c.MaxItems = 5
	}
	if c.MaxRetainedItems == 0 {
		c.MaxRetainedItems = 20
	}
	if c.MaxRevisions == 0 {
		c.MaxRevisions = 3
	}
	if c.MinInterval == "" {
		c.MinInterval = "1s"
	}
	return c
}

func (c Config) Validate(source string) error {
	c = c.Defaults()
	if _, err := WebURL(source); err != nil {
		return err
	}
	if c.MaxItems < 1 || c.MaxItems > 25 || c.MaxRetainedItems < c.MaxItems || c.MaxRetainedItems > 100 || c.MaxRevisions < 1 || c.MaxRevisions > 10 {
		return fmt.Errorf("news limits: max_items 1..25, max_retained_items max_items..100, max_revisions 1..10")
	}
	d, err := time.ParseDuration(c.MinInterval)
	if err != nil || d < time.Millisecond || d > time.Minute {
		return fmt.Errorf("news min_interval must be 1ms..1m")
	}
	if s := c.ArticleSelector; s != "" && s != "article" && s != "main" && (!strings.HasPrefix(s, "#") || len(s) < 2 || strings.ContainsAny(s, " \t\r\n")) {
		return fmt.Errorf("news article_selector must be article, main or #element-id")
	}
	for _, raw := range c.AllowedOrigins {
		u, err := WebURL(raw)
		if err != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
			return fmt.Errorf("news allowed_origins needs exact http(s) origins")
		}
	}
	return nil
}

// WebURL parses a news source or origin: an absolute http(s) URL without credentials. It is read
// by the keeper's one rule for a web address (internal/weburl), so the path the robots.txt verdict
// is taken on is the path that is requested: "/open/../private/feed" is "/private/feed". The
// fragment is dropped.
func WebURL(raw string) (*url.URL, error) {
	u, err := weburl.Parse(raw)
	if err != nil || u.Opaque != "" {
		return nil, fmt.Errorf("news source must be an absolute http(s) URL without credentials")
	}
	u.Fragment = ""
	return u, nil
}
