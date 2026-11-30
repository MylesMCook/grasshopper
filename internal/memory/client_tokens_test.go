package memory

import (
	"context"
	"crypto/sha256"
	"path/filepath"
	"testing"
	"time"
)

func TestClientTokensUpgradeBackupAndRevocation(t *testing.T) {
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
	// A pre-pairing database keeps its records and gains only the auth table.
	if _, err := w.db.Exec(`DROP TABLE client_tokens`); err != nil {
		t.Fatal(err)
	}
	if err := w.EnsureClientTokenSchema(ctx); err != nil {
		t.Fatal(err)
	}
	token := "synthetic-device-token-0123456789-abcdef"
	issued, err := w.AddClientToken(ctx, "test-laptop", sha256.Sum256([]byte(token)))
	if err != nil || issued.ID < 1 || issued.Device != "test-laptop" {
		t.Fatalf("issue token: %+v %v", issued, err)
	}
	if valid, err := w.ClientTokenValid(ctx, token); err != nil || !valid {
		t.Fatalf("issued token rejected: %v %v", valid, err)
	}
	if valid, err := w.ClientTokenValid(ctx, "wrong-token"); err != nil || valid {
		t.Fatalf("wrong token accepted: %v %v", valid, err)
	}
	copyPath := filepath.Join(t.TempDir(), "backup.db")
	copy, err := OpenWritableCopy(ctx, path, copyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer copy.Close()
	if valid, err := copy.ClientTokenValid(ctx, token); err != nil || !valid {
		t.Fatalf("restored token missing: %v %v", valid, err)
	}
	if changed, err := w.RevokeClientToken(ctx, issued.ID); err != nil || !changed {
		t.Fatalf("revoke token: %v %v", changed, err)
	}
	if valid, err := w.ClientTokenValid(ctx, token); err != nil || valid {
		t.Fatalf("revoked token accepted: %v %v", valid, err)
	}
	listed, err := w.ListClientTokens(ctx)
	if err != nil || len(listed) != 1 || listed[0].RevokedAt == nil {
		t.Fatalf("revocation not inspectable: %+v %v", listed, err)
	}
}

// Last seen is recorded per active token to the minute and never for a
// revoked or unknown token.
func TestClientTokenLastSeen(t *testing.T) {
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
	active, revoked := "synthetic-active-token-0123456789-abcdef", "synthetic-revoked-token-0123456789-abcdef"
	first, _ := w.AddClientToken(ctx, "test-laptop", sha256.Sum256([]byte(active)))
	second, _ := w.AddClientToken(ctx, "old-desktop", sha256.Sum256([]byte(revoked)))
	if _, err := w.RevokeClientToken(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	seen := func() map[int64]*string {
		items, err := w.ListClientTokens(ctx)
		if err != nil {
			t.Fatal(err)
		}
		out := map[int64]*string{}
		for _, item := range items {
			out[item.ID] = item.LastSeenAt
		}
		return out
	}
	if got := seen(); got[first.ID] != nil {
		t.Fatalf("new token already has activity: %v", *got[first.ID])
	}
	at := time.Date(2026, 10, 1, 9, 30, 45, 0, time.UTC)
	for _, token := range []string{active, revoked, "unknown-token-0123456789-0123456789"} {
		if err := w.TouchClientToken(ctx, token, at); err != nil {
			t.Fatal(err)
		}
	}
	got := seen()
	if got[first.ID] == nil || *got[first.ID] != "2026-10-01T09:30:00Z" || got[second.ID] != nil {
		t.Fatalf("unexpected activity: active=%v revoked=%v", got[first.ID], got[second.ID])
	}
	if err := w.TouchClientToken(ctx, active, at.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := seen(); *got[first.ID] != "2026-10-01T09:32:00Z" {
		t.Fatalf("activity not updated: %v", *got[first.ID])
	}
}

func TestReviewGrantBelongsToOneActiveCredential(t *testing.T) {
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
	token := "synthetic-review-token-0123456789-abcdef"
	issued, err := w.AddClientToken(ctx, "pub", sha256.Sum256([]byte(token)))
	if err != nil {
		t.Fatal(err)
	}
	review := func(raw string) (string, bool) {
		device, granted, err := w.ClientTokenReview(ctx, raw)
		if err != nil {
			t.Fatal(err)
		}
		return device, granted
	}
	if device, granted := review(token); device != "pub" || granted {
		t.Fatalf("new credential: %q %v", device, granted)
	}
	for range 2 {
		if ok, err := w.SetClientTokenReview(ctx, issued.ID, true); err != nil || !ok {
			t.Fatalf("grant: %v %v", ok, err)
		}
	}
	if _, granted := review(token); !granted {
		t.Fatal("grant not reported")
	}
	if tokens, _ := w.ListClientTokens(ctx); len(tokens) != 1 || !tokens[0].Review {
		t.Fatalf("list: %+v", tokens)
	}
	if ok, err := w.SetClientTokenReview(ctx, issued.ID, false); err != nil || !ok {
		t.Fatalf("remove: %v %v", ok, err)
	}
	if _, granted := review(token); granted {
		t.Fatal("removed grant still reported")
	}
	if _, err := w.SetClientTokenReview(ctx, issued.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := w.RevokeClientToken(ctx, issued.ID); err != nil {
		t.Fatal(err)
	}
	if device, granted := review(token); device != "" || granted {
		t.Fatalf("revoked credential: %q %v", device, granted)
	}
	var rows int
	if err := w.db.QueryRow(`SELECT count(*) FROM client_token_review WHERE token_id=?`, issued.ID).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("revoking left the grant row: %d %v", rows, err)
	}
	// Even if a token row with this ID were ever replaced, nothing carries over.
	reused := "synthetic-review-token-reused-0123456789"
	reusedHash := sha256.Sum256([]byte(reused))
	if _, err := w.db.Exec(`DELETE FROM client_tokens WHERE id=?`, issued.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Exec(`INSERT INTO client_tokens(id,device,token_hash,created_at) VALUES(?,?,?,?)`, issued.ID, "pub", reusedHash[:], time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if device, granted := review(reused); device != "pub" || granted {
		t.Fatalf("a reused token ID inherited review: %q %v", device, granted)
	}
	if _, err := w.RevokeClientToken(ctx, issued.ID); err != nil {
		t.Fatal(err)
	}
	if tokens, _ := w.ListClientTokens(ctx); tokens[0].Review {
		t.Fatal("a revoked credential is listed with review")
	}
	if ok, err := w.SetClientTokenReview(ctx, issued.ID, true); err != nil || ok {
		t.Fatalf("granting a revoked credential: %v %v", ok, err)
	}
	again := "synthetic-review-token-again-0123456789"
	if _, err := w.AddClientToken(ctx, "pub", sha256.Sum256([]byte(again))); err != nil {
		t.Fatal(err)
	}
	if device, granted := review(again); device != "pub" || granted {
		t.Fatalf("re-paired credential inherited review: %q %v", device, granted)
	}
}
