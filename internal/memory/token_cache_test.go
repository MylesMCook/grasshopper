package memory

import (
	"context"
	"crypto/sha256"
	"database/sql"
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
	// Hold every read and write connection, as a burst of slow requests would.
	var held []*sql.Conn
	pools := []*sql.DB{w.db}
	for range readConnections {
		pools = append(pools, w.Reader.db)
	}
	for _, db := range pools {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, conn)
	}
	busy, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	valid, validErr := w.ClientTokenValid(busy, token)
	device, deviceErr := w.ClientTokenDevice(busy, token)
	reviewDevice, granted, reviewErr := w.ClientTokenReview(busy, token)
	for _, conn := range held {
		conn.Close()
	}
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

// A lookup that read a token before a revoke or a review change committed
// answers from what it read, but must not remember that answer: the device's
// next request sees the change. Each change runs between a real lookup's
// query and its caching.
func TestChangesDuringALookupAreNotCached(t *testing.T) {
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
	t.Cleanup(func() { tokenLookupDone = nil })
	during := func(change func()) {
		tokenLookupDone = func() {
			tokenLookupDone = nil
			change()
		}
	}
	add := func(token string) int64 {
		issued, err := w.AddClientToken(ctx, "test-laptop", sha256.Sum256([]byte(token)))
		if err != nil {
			t.Fatal(err)
		}
		return issued.ID
	}
	revoke := func(id int64) func() {
		return func() {
			if changed, err := w.RevokeClientToken(ctx, id); err != nil || !changed {
				t.Fatalf("revoke: %v %v", changed, err)
			}
		}
	}
	setReview := func(id int64, on bool) func() {
		return func() {
			if changed, err := w.SetClientTokenReview(ctx, id, on); err != nil || !changed {
				t.Fatalf("review %v: %v %v", on, changed, err)
			}
		}
	}

	deviceToken := "synthetic-device-race-token-0123456789"
	id := add(deviceToken)
	during(revoke(id))
	if device, err := w.ClientTokenDevice(ctx, deviceToken); err != nil || device != "test-laptop" {
		t.Fatalf("lookup in progress: %q %v", device, err)
	}
	if tokenLookupDone != nil {
		t.Fatal("the revoke did not run during the lookup")
	}
	if device, err := w.ClientTokenDevice(ctx, deviceToken); err != nil || device != "" {
		t.Fatalf("a revoke during ClientTokenDevice was cached: %q %v", device, err)
	}

	reviewToken := "synthetic-review-race-token-0123456789"
	id = add(reviewToken)
	setReview(id, true)()
	during(setReview(id, false))
	if _, granted, err := w.ClientTokenReview(ctx, reviewToken); err != nil || !granted {
		t.Fatalf("lookup in progress: %v %v", granted, err)
	}
	if tokenLookupDone != nil {
		t.Fatal("the review change did not run during the lookup")
	}
	if device, granted, err := w.ClientTokenReview(ctx, reviewToken); err != nil || device != "test-laptop" || granted {
		t.Fatalf("removing review during ClientTokenReview was cached: %q %v %v", device, granted, err)
	}
	revokedReviewer := "synthetic-revoked-reviewer-token-0123456789"
	id = add(revokedReviewer)
	setReview(id, true)()
	during(revoke(id))
	if device, granted, err := w.ClientTokenReview(ctx, revokedReviewer); err != nil || device != "test-laptop" || !granted {
		t.Fatalf("lookup in progress: %q %v %v", device, granted, err)
	}
	if tokenLookupDone != nil {
		t.Fatal("the revoke did not run during the lookup")
	}
	if device, granted, err := w.ClientTokenReview(ctx, revokedReviewer); err != nil || device != "" || granted {
		t.Fatalf("a revoke during ClientTokenReview was cached: %q %v %v", device, granted, err)
	}
}
