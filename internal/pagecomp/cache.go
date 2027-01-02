package pagecomp

import (
	"context"
	"strings"
	"sync"
)

// CacheKey uniquely identifies one structural parse in its URL/base and option context.
// Identical bytes fetched at different DocumentURLs never share resolved URLs.
type CacheKey struct {
	InputSHA256    string
	Representation string
	DocumentURL    string
	ContentType    string
	Charset        string
	OptionsDigest  string
}

type cacheEntry struct {
	key   CacheKey
	doc   Document
	bytes int
}

// CacheStats reports cache reuse counters for measurement.
type CacheStats struct {
	Hits    int
	Misses  int
	Entries int
	Bytes   int
}

// Cache is a bounded, concurrency-safe FIFO cache for pagecomp.Document results.
type Cache struct {
	mu         sync.Mutex
	maxEntries int
	maxBytes   int
	curBytes   int
	hits       int
	misses     int
	order      []CacheKey
	entries    map[CacheKey]cacheEntry
}

// NewCache creates a bounded cache. Non-positive limits default to 256 entries and 32 MiB.
func NewCache(maxEntries, maxBytes int) *Cache {
	if maxEntries <= 0 {
		maxEntries = 256
	}
	if maxBytes <= 0 {
		maxBytes = 32 << 20
	}
	return &Cache{
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		entries:    make(map[CacheKey]cacheEntry),
	}
}

// Extract returns a cached Document when the exact (input SHA-256, representation, document URL,
// content type, charset, options) key matches; otherwise it parses once and stores the result within bounds.
func (c *Cache) Extract(ctx context.Context, in Input, opts Options) (Document, bool, error) {
	opts = opts.normalized()
	rep := strings.TrimSpace(in.Representation)
	if rep == "" {
		rep = RepRawHTML
	}
	key := CacheKey{
		InputSHA256:    sha256Hex(in.Body),
		Representation: rep,
		DocumentURL:    strings.TrimSpace(in.DocumentURL),
		ContentType:    normalizeContentType(in.ContentType),
		Charset:        in.Charset,
		OptionsDigest:  opts.digest(),
	}

	c.mu.Lock()
	if ent, ok := c.entries[key]; ok {
		c.hits++
		c.mu.Unlock()
		return ent.doc, true, nil
	}
	c.misses++
	c.mu.Unlock()

	doc, err := Extract(ctx, in, opts)
	if err != nil {
		return Document{}, false, err
	}
	approxBytes := len(in.Body) + len(doc.Components)*256
	if approxBytes <= c.maxBytes {
		c.mu.Lock()
		if _, exists := c.entries[key]; !exists {
			for (len(c.order) >= c.maxEntries || c.curBytes+approxBytes > c.maxBytes) && len(c.order) > 0 {
				oldest := c.order[0]
				c.order = c.order[1:]
				if old, ok := c.entries[oldest]; ok {
					c.curBytes -= old.bytes
					delete(c.entries, oldest)
				}
			}
			c.entries[key] = cacheEntry{key: key, doc: doc, bytes: approxBytes}
			c.order = append(c.order, key)
			c.curBytes += approxBytes
		}
		c.mu.Unlock()
	}
	return doc, false, nil
}

// Stats returns a snapshot of cache hits, misses, and current occupancy.
func (c *Cache) Stats() CacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return CacheStats{
		Hits:    c.hits,
		Misses:  c.misses,
		Entries: len(c.entries),
		Bytes:   c.curBytes,
	}
}
