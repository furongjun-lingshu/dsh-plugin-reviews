package site

import (
	"sync"
	"time"
)

const (
	pageCacheTTL     = 20 * time.Second
	pageCacheMaxSize = 256
)

type cachedPage struct {
	body      []byte
	etag      string
	epoch     uint64
	expiresAt time.Time
}

type pageCache struct {
	mu      sync.RWMutex
	entries map[string]cachedPage
}

func newPageCache() *pageCache {
	return &pageCache{entries: make(map[string]cachedPage, 32)}
}

func (c *pageCache) get(key string, epoch uint64) (cachedPage, bool) {
	c.mu.RLock()
	e, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok || e.epoch != epoch || time.Now().After(e.expiresAt) {
		return cachedPage{}, false
	}
	return e, true
}

func (c *pageCache) set(key string, body []byte, etag string, epoch uint64) {
	cp := make([]byte, len(body))
	copy(cp, body)
	c.mu.Lock()
	if len(c.entries) >= pageCacheMaxSize {
		now := time.Now()
		for k, v := range c.entries {
			if v.epoch != epoch || now.After(v.expiresAt) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= pageCacheMaxSize {
			clear(c.entries)
		}
	}
	c.entries[key] = cachedPage{
		body:      cp,
		etag:      etag,
		epoch:     epoch,
		expiresAt: time.Now().Add(pageCacheTTL),
	}
	c.mu.Unlock()
}

func isPublicCacheablePage(pattern string) bool {
	switch pattern {
	case "/", "/spec", "/plugins", "/packs", "/reviews", "/featured":
		return true
	}
	return false
}
