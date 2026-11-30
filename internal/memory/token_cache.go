package memory

import (
	"crypto/sha256"
	"sync"
	"time"
)

// tokenCacheTTL bounds how long a remembered token skips the database. Revokes
// and review-grant changes made by this process take effect at once; the TTL
// only limits staleness if another process changes the token tables.
const tokenCacheTTL = 30 * time.Second

// tokenLookupDone, when set, runs after a token lookup's query and before its
// answer is cached. Tests set it to commit a change in that window; it is
// always nil in the product.
var tokenLookupDone func()

// tokenCache remembers active device tokens by SHA-256 digest, never raw,
// with their device and, once looked up, their review grant. Unknown and
// revoked tokens are not remembered, so they always reach the database.
// Revoking a token or changing its review grant clears the cache and advances
// the generation before returning; a lookup that began before then cannot
// store its result, so the change applies to the device's very next request.
// A nil cache, as in read-only tools, remembers nothing.
type tokenCache struct {
	mu      sync.Mutex
	gen     uint64
	devices map[[sha256.Size]byte]cachedToken
}

type cachedToken struct {
	device string
	// review is meaningful only when reviewKnown; a device-only lookup
	// leaves it unknown.
	review, reviewKnown bool
	expires             time.Time
}

func (c *tokenCache) get(hash [sha256.Size]byte) (cachedToken, bool) {
	if c == nil {
		return cachedToken{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.devices[hash]
	if !ok || time.Now().After(entry.expires) {
		return cachedToken{}, false
	}
	return entry, true
}

func (c *tokenCache) generation() uint64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gen
}

func (c *tokenCache) put(hash [sha256.Size]byte, entry cachedToken, generation uint64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != c.gen {
		return
	}
	// Paired devices are few; a full cache means unexpected churn, so start over.
	if c.devices == nil || len(c.devices) >= 1024 {
		c.devices = map[[sha256.Size]byte]cachedToken{}
	}
	entry.expires = time.Now().Add(tokenCacheTTL)
	c.devices[hash] = entry
}

func (c *tokenCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.devices = nil
}
