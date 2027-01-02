// Package webdate reads the dates the web writes, and tells a date a source gives its content from
// the clock of a server.
package webdate

import (
	"strings"
	"time"
)

// The bases a source date can have (DR-007), as the envelope contract lists them.
const (
	LastModified = "last-modified" // the Last-Modified header of the response
	FeedUpdated  = "feed-updated"  // the date a feed gives itself
	ItemMax      = "item-max"      // the newest date of a feed's entries
	ReaderMeta   = "reader-meta"   // what a file says about itself, as its reader found it
)

// KnownBasis reports whether the envelope contract lists basis as the ground of a date.
func KnownBasis(basis string) bool {
	switch basis {
	case LastModified, FeedUpdated, ItemMax, ReaderMeta, "path-max", "sitemap-lastmod", "pdf_mod_date", "pdf_creation_date":
		return true
	}
	return false
}

// layouts are the forms of RFC 3339 and of its W3C profile, which Atom and site maps use, and those
// of RFC 822 and the mail standards after it, which RSS uses, without their day of the week.
var layouts = []string{
	time.RFC3339,
	"2006-01-02T15:04Z07:00",
	"2006-01-02T15:04:05Z0700",
	time.DateOnly,
	"2 Jan 2006 15:04:05 -0700",
	"2 Jan 2006 15:04 -0700",
	"2 Jan 06 15:04:05 -0700",
	"2 Jan 06 15:04 -0700",
}

// zones are the zone names the mail standards give an offset to, and those feeds write in Europe,
// East Asia and the Pacific. CST is the American zone, as in mail, and BST the British summer time.
// IST stands for an Indian, an Irish and an Israeli zone and is left out.
var zones = map[string]string{
	"EST": "-0500", "EDT": "-0400",
	"CST": "-0600", "CDT": "-0500",
	"MST": "-0700", "MDT": "-0600",
	"PST": "-0800", "PDT": "-0700",

	"WET": "+0000", "WEST": "+0100", "BST": "+0100",
	"CET": "+0100", "CEST": "+0200", "MEZ": "+0100", "MESZ": "+0200",
	"EET": "+0200", "EEST": "+0300", "MSK": "+0300",
	"HKT": "+0800", "SGT": "+0800", "JST": "+0900", "KST": "+0900",
	"AEST": "+1000", "AEDT": "+1100", "NZST": "+1200", "NZDT": "+1300",
}

// Parse returns the instant a date in a feed or a site map names, in UTC. A zone name that is not
// known is read as UTC, as RFC 5322 has it. A time without a zone names no instant.
func Parse(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if _, rest, ok := strings.Cut(s, ","); ok {
		s = strings.TrimSpace(rest)
	}
	if i := strings.LastIndexAny(s, " \t"); i >= 0 {
		if name := strings.ToUpper(s[i+1:]); strings.Trim(name, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") == "" {
			offset, ok := zones[name]
			if !ok {
				offset = "+0000"
			}
			s = s[:i+1] + offset
		}
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// earliest is older than any document of the web. A date before it is a clock that was never set.
var earliest = time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC)

// settled is how much older than the answer a date has to be. A server that builds a page for each
// request dates it to that moment, and building it takes a while.
const settled = 10 * time.Second

// Plausible reports whether t can be the date of something that was answered at that time. One that
// lies ahead is a mistake, and one of the same moment says when the answer was made.
func Plausible(t, answered time.Time) bool {
	return !t.Before(earliest) && answered.Sub(t) >= settled
}
