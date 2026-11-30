package memory

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// Reads do not wait for a write in progress: a write transaction holding the
// one write connection leaves context, search and get answering at once, and
// a read after the write commits sees it.
func TestReadsDoNotWaitForAnOpenWrite(t *testing.T) {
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
	write := func(content, request string) Receipt {
		t.Helper()
		receipt, err := w.Write(ctx, WriteInput{Scope: Scope{}, Content: content, Purpose: "preference", Confirmed: true,
			Provenance: Provenance{Harness: "test", Device: "synthetic", Source: "read pool test"}, RequestID: request}, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		return receipt
	}
	first := write("Readers never wait on writers.", "first")
	tx, err := w.db.BeginTx(ctx, nil) // takes the write lock and the write connection
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE chunks SET title='uncommitted' WHERE id=?", first.ID); err != nil {
		t.Fatal(err)
	}
	busy, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	page, err := w.Context(busy, Scope{}, 16384)
	if err != nil || len(page.Records) != 1 || page.Records[0].Title == "uncommitted" {
		t.Fatalf("context waited for or saw an open write: %+v %v", page, err)
	}
	if found, err := w.Search(busy, Scope{}, "writers", nil, "", 10, 16384); err != nil || len(found.Records) != 1 {
		t.Fatalf("search waited for an open write: %+v %v", found, err)
	}
	if record, err := w.Get(busy, Scope{}, first.ID, nil); err != nil || record == nil {
		t.Fatalf("get waited for an open write: %+v %v", record, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	second := write("A committed write is read at once.", "second")
	if found, err := w.Search(ctx, Scope{}, "committed", nil, "", 10, 16384); err != nil || len(found.Records) != 1 || found.Records[0].ID != second.ID {
		t.Fatalf("a committed write was not read at once: %+v %v", found, err)
	}
}
