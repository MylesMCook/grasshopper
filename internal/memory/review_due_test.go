package memory

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Kept decisions and lessons nobody has reviewed in 180 days join the owner's
// review list. Keep marks one reviewed without a new revision; an edit or a
// new save counts as a review. Preferences and handoffs never come due, and
// nothing is archived.
func TestKeptDecisionsAndLessonsComeDueForReview(t *testing.T) {
	w := facetWriter(t)
	ctx := context.Background()
	if err := w.EnsureReviewSchema(ctx); err != nil {
		t.Fatal(err)
	}
	house := "id:house"
	scope := Scope{Project: &house}
	save := func(text, purpose string, confirmed bool) Receipt {
		t.Helper()
		receipt, err := w.Write(ctx, WriteInput{Scope: scope, Content: text, Purpose: purpose, Confirmed: confirmed,
			Provenance: Provenance{Harness: "test", Device: "synthetic", Source: "review"}, RequestID: "review-" + text}, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		return receipt
	}
	oldDecision := save("Old decision.", "decision", true)
	oldLesson := save("Old lesson.", "lesson", true)
	save("Old preference.", "preference", true)
	save("Old handoff.", "handoff", false)
	save("Fresh decision.", "decision", true)
	save("New suggestion.", "lesson", false)
	old := time.Now().UTC().AddDate(0, 0, -181).Format("2006-01-02T15:04:05.999999-07:00")
	if _, err := w.db.ExecContext(ctx, "UPDATE chunks SET updated_at=?,created_at=? WHERE content LIKE 'Old %'", old, old); err != nil {
		t.Fatal(err)
	}
	review := BrowseScope{AllProjects: true, View: ViewReview}
	listed := func() string {
		t.Helper()
		refs, _, _, err := w.BrowseReferences(ctx, review, 100)
		if err != nil {
			t.Fatal(err)
		}
		var texts []string
		for _, ref := range refs {
			record, err := w.RecordByID(ctx, ref.ID, &ref.Revision)
			if err != nil || record == nil {
				t.Fatal(err)
			}
			texts = append(texts, record.Content)
		}
		return strings.Join(texts, "|")
	}
	if got := listed(); got != "Old decision.|New suggestion.|Old lesson." {
		t.Fatalf("review must list suggestions and kept decisions and lessons due for review: %s", got)
	}
	if count, _, err := w.BrowseCounts(ctx, review); err != nil || count != 3 {
		t.Fatalf("review count: %d %v", count, err)
	}
	records := []Record{*mustGet(t, w.Reader, ctx, scope, oldDecision.ID, nil), *mustGet(t, w.Reader, ctx, scope, oldLesson.ID, nil)}
	if err := w.AttachReviews(ctx, records); err != nil || !records[0].ReviewDue || records[0].ReviewedAt != old {
		t.Fatalf("owner records must say they are due and when they were last reviewed: %+v %v", records[0], err)
	}

	// Keep marks it reviewed now without a new revision; a stale revision is refused.
	var revisionsBefore int
	if err := w.db.QueryRowContext(ctx, "SELECT count(*) FROM memory_revisions").Scan(&revisionsBefore); err != nil {
		t.Fatal(err)
	}
	if err := w.MarkReviewed(ctx, oldDecision.ID, 2); err == nil || !strings.HasPrefix(err.Error(), "revision_conflict") {
		t.Fatalf("a stale Keep must conflict: %v", err)
	}
	if err := w.MarkReviewed(ctx, oldDecision.ID, oldDecision.Revision); err != nil {
		t.Fatal(err)
	}
	var revisionsAfter int
	if err := w.db.QueryRowContext(ctx, "SELECT count(*) FROM memory_revisions").Scan(&revisionsAfter); err != nil {
		t.Fatal(err)
	}
	if current := mustGet(t, w.Reader, ctx, scope, oldDecision.ID, nil); current.Revision != oldDecision.Revision || current.UpdatedAt != old || revisionsAfter != revisionsBefore {
		t.Fatalf("Keep must not add a revision: %+v (%d revisions, was %d)", current, revisionsAfter, revisionsBefore)
	}
	// An edit counts as a review.
	if _, err := w.Write(ctx, WriteInput{Scope: scope, Content: "Old lesson, corrected.", Purpose: "lesson", Confirmed: true,
		Provenance: Provenance{Harness: "test", Device: "synthetic", Source: "edit"}, RequestID: "review-edit", ID: &oldLesson.ID, ExpectedRevision: &oldLesson.Revision}, nil, ""); err != nil {
		t.Fatal(err)
	}
	if got := listed(); got != "New suggestion." {
		t.Fatalf("kept and edited memories must leave the review list: %s", got)
	}
	// Only kept decisions and lessons can be marked reviewed.
	for _, record := range []string{"Old preference.", "New suggestion."} {
		var id, revision int64
		if err := w.db.QueryRowContext(ctx, "SELECT id,revision FROM chunks WHERE content=?", record).Scan(&id, &revision); err != nil {
			t.Fatal(err)
		}
		if err := w.MarkReviewed(ctx, id, revision); err == nil || !strings.HasPrefix(err.Error(), "not_reviewable") {
			t.Fatalf("%s must not be marked reviewed: %v", record, err)
		}
	}
	// A later review that is again 180 days old brings it back.
	w.db.ExecContext(ctx, "UPDATE memory_reviews SET reviewed_at=?", old)
	if got := listed(); got != "Old decision.|New suggestion." {
		t.Fatalf("a review older than 180 days must come due again: %s", got)
	}
	var archived int
	if err := w.db.QueryRowContext(ctx, "SELECT count(*) FROM chunks WHERE archived=1 AND purpose<>'handoff'").Scan(&archived); err != nil || archived != 0 {
		t.Fatalf("nothing may be archived automatically: %d %v", archived, err)
	}
	// Export of the review list matches it.
	var exported []string
	if err := w.WalkOwnerExport(ctx, review, false, func(record Record) error { exported = append(exported, record.Content); return nil }); err != nil {
		t.Fatal(err)
	}
	if strings.Join(exported, "|") != "Old decision.|New suggestion." {
		t.Fatalf("review export must match the review list: %v", exported)
	}

	// Backups and migrated copies keep the review record; a copy no
	// review-aware server opened still reads, with every memory starting
	// from its last save.
	copyPath := filepath.Join(t.TempDir(), "backup.db")
	backup, err := OpenWritableCopy(ctx, w.path(t), copyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	var reviewedAt string
	if err := backup.db.QueryRowContext(ctx, "SELECT reviewed_at FROM memory_reviews WHERE memory_id=?", oldDecision.ID).Scan(&reviewedAt); err != nil || reviewedAt != old {
		t.Fatalf("backup must keep reviews: %q %v", reviewedAt, err)
	}
	migrated, err := ReembedCopy(ctx, copyPath, filepath.Join(t.TempDir(), "migrated.db"), "test-model", syntheticEmbedding)
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	if err := migrated.db.QueryRowContext(ctx, "SELECT count(*) FROM memory_reviews").Scan(new(int)); err != nil {
		t.Fatalf("migration must keep reviews: %v", err)
	}
	if _, err := backup.db.ExecContext(ctx, "DROP TABLE memory_reviews"); err != nil {
		t.Fatal(err)
	}
	if refs, _, _, err := backup.BrowseReferences(ctx, review, 100); err != nil || len(refs) != 2 {
		t.Fatalf("without the review table, the oldest kept decision is due from its last save: %+v %v", refs, err)
	}
}

// path returns the writer's database file for copy tests.
func (w *Writer) path(t *testing.T) string {
	t.Helper()
	var name, file string
	var seq int
	if err := w.db.QueryRow("PRAGMA database_list").Scan(&seq, &name, &file); err != nil {
		t.Fatal(err)
	}
	return file
}

// A kept decision whose updated_at cannot be read is never due: the owner's
// list, count and opened record all treat it as not due instead of failing.
func TestUnreadableTimestampIsNotDueForReview(t *testing.T) {
	w := facetWriter(t)
	ctx := context.Background()
	if err := w.EnsureReviewSchema(ctx); err != nil {
		t.Fatal(err)
	}
	house := "id:house"
	scope := Scope{Project: &house}
	saved, err := w.Write(ctx, WriteInput{Scope: scope, Content: "Legacy decision.", Purpose: "decision", Confirmed: true,
		Provenance: Provenance{Harness: "test", Device: "synthetic", Source: "legacy"}, RequestID: "unreadable"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.ExecContext(ctx, "UPDATE chunks SET updated_at='not a date' WHERE id=?", saved.ID); err != nil {
		t.Fatal(err)
	}
	records := []Record{*mustGet(t, w.Reader, ctx, scope, saved.ID, nil)}
	if err := w.AttachReviews(ctx, records); err != nil || records[0].ReviewDue {
		t.Fatalf("an unreadable timestamp must read as not due: %+v %v", records[0], err)
	}
	review := BrowseScope{AllProjects: true, View: ViewReview}
	if refs, _, _, err := w.BrowseReferences(ctx, review, 100); err != nil || len(refs) != 0 {
		t.Fatalf("the review list must leave it out: %+v %v", refs, err)
	}
	if count, _, err := w.BrowseCounts(ctx, review); err != nil || count != 0 {
		t.Fatalf("the review count must leave it out: %d %v", count, err)
	}
}
