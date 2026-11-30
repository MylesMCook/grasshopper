package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MylesMCook/grasshopper/internal/memory"
)

// A kept decision nobody reviewed in 180 days shows on the owner's review list
// as due. Keep marks it reviewed without a new revision, so it leaves the list
// and the list's ETag changes; Edit and Discard work as for any memory.
func TestOwnerReviewsAKeptDecisionThatCameDue(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "review.db")
	// An empty synthetic database, so only this test's memories can come due.
	if err := memory.CreateEmpty(path); err != nil {
		t.Fatal(err)
	}
	store, err := memory.OpenWritableExisting(path, "test-model", 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	handler, err := NewHandler(Backend{Store: store, Visualizer: true}, testToken)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	due := agentSave(t, store, "due-decision", "Old decision", "Backups run nightly.", "decision", true)
	agentSave(t, store, "due-preference", "Old preference", "Short answers.", "preference", true)
	discard := agentSave(t, store, "due-lesson", "Old lesson", "Restore drills take ten minutes.", "lesson", true)
	old := time.Now().UTC().AddDate(-1, 0, 0).Format(time.RFC3339Nano)
	// Age the synthetic memories directly, as a year of no changes would.
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE chunks SET updated_at=? WHERE title LIKE 'Old %'", old); err != nil {
		t.Fatal(err)
	}
	db.Close()
	titles, counts := listed(t, server, `{"all_projects":true,"view":"review"}`)
	if !titles["Old decision"] || !titles["Old lesson"] || titles["Old preference"] || counts["review"] != 2 {
		t.Fatalf("review must list kept decisions and lessons that came due, never preferences: %v %v", titles, counts)
	}
	status, record := ownerRead(t, server, "/visualizer/api/record", `{"scope":{"all_projects":true},"id":`+jsonNumber(due.ID)+`}`)
	var opened memory.Record
	if status != http.StatusOK || json.Unmarshal(record, &opened) != nil || !opened.ReviewDue || opened.ReviewedAt == "" {
		t.Fatalf("an opened memory must say it is due: %d %s", status, record)
	}

	before := ownerETag(t, server)
	if status, body := ownerJSON(t, server, "/visualizer/api/review", map[string]any{"id": due.ID, "expected_revision": 5}); status != http.StatusConflict {
		t.Fatalf("a stale Keep must conflict: %d %v", status, body)
	}
	var current *memory.Record
	if status, body := ownerJSON(t, server, "/visualizer/api/review", map[string]any{"id": due.ID, "expected_revision": due.Revision}); status != http.StatusOK {
		t.Fatalf("keep status=%d body=%v", status, body)
	}
	current, err = store.RecordByID(ctx, due.ID, nil)
	if err != nil || current.Revision != due.Revision {
		t.Fatalf("Keep must not add a revision: %+v %v", current, err)
	}
	if ownerETag(t, server) == before {
		t.Fatal("a review must change the owner's list version")
	}
	if status, _ := ownerJSON(t, server, "/visualizer/api/archive", map[string]any{"id": discard.ID, "expected_revision": discard.Revision, "archived": true, "request_id": "discard-due"}); status != http.StatusOK {
		t.Fatalf("discard status=%d", status)
	}
	if titles, counts := listed(t, server, `{"all_projects":true,"view":"review"}`); len(titles) != 0 || counts["review"] != 0 {
		t.Fatalf("kept and discarded memories leave the review list: %v %v", titles, counts)
	}
	if status, _ := ownerJSON(t, server, "/visualizer/api/review", map[string]any{"id": discard.ID, "expected_revision": discard.Revision + 1}); status != http.StatusBadRequest {
		t.Fatalf("an archived memory cannot be marked reviewed: %d", status)
	}
}

func ownerETag(t *testing.T, server *httptest.Server) string {
	t.Helper()
	request, _ := http.NewRequest(http.MethodPost, server.URL+"/visualizer/api/context", strings.NewReader(`{"all_projects":true,"view":"review"}`))
	request.Header.Set("Authorization", "Bearer "+testToken)
	request.Header.Set("Origin", server.URL)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	return response.Header.Get("ETag")
}
