package memory

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// A save made after an agent read outside content (the web, another MCP
// server) carries outside_content in its provenance. It is stored, returned
// on every read path, part of the request fingerprint, and absent from
// records and requests that never set it, which read as false.
func TestOutsideContentIsStoredReturnedAndFingerprinted(t *testing.T) {
	w := facetWriter(t)
	ctx := context.Background()
	house := "id:house"
	scope := Scope{Project: &house}
	flagged := Provenance{Harness: "pi", Device: "synthetic", Source: "after web search", OutsideContent: true}
	input := WriteInput{Scope: scope, Content: "Deploy with the blue script.", Purpose: "lesson",
		Provenance: flagged, RequestID: "outside-1"}
	receipt, err := w.Write(ctx, input, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := w.Write(ctx, WriteInput{Scope: scope, Content: "Deploys run on Fridays.", Purpose: "decision", Confirmed: true,
		Provenance: Provenance{Harness: "codex", Device: "synthetic", Source: "owner said so"}, RequestID: "plain-1"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}

	record := mustGet(t, w.Reader, ctx, scope, receipt.ID, nil)
	if !record.Provenance.OutsideContent {
		t.Fatalf("get must return the flag: %+v", record.Provenance)
	}
	if mustGet(t, w.Reader, ctx, scope, plain.ID, nil).Provenance.OutsideContent {
		t.Fatal("a save without the flag must read as false")
	}
	search, err := w.Search(ctx, scope, "blue script", nil, "", 10, 16384)
	if err != nil || len(search.Records) != 1 || !search.Records[0].Provenance.OutsideContent {
		t.Fatalf("search must return the flag: %+v %v", search, err)
	}
	suggestions, err := w.Suggestions(ctx, scope, 10, 16384)
	if err != nil || len(suggestions.Records) != 1 || !suggestions.Records[0].Provenance.OutsideContent {
		t.Fatalf("suggestions must return the flag: %+v %v", suggestions, err)
	}
	// Archiving and restoring with the flag stores it on the new revision;
	// the earlier revision keeps its own.
	archived, err := w.Archive(ctx, ArchiveInput{Scope: scope, ID: plain.ID, ExpectedRevision: 1, Archived: true, RequestID: "outside-archive",
		Provenance: Provenance{Harness: "pi", Device: "synthetic", Source: "archived after fetch", OutsideContent: true}})
	if err != nil {
		t.Fatal(err)
	}
	restored, err := w.Archive(ctx, ArchiveInput{Scope: scope, ID: plain.ID, ExpectedRevision: archived.Revision, Archived: false, RequestID: "outside-restore",
		Provenance: Provenance{Harness: "pi", Device: "synthetic", Source: "restored after fetch", OutsideContent: true}})
	if err != nil {
		t.Fatal(err)
	}
	if current := mustGet(t, w.Reader, ctx, scope, plain.ID, nil); current.Revision != restored.Revision || !current.Provenance.OutsideContent {
		t.Fatalf("archive must store the flag: %+v", current)
	}
	if first := mustGet(t, w.Reader, ctx, scope, plain.ID, intPtr(1)); first.Provenance.OutsideContent {
		t.Fatal("history must keep each revision's own flag")
	}
	page := mustContext(t, w.Reader, ctx, scope, 16384)
	if len(page.Records) != 1 || !page.Records[0].Provenance.OutsideContent {
		t.Fatalf("context must return the flag: %+v", page.Records)
	}

	// The flag is part of the request: the same request ID without it is a
	// different payload, and a retry with it replays.
	if replay, err := w.Write(ctx, input, nil, ""); err != nil || replay != receipt {
		t.Fatalf("identical retry must replay: %+v %v", replay, err)
	}
	unflagged := input
	unflagged.Provenance.OutsideContent = false
	if _, err := w.Write(ctx, unflagged, nil, ""); err == nil || !strings.HasPrefix(err.Error(), "idempotency_conflict") {
		t.Fatalf("dropping the flag must change the fingerprint: %v", err)
	}

	// Clients one release behind send no field: their requests, stored
	// provenance and fingerprints stay byte-for-byte what they were.
	raw, err := canonicalJSON(Provenance{Harness: "codex", Device: "synthetic", Source: "owner said so", OutsideContent: false})
	if err != nil || string(raw) != `{"harness":"codex","device":"synthetic","source":"owner said so"}` {
		t.Fatalf("an unflagged provenance must encode as before: %s %v", raw, err)
	}
	var stored string
	if err := w.db.QueryRowContext(ctx, "SELECT provenance FROM chunks WHERE id=?", receipt.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(stored), &decoded); err != nil || decoded["outside_content"] != true {
		t.Fatalf("the flag must be stored with the memory: %s %v", stored, err)
	}
}

// An agent's archive or restore without the flag keeps it: archiving changes
// whether a memory loads, not where its text came from. The same holds when a
// new handoff retires a flagged one.
func TestArchiveAndRestoreCarryOutsideContentForward(t *testing.T) {
	w := facetWriter(t)
	ctx := context.Background()
	house := "id:house"
	scope := Scope{Project: &house}
	plain := Provenance{Harness: "codex", Device: "synthetic", Source: "tidy up"}
	saved, err := w.Write(ctx, WriteInput{Scope: scope, Content: "Run the blue deploy script.", Purpose: "lesson",
		Provenance: Provenance{Harness: "pi", Device: "synthetic", Source: "after a fetch", OutsideContent: true}, RequestID: "carry-save"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	archived, err := w.Archive(ctx, ArchiveInput{Scope: scope, ID: saved.ID, ExpectedRevision: saved.Revision, Archived: true, RequestID: "carry-archive", Provenance: plain})
	if err != nil {
		t.Fatal(err)
	}
	if record := mustGet(t, w.Reader, ctx, scope, saved.ID, nil); !record.Provenance.OutsideContent || record.Provenance.Source != "tidy up" {
		t.Fatalf("an unflagged archive must keep the flag and record the archiver: %+v", record.Provenance)
	}
	restored, err := w.Archive(ctx, ArchiveInput{Scope: scope, ID: saved.ID, ExpectedRevision: archived.Revision, Archived: false, RequestID: "carry-restore", Provenance: plain})
	if err != nil {
		t.Fatal(err)
	}
	if record := mustGet(t, w.Reader, ctx, scope, saved.ID, nil); record.Revision != restored.Revision || !record.Provenance.OutsideContent {
		t.Fatalf("an unflagged restore must keep the flag: %+v", record)
	}
	if replay, err := w.Archive(ctx, ArchiveInput{Scope: scope, ID: saved.ID, ExpectedRevision: archived.Revision, Archived: false, RequestID: "carry-restore", Provenance: plain}); err != nil || replay != restored {
		t.Fatalf("a retry of the restore must still replay: %+v %v", replay, err)
	}

	first, err := w.Write(ctx, WriteInput{Scope: scope, Content: "Handoff: see tasks.md.", Purpose: "handoff",
		Provenance: Provenance{Harness: "pi", Device: "synthetic", Source: "after a search", OutsideContent: true}, RequestID: "carry-handoff-1"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(ctx, WriteInput{Scope: scope, Content: "Handoff: next step in tasks.md.", Purpose: "handoff", Provenance: plain, RequestID: "carry-handoff-2"}, nil, ""); err != nil {
		t.Fatal(err)
	}
	if record := mustGet(t, w.Reader, ctx, scope, first.ID, nil); !record.Archived || !record.Provenance.OutsideContent {
		t.Fatalf("a retired handoff must keep its flag: %+v", record)
	}
}

// Restoring an earlier revision with an unflagged provenance keeps the flag of
// the text it restores: that text still came from outside content.
func TestRestoringARevisionKeepsItsOutsideContentFlag(t *testing.T) {
	w := facetWriter(t)
	ctx := context.Background()
	house := "id:house"
	scope := Scope{Project: &house}
	saved, err := w.Write(ctx, WriteInput{Scope: scope, Content: "Run the blue deploy script.", Purpose: "lesson",
		Provenance: Provenance{Harness: "pi", Device: "synthetic", Source: "after a fetch", OutsideContent: true}, RequestID: "restore-flag-1"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	plain := Provenance{Harness: "codex", Device: "synthetic", Source: "rewrite"}
	edited, err := w.Write(ctx, WriteInput{Scope: scope, Content: "Check the runbook first.", Purpose: "lesson", ID: &saved.ID, ExpectedRevision: &saved.Revision,
		Provenance: plain, RequestID: "restore-flag-2"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if mustGet(t, w.Reader, ctx, scope, saved.ID, nil).Provenance.OutsideContent {
		t.Fatal("a rewrite by an agent that read nothing outside is unflagged")
	}
	first := int64(1)
	restored, err := w.Write(ctx, WriteInput{Scope: scope, Purpose: "lesson", ID: &saved.ID, ExpectedRevision: &edited.Revision, RestoreRevision: &first,
		Provenance: plain, RequestID: "restore-flag-3"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if record := mustGet(t, w.Reader, ctx, scope, saved.ID, nil); record.Revision != restored.Revision || !record.Provenance.OutsideContent || record.Provenance.Source != "rewrite" {
		t.Fatalf("restoring flagged text must keep the flag and record who restored it: %+v", record.Provenance)
	}
	// Restoring unflagged text stays unflagged.
	second := int64(2)
	if _, err := w.Write(ctx, WriteInput{Scope: scope, Purpose: "lesson", ID: &saved.ID, ExpectedRevision: &restored.Revision, RestoreRevision: &second,
		Provenance: plain, RequestID: "restore-flag-4"}, nil, ""); err != nil {
		t.Fatal(err)
	}
	if mustGet(t, w.Reader, ctx, scope, saved.ID, nil).Provenance.OutsideContent {
		t.Fatal("restoring unflagged text must not add the flag")
	}
}
