package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Kept decisions and lessons come back to the owner for review once nobody
// has reviewed them for reviewDueAfter. Preferences stay stable until the
// owner corrects them, and handoffs are replaced, so neither comes due.
// Grasshopper cannot tell whether a memory was used, so this measures time
// since the last review, never usage, and it never archives anything.
//
// A memory's last review is the later of its last save (a new, kept or edited
// memory counts as reviewed then) and the owner's last Keep on its review,
// which memory_reviews records without adding a revision. The table is
// separate from chunks, as the area tables are, so an older server build
// still opens a database this one has used, and a database no review-aware
// server opened reads as if every memory was last reviewed at its last save.
const reviewDueAfter = 180 * 24 * time.Hour

// EnsureReviewSchema adds the review table without changing memory tables.
func (w *Writer) EnsureReviewSchema(ctx context.Context) error {
	_, err := w.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS memory_reviews (
		memory_id INTEGER PRIMARY KEY REFERENCES chunks(id), reviewed_at TEXT NOT NULL)`)
	return err
}

func (r *Reader) hasReviewTable(ctx context.Context) (bool, error) {
	var count int
	err := r.db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='memory_reviews'").Scan(&count)
	return count == 1, err
}

// lastReviewSQL is a chunks row's last review time. An unreadable timestamp
// makes julianday NULL, so a malformed legacy row is never reported due.
func lastReviewSQL(table bool) string {
	if !table {
		return "updated_at"
	}
	// memory_reviews has no id or updated_at column, so both name the outer
	// row, whether it comes from chunks or the owner_rows view of it.
	return "COALESCE((SELECT reviewed_at FROM memory_reviews WHERE memory_id=id AND julianday(reviewed_at)>julianday(updated_at)),updated_at)"
}

// reviewDueSQL selects active kept decisions and lessons last reviewed before
// the cutoff argument it takes (reviewCutoff).
func reviewDueSQL(table bool) string {
	return "(archived=0 AND confirmed=1 AND purpose IN ('decision','lesson') AND julianday(" + lastReviewSQL(table) + ")<julianday(?))"
}

func reviewCutoff() string {
	return time.Now().UTC().Add(-reviewDueAfter).Format(time.RFC3339Nano)
}

// AttachReviews sets ReviewedAt on kept decisions and lessons, and ReviewDue
// on current revisions that have come due. Only the owner's view calls it.
func (r *Reader) AttachReviews(ctx context.Context, records []Record) error {
	table, err := r.hasReviewTable(ctx)
	if err != nil {
		return err
	}
	for i := range records {
		record := &records[i]
		if !record.Confirmed || record.Archived || (record.Purpose != "decision" && record.Purpose != "lesson") {
			continue
		}
		var revision int64
		// An unreadable timestamp makes the due test NULL; it reads as not due,
		// as it does in the list and count filters.
		err := r.db.QueryRowContext(ctx, "SELECT "+lastReviewSQL(table)+",COALESCE("+reviewDueSQL(table)+",0),revision FROM chunks WHERE id=? AND kind='memory'",
			reviewCutoff(), record.ID).Scan(&record.ReviewedAt, &record.ReviewDue, &revision)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		// Only the current revision can be due; an older one was replaced.
		record.ReviewDue = record.ReviewDue && revision == record.Revision
	}
	return nil
}

// MarkReviewed records the owner's Keep on a kept decision or lesson at the
// revision the owner saw. It changes no content and adds no revision, so it
// is safe to repeat; the owner's audit log records it.
func (w *Writer) MarkReviewed(ctx context.Context, id, expectedRevision int64) (err error) {
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer commitOrRollback(tx, &err)
	var revision int64
	var confirmed, archived bool
	var purpose, scope string
	err = tx.QueryRowContext(ctx, "SELECT revision,confirmed,archived,purpose,memory_scope FROM chunks WHERE id=? AND kind='memory'", id).Scan(&revision, &confirmed, &archived, &purpose, &scope)
	if errors.Is(err, sql.ErrNoRows) || scope == "legacy" {
		return errors.New("memory_not_found")
	}
	if err != nil {
		return err
	}
	if revision != expectedRevision {
		return fmt.Errorf("revision_conflict: current revision %d", revision)
	}
	if archived || !confirmed || (purpose != "decision" && purpose != "lesson") {
		return errors.New("not_reviewable: only kept decisions and lessons come due for review")
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO memory_reviews(memory_id,reviewed_at) VALUES(?,?)
		ON CONFLICT(memory_id) DO UPDATE SET reviewed_at=excluded.reviewed_at`, id, time.Now().UTC().Format("2006-01-02T15:04:05.999999-07:00"))
	return err
}

// reviewVersion changes whenever the owner marks a memory reviewed, so owner
// responses that depend on it are not answered with a stale 304.
func (r *Reader) reviewVersion(ctx context.Context) (string, error) {
	table, err := r.hasReviewTable(ctx)
	if err != nil || !table {
		return "", err
	}
	var count int64
	var latest string
	err = r.db.QueryRowContext(ctx, "SELECT count(*),COALESCE(max(reviewed_at),'') FROM memory_reviews").Scan(&count, &latest)
	return fmt.Sprintf("%d:%s", count, latest), err
}
