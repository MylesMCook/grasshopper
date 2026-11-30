package service

import (
	"crypto/sha256"
	"net/http"
	"strings"
	"sync"
	"time"
)

// bearerInFlight caps the requests one bearer credential may have open on MCP
// and the owner API at once. The cap is per connection, not per agent: every
// agent on a machine shares that machine's credential, so it must leave room
// for several chats at once. Every read and write shares one database
// connection; without a cap, one client fanning out hundreds of calls queues
// ahead of every other device. A request over the cap waits up to bearerWait
// for a slot, then gets 429 with Retry-After. The wait outlasts the model's
// inference timeout (5 s by default, including the wait for the model), so a
// quick call queued behind searches waiting on the model is served rather
// than refused, yet leaves a client's 15 s attempt room to finish a write
// after waiting. Tests shorten the wait.
var (
	bearerInFlight = 8
	bearerWait     = 6 * time.Second
)

// bearerSlots counts open requests per bearer, keyed by the credential's
// SHA-256 digest so raw tokens are never held. A key lives only while it has
// requests open or waiting, so the map stays as small as current traffic.
type bearerSlots struct {
	mu   sync.Mutex
	keys map[[sha256.Size]byte]*bearerSlot
}

type bearerSlot struct {
	open  chan struct{}
	users int
}

// limit applies the per-bearer cap to MCP and owner-API requests that carry a
// bearer, before authentication, so a burst cannot flood the credential
// lookup either. Browser sessions, which carry no bearer, pass through, and
// owner sign-in is never limited: it has its own attempt limit.
func (b *bearerSlots) limit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provided, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || provided == "" || r.URL.Path == "/visualizer/api/session" ||
			(r.URL.Path != "/mcp" && !strings.HasPrefix(r.URL.Path, "/visualizer/api/")) {
			next.ServeHTTP(w, r)
			return
		}
		key := sha256.Sum256([]byte(provided))
		b.mu.Lock()
		slot := b.keys[key]
		if slot == nil {
			slot = &bearerSlot{open: make(chan struct{}, bearerInFlight)}
			b.keys[key] = slot
		}
		slot.users++
		b.mu.Unlock()
		defer func() {
			b.mu.Lock()
			if slot.users--; slot.users == 0 {
				delete(b.keys, key)
			}
			b.mu.Unlock()
		}()
		timer := time.NewTimer(bearerWait)
		defer timer.Stop()
		select {
		case slot.open <- struct{}{}:
		case <-timer.C:
			w.Header().Set("Retry-After", "1")
			http.Error(w, "Too many requests from this connection at once. Every agent on a machine shares its connection; retry after a second.", http.StatusTooManyRequests)
			return
		case <-r.Context().Done():
			return
		}
		defer func() { <-slot.open }()
		next.ServeHTTP(w, r)
	})
}
