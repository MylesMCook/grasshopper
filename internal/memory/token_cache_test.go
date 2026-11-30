package memory

import (
	"context"
	"crypto/sha256"
	"path/filepath"
	"testing"
	"time"
)

// A device token already found valid authenticates without waiting for the
// database, so a burst from one client cannot stall other clients' sign-in or
// connection check. Granting or removing review, and revoking, still take
// effect on the very next lookup.
func TestValidTokenAnswersWhileDatabaseBusyAndChangesAreImmediate(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "memory.db")
	if err := CreateEmpty(path); err != nil {
		t.Fatal(err)
	}
	w, err := OpenWritableExisting(path, "test-model", 2)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.EnsureClientTokenSchema(ctx); err != nil {
		t.Fatal(err)
	}
	token := "synthetic-busy-token-0123456789-abcdef"
	issued, err := w.AddClientToken(ctx, "test-laptop", sha256.Sum256([]byte(token)))
	if err != nil {
		t.Fatal(err)
	}
	review := func(want bool) {
		t.Helper()
		if device, granted, err := w.ClientTokenReview(ctx, token); err != nil || device != "test-laptop" || granted != want {
			t.Fatalf("review lookup: %q %v %v, want review %v", device, granted, err, want)
		}
	}
	review(false)
	if changed, err := w.SetClientTokenReview(ctx, issued.ID, true); err != nil || !changed {
		t.Fatalf("grant review: %v %v", changed, err)
	}
	review(true)
	// Hold every database connection, as a burst of slow reads would.
	held, err := w.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	busy, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	valid, validErr := w.ClientTokenValid(busy, token)
	device, deviceErr := w.ClientTokenDevice(busy, token)
	reviewDevice, granted, reviewErr := w.ClientTokenReview(busy, token)
	held.Close()
	if validErr != nil || !valid || deviceErr != nil || device != "test-laptop" || reviewErr != nil || reviewDevice != "test-laptop" || !granted {
		t.Fatalf("valid token waited for a busy database: valid=%v %v device=%q %v review=%q %v %v", valid, validErr, device, deviceErr, reviewDevice, granted, reviewErr)
	}
	if changed, err := w.SetClientTokenReview(ctx, issued.ID, false); err != nil || !changed {
		t.Fatalf("remove review: %v %v", changed, err)
	}
	review(false)
	if changed, err := w.RevokeClientToken(ctx, issued.ID); err != nil || !changed {
		t.Fatalf("revoke: %v %v", changed, err)
	}
	if valid, err := w.ClientTokenValid(ctx, token); err != nil || valid {
		t.Fatalf("revoked token still valid: %v %v", valid, err)
	}
	if device, err := w.ClientTokenDevice(ctx, token); err != nil || device != "" {
		t.Fatalf("revoked token still names a device: %q %v", device, err)
	}
	if device, granted, err := w.ClientTokenReview(ctx, token); err != nil || device != "" || granted {
		t.Fatalf("revoked token still reviews: %q %v %v", device, granted, err)
	}
}

// A lookup that read the token before a revoke committed must not put it back
// into the cache afterwards.
func TestRevokeWinsOverALookupInProgress(t *testing.T) {
	cache := &tokenCache{}
	hash := sha256.Sum256([]byte("synthetic-race-token-0123456789-abcdef"))
	started := cache.generation() // the lookup begins and reads an active row
	cache.clear()                 // the revoke commits and clears
	cache.put(hash, cachedToken{device: "test-laptop"}, started)
	if entry, ok := cache.get(hash); ok {
		t.Fatalf("a lookup from before the revoke restored the token for %q", entry.device)
	}
	cache.put(hash, cachedToken{device: "test-laptop"}, cache.generation())
	if entry, ok := cache.get(hash); !ok || entry.device != "test-laptop" {
		t.Fatalf("a lookup after the revoke was not remembered: %+v %v", entry, ok)
	}
}
