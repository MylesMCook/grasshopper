package memory

import (
	"context"
	"strings"
	"testing"
)

// A new handoff archives the earlier one in the same exact scope and leaves
// other scopes alone; the replaced handoff stays readable in history.
func TestNewHandoffRetiresTheEarlierOneInItsScope(t *testing.T) {
	w := fixtureWriter(t)
	ctx := context.Background()
	alpha, beta := "id:alpha", "id:beta"
	save := func(project *string, text, request string) Receipt {
		t.Helper()
		receipt, err := w.Write(ctx, WriteInput{
			Scope: Scope{Project: project}, Content: text, Purpose: "handoff",
			Provenance: Provenance{Harness: "codex", Device: "synthetic-mac", Source: "end of session"}, RequestID: request,
		}, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		return receipt
	}
	first := save(&alpha, "Alpha: shipped the parser. Next: tests.", "handoff-a1")
	other := save(&beta, "Beta: halfway through the migration.", "handoff-b1")
	second := save(&alpha, "Alpha: tests pass. Next: release.", "handoff-a2")

	replaced, err := w.RecordByID(ctx, first.ID, nil)
	if err != nil || replaced == nil || !replaced.Archived || replaced.Revision != 2 || !strings.HasPrefix(replaced.Provenance.Source, "Replaced by handoff") {
		t.Fatalf("earlier handoff was not archived with a replacement note: %+v %v", replaced, err)
	}
	original, err := w.RecordByID(ctx, first.ID, &first.Revision)
	if err != nil || original == nil || original.Content != "Alpha: shipped the parser. Next: tests." {
		t.Fatalf("replaced handoff lost its original text: %+v %v", original, err)
	}
	for _, check := range []struct {
		project *string
		id      int64
	}{{&alpha, second.ID}, {&beta, other.ID}} {
		current, err := w.Get(ctx, Scope{Project: check.project}, check.id, nil)
		if err != nil || current == nil || current.Archived {
			t.Fatalf("current handoff %d is not active: %+v %v", check.id, current, err)
		}
	}

	// A retried request replays its receipt without retiring anything again.
	again := save(&alpha, "Alpha: tests pass. Next: release.", "handoff-a2")
	if again != second {
		t.Fatalf("retry changed the receipt: %+v vs %+v", again, second)
	}
}

// Restoring an older handoff makes it current and archives the newer one, so
// a scope never holds two active handoffs.
func TestRestoringAHandoffKeepsOnePerScope(t *testing.T) {
	w := fixtureWriter(t)
	ctx := context.Background()
	project := "id:restore"
	scope := Scope{Project: &project}
	save := func(text, request string) Receipt {
		t.Helper()
		receipt, err := w.Write(ctx, WriteInput{Scope: scope, Content: text, Purpose: "handoff", Provenance: Provenance{Harness: "codex", Device: "synthetic-mac", Source: "end of session"}, RequestID: request}, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		return receipt
	}
	first := save("First session note.", "restore-1")
	second := save("Second session note.", "restore-2")
	older, _ := w.RecordByID(ctx, first.ID, nil)
	if _, err := w.Archive(ctx, ArchiveInput{Scope: scope, ID: first.ID, ExpectedRevision: older.Revision, Archived: false, RequestID: "restore-older", Provenance: Provenance{Harness: "memory-view", Device: "owner browser", Source: "restore"}}); err != nil {
		t.Fatal(err)
	}
	restored, _ := w.RecordByID(ctx, first.ID, nil)
	newer, _ := w.RecordByID(ctx, second.ID, nil)
	if restored.Archived || !newer.Archived {
		t.Fatalf("restore left two or zero active handoffs: restored archived=%v newer archived=%v", restored.Archived, newer.Archived)
	}
}

// A project handoff applies to the whole project: a device or platform the
// agent sends is dropped, so another machine on the same project sees it, and
// it replaces handoffs saved per device before this rule existed.
func TestProjectHandoffIgnoresDeviceAndReplacesDeviceHandoffs(t *testing.T) {
	w := fixtureWriter(t)
	ctx := context.Background()
	project, mac, windows, macos := "id:shared", "synthetic-mac", "synthetic-pc", "macos"
	save := func(device *string, text, request string) Receipt {
		t.Helper()
		receipt, err := w.Write(ctx, WriteInput{
			Scope: Scope{Project: &project, Device: device, Platform: &macos}, Content: text, Purpose: "handoff",
			Provenance: Provenance{Harness: "codex", Device: "synthetic", Source: "end of session"}, RequestID: request,
		}, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		return receipt
	}

	// Simulate a handoff stored per device by an earlier release.
	old := save(&mac, "Mac: left the parser half done.", "device-1")
	oldScope, _ := Scope{Project: &project, Device: &mac, Platform: &macos}.Key()
	if _, err := w.db.ExecContext(ctx, "UPDATE chunks SET memory_scope=? WHERE id=?", oldScope, old.ID); err != nil {
		t.Fatal(err)
	}

	current := save(&windows, "PC: parser done. Next: tests.", "device-2")
	record, err := w.Get(ctx, Scope{Project: &project}, current.ID, nil)
	if err != nil || record == nil || record.Scope.Device != nil || record.Scope.Platform != nil {
		t.Fatalf("handoff kept a device or platform scope: %+v %v", record, err)
	}
	stale, err := w.RecordByID(ctx, old.ID, nil)
	if err != nil || stale == nil || !stale.Archived {
		t.Fatalf("device handoff for the same project stayed active: %+v %v", stale, err)
	}
}

// Handoffs stay short: over 600 characters is refused with guidance, counted
// in characters rather than bytes.
func TestHandoffLongerThan600CharactersIsRefused(t *testing.T) {
	w := fixtureWriter(t)
	ctx := context.Background()
	project := "id:short"
	save := func(text, request string) error {
		_, err := w.Write(ctx, WriteInput{
			Scope: Scope{Project: &project}, Content: text, Purpose: "handoff",
			Provenance: Provenance{Harness: "codex", Device: "synthetic-mac", Source: "end of session"}, RequestID: request,
		}, nil, "")
		return err
	}
	if err := save(strings.Repeat("é", 600), "limit-600"); err != nil {
		t.Fatalf("600 characters should fit: %v", err)
	}
	err := save(strings.Repeat("a", 601), "limit-601")
	if err == nil || !strings.Contains(err.Error(), "600") {
		t.Fatalf("601 characters should be refused with the limit named: %v", err)
	}
	// The limit is for handoffs only.
	if _, err := w.Write(ctx, WriteInput{
		Scope: Scope{Project: &project}, Content: strings.Repeat("a", 601), Purpose: "decision",
		Provenance: Provenance{Harness: "codex", Device: "synthetic-mac", Source: "design review"}, RequestID: "long-decision",
	}, nil, ""); err != nil {
		t.Fatalf("a long decision should still save: %v", err)
	}
}

// Restoring a handoff stored per device by an earlier release must not hide
// the project-wide handoff from every other device.
func TestRestoringADeviceHandoffKeepsTheProjectHandoff(t *testing.T) {
	w := fixtureWriter(t)
	ctx := context.Background()
	project, mac := "id:restore-device", "synthetic-mac"
	deviceScope := Scope{Project: &project, Device: &mac}
	save := func(text, request string) Receipt {
		t.Helper()
		receipt, err := w.Write(ctx, WriteInput{Scope: Scope{Project: &project}, Content: text, Purpose: "handoff", Provenance: Provenance{Harness: "codex", Device: "synthetic", Source: "end of session"}, RequestID: request}, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		return receipt
	}
	old := save("Mac: left the parser half done.", "legacy-device")
	key, _ := deviceScope.Key()
	if _, err := w.db.ExecContext(ctx, "UPDATE chunks SET memory_scope=? WHERE id=?", key, old.ID); err != nil {
		t.Fatal(err)
	}
	current := save("PC: parser done. Next: tests.", "project-wide")
	retired, _ := w.RecordByID(ctx, old.ID, nil)
	if !retired.Archived {
		t.Fatal("setup: the project handoff should retire the device handoff")
	}

	if _, err := w.Archive(ctx, ArchiveInput{Scope: deviceScope, ID: old.ID, ExpectedRevision: retired.Revision, Archived: false, RequestID: "restore-device", Provenance: Provenance{Harness: "memory-view", Device: "owner browser", Source: "restore"}}); err != nil {
		t.Fatal(err)
	}
	projectWide, _ := w.RecordByID(ctx, current.ID, nil)
	if projectWide.Archived {
		t.Fatal("restoring a device handoff archived the project-wide handoff other devices load")
	}
}

// plantScope moves a saved record to a scope the current write path would not
// choose, as an earlier release stored per-device handoffs.
func plantScope(t *testing.T, w *Writer, id int64, scope Scope) {
	t.Helper()
	key, err := scope.Key()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Exec("UPDATE chunks SET memory_scope=? WHERE id=?", key, id); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Exec("UPDATE memory_revisions SET record=json_set(record,'$.scope',json(?)) WHERE memory_id=?", key, id); err != nil {
		t.Fatal(err)
	}
}

// Moving an earlier release's device handoff to its own project archives the
// source once, through the move, so the move's revision check and its
// "Moved to" note survive instead of the move rolling back.
func TestMovingADeviceHandoffToItsProjectArchivesTheSourceOnce(t *testing.T) {
	w := fixtureWriter(t)
	ctx := context.Background()
	project, mac := "id:move-up", "synthetic-mac"
	saved, err := w.Write(ctx, WriteInput{Scope: Scope{Project: &project}, Content: "Mac: parser half done.", Purpose: "handoff", Provenance: Provenance{Harness: "codex", Device: "synthetic", Source: "end of session"}, RequestID: "move-up-1"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	plantScope(t, w, saved.ID, Scope{Project: &project, Device: &mac})

	moved, err := w.Move(ctx, MoveInput{ID: saved.ID, ExpectedRevision: saved.Revision, Project: &project, RequestID: "move-up", Provenance: Provenance{Harness: "memory-view", Device: "owner browser", Source: "move"}}, nil, "")
	if err != nil {
		t.Fatalf("moving a device handoff to its project failed: %v", err)
	}
	source, _ := w.RecordByID(ctx, saved.ID, nil)
	if source == nil || !source.Archived || source.Revision != saved.Revision+1 || !strings.HasPrefix(source.Provenance.Source, "Moved to memory") {
		t.Fatalf("source was not archived once by the move: %+v", source)
	}
	copied, _ := w.RecordByID(ctx, moved.ID, nil)
	if copied == nil || copied.Archived || copied.Scope.Device != nil {
		t.Fatalf("moved handoff is not the active project handoff: %+v", copied)
	}
}

// A correction by key names the record's stored scope, so an earlier
// release's device handoff stays correctable rather than having its device
// dropped before the key lookup.
func TestCorrectingADeviceHandoffByKeyKeepsItsScope(t *testing.T) {
	w := fixtureWriter(t)
	ctx := context.Background()
	project, mac, key := "id:key-fix", "synthetic-mac", "release-handoff"
	deviceScope := Scope{Project: &project, Device: &mac}
	saved, err := w.Write(ctx, WriteInput{Scope: Scope{Project: &project}, Key: &key, Content: "Mac: parser half done.", Purpose: "handoff", Provenance: Provenance{Harness: "codex", Device: "synthetic", Source: "end of session"}, RequestID: "key-fix-1"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	plantScope(t, w, saved.ID, deviceScope)

	fixed, err := w.Write(ctx, WriteInput{Scope: deviceScope, Key: &key, ExpectedRevision: &saved.Revision, Content: "Mac: parser done.", Purpose: "handoff", Provenance: Provenance{Harness: "codex", Device: "synthetic", Source: "correction"}, RequestID: "key-fix-2"}, nil, "")
	if err != nil {
		t.Fatalf("correction by key of a device handoff failed: %v", err)
	}
	record, _ := w.RecordByID(ctx, fixed.ID, nil)
	if fixed.ID != saved.ID || record.Content != "Mac: parser done." || record.Scope.Device == nil {
		t.Fatalf("correction did not update the stored device handoff in place: %+v %+v", fixed, record)
	}
}

// A retry is compared with the payload the agent sent, so an identical retry
// of a device-scoped handoff saved by the previous release, which stored that
// payload's fingerprint, replays instead of reporting a conflict.
func TestRetryOfAnEarlierReleasesHandoffReplays(t *testing.T) {
	w := fixtureWriter(t)
	ctx := context.Background()
	project, mac := "id:retry", "synthetic-mac"
	input := WriteInput{Scope: Scope{Project: &project, Device: &mac}, Content: "Mac: parser half done.", Purpose: "handoff", Provenance: Provenance{Harness: "codex", Device: "synthetic", Source: "end of session"}, RequestID: "retry-1"}
	saved, err := w.Write(ctx, input, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	submitted, err := digest(input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Exec("UPDATE memory_requests SET fingerprint=? WHERE request_id=?", submitted, input.RequestID); err != nil {
		t.Fatal(err)
	}
	again, err := w.Write(ctx, input, nil, "")
	if err != nil || again != saved {
		t.Fatalf("identical retry did not replay: %+v %v", again, err)
	}
}

// The handoff limit applies to what is written new: an identical retry of an
// overlong handoff saved before the limit replays, a move cannot make a new
// overlong handoff, and an overlong historical revision can still be restored.
func TestHandoffLimitAppliesOnlyToNewText(t *testing.T) {
	w := fixtureWriter(t)
	ctx := context.Background()
	project, other := "id:limit-path", "id:limit-other"
	long := strings.Repeat("a", 601)
	plant := func(request string) Receipt {
		t.Helper()
		saved, err := w.Write(ctx, WriteInput{Scope: Scope{Project: &project}, Content: long, Purpose: "decision", Provenance: Provenance{Harness: "codex", Device: "synthetic", Source: "before the limit"}, RequestID: request}, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.db.Exec("UPDATE chunks SET purpose='handoff' WHERE id=?", saved.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := w.db.Exec("UPDATE memory_revisions SET record=json_set(record,'$.purpose','handoff') WHERE memory_id=?", saved.ID); err != nil {
			t.Fatal(err)
		}
		return saved
	}

	old := plant("limit-old")
	retry := WriteInput{Scope: Scope{Project: &project}, Content: long, Purpose: "handoff", Provenance: Provenance{Harness: "codex", Device: "synthetic", Source: "before the limit"}, RequestID: "limit-old"}
	fingerprint, err := digest(retry)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Exec("UPDATE memory_requests SET fingerprint=? WHERE request_id=?", fingerprint, retry.RequestID); err != nil {
		t.Fatal(err)
	}
	if again, err := w.Write(ctx, retry, nil, ""); err != nil || again != old {
		t.Fatalf("retry of an overlong handoff saved before the limit did not replay: %+v %v", again, err)
	}

	if _, err := w.Move(ctx, MoveInput{ID: old.ID, ExpectedRevision: old.Revision, Project: &other, RequestID: "limit-move", Provenance: Provenance{Harness: "memory-view", Device: "owner browser", Source: "move"}}, nil, ""); err == nil || !strings.Contains(err.Error(), "600") {
		t.Fatalf("move saved a new overlong handoff: %v", err)
	}

	short := "Short now."
	fixed, err := w.Write(ctx, WriteInput{Scope: Scope{Project: &project}, ID: &old.ID, ExpectedRevision: &old.Revision, Content: short, Purpose: "handoff", Provenance: Provenance{Harness: "codex", Device: "synthetic", Source: "shortened"}, RequestID: "limit-short"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	first := int64(1)
	restored, err := w.Write(ctx, WriteInput{Scope: Scope{Project: &project}, ID: &old.ID, ExpectedRevision: &fixed.Revision, RestoreRevision: &first, Purpose: "handoff", Provenance: Provenance{Harness: "memory-view", Device: "owner browser", Source: "restore"}, RequestID: "limit-restore"}, nil, "")
	if err != nil {
		t.Fatalf("restoring an overlong historical handoff failed: %v", err)
	}
	record, _ := w.RecordByID(ctx, restored.ID, nil)
	if record.Content != long {
		t.Fatalf("restore did not bring back the historical text: %d characters", len(record.Content))
	}
}

// An agent that saved a handoff with its session scope (project, device and
// platform) stores it project-wide, and can still archive or correct it by ID
// or key with that same session scope. The fallback reaches only project-wide
// handoffs in the named project.
func TestSessionScopeReachesItsProjectWideHandoff(t *testing.T) {
	w := fixtureWriter(t)
	ctx := context.Background()
	project, otherProject, mac, macos, key := "id:session", "id:elsewhere", "synthetic-mac", "macos", "session-handoff"
	session := Scope{Project: &project, Device: &mac, Platform: &macos}
	by := Provenance{Harness: "codex", Device: "synthetic", Source: "end of session"}
	saved, err := w.Write(ctx, WriteInput{Scope: session, Key: &key, Content: "Parser half done.", Purpose: "handoff", Provenance: by, RequestID: "session-1"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}

	fixed, err := w.Write(ctx, WriteInput{Scope: session, ID: &saved.ID, ExpectedRevision: &saved.Revision, Content: "Parser done.", Purpose: "handoff", Provenance: by, RequestID: "session-2"}, nil, "")
	if err != nil {
		t.Fatalf("correction by ID with the session scope: %v", err)
	}
	byKey, err := w.Write(ctx, WriteInput{Scope: session, Key: &key, ExpectedRevision: &fixed.Revision, Content: "Parser done; tests next.", Purpose: "handoff", Provenance: by, RequestID: "session-3"}, nil, "")
	if err != nil || byKey.ID != saved.ID {
		t.Fatalf("correction by key with the session scope: %+v %v", byKey, err)
	}
	record, _ := w.RecordByID(ctx, saved.ID, nil)
	if record.Content != "Parser done; tests next." || record.Scope.Device != nil || record.Scope.Platform != nil {
		t.Fatalf("correction did not update the project-wide handoff in place: %+v", record)
	}

	// The fallback never reaches another project.
	if _, err := w.Archive(ctx, ArchiveInput{Scope: Scope{Project: &otherProject, Device: &mac}, ID: saved.ID, ExpectedRevision: byKey.Revision, Archived: true, RequestID: "session-wrong-project", Provenance: by}); err == nil || !strings.Contains(err.Error(), "memory_not_found") {
		t.Fatalf("archive reached a handoff in another project: %v", err)
	}
	// Revision checks still apply.
	if _, err := w.Archive(ctx, ArchiveInput{Scope: session, ID: saved.ID, ExpectedRevision: saved.Revision, Archived: true, RequestID: "session-stale", Provenance: by}); err == nil || !strings.Contains(err.Error(), "revision_conflict") {
		t.Fatalf("stale archive was not refused: %v", err)
	}
	archive := ArchiveInput{Scope: session, ID: saved.ID, ExpectedRevision: byKey.Revision, Archived: true, RequestID: "session-archive", Provenance: by}
	archived, err := w.Archive(ctx, archive)
	if err != nil {
		t.Fatalf("archive by ID with the session scope: %v", err)
	}
	if again, err := w.Archive(ctx, archive); err != nil || again != archived {
		t.Fatalf("archive retry did not replay: %+v %v", again, err)
	}
	if record, _ := w.RecordByID(ctx, saved.ID, nil); !record.Archived {
		t.Fatal("handoff was not archived")
	}

	// The fallback never reaches a project-wide record that is not a handoff.
	decision, err := w.Write(ctx, WriteInput{Scope: Scope{Project: &project}, Content: "Use SQLite.", Purpose: "decision", Provenance: by, RequestID: "session-decision"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Archive(ctx, ArchiveInput{Scope: session, ID: decision.ID, ExpectedRevision: decision.Revision, Archived: true, RequestID: "session-decision-archive", Provenance: by}); err == nil || !strings.Contains(err.Error(), "memory_not_found") {
		t.Fatalf("archive reached a project-wide decision through a device scope: %v", err)
	}
	if _, err := w.Write(ctx, WriteInput{Scope: session, ID: &decision.ID, ExpectedRevision: &decision.Revision, Content: "Use Postgres.", Purpose: "decision", Provenance: by, RequestID: "session-decision-fix"}, nil, ""); err == nil || !strings.Contains(err.Error(), "memory_not_found") {
		t.Fatalf("correction reached a project-wide decision through a device scope: %v", err)
	}
}

// Retirement finds an earlier project handoff by the values in its scope, so
// one stored with the same values in another key order is retired too rather
// than failing the new save.
func TestProjectHandoffRetiresAHandoffStoredInAnotherKeyOrder(t *testing.T) {
	w := fixtureWriter(t)
	ctx := context.Background()
	project := "id:key-order"
	by := Provenance{Harness: "codex", Device: "synthetic", Source: "end of session"}
	old, err := w.Write(ctx, WriteInput{Scope: Scope{Project: &project}, Content: "Old note.", Purpose: "handoff", Provenance: by, RequestID: "order-1"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Exec(`UPDATE chunks SET memory_scope='{"device":"synthetic-mac","project":"id:key-order"}' WHERE id=?`, old.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(ctx, WriteInput{Scope: Scope{Project: &project}, Content: "New note.", Purpose: "handoff", Provenance: by, RequestID: "order-2"}, nil, ""); err != nil {
		t.Fatalf("new handoff failed on a reordered scope: %v", err)
	}
	var archived bool
	if err := w.db.QueryRow("SELECT archived FROM chunks WHERE id=?", old.ID).Scan(&archived); err != nil || !archived {
		t.Fatalf("handoff stored in another key order stayed active: archived=%v %v", archived, err)
	}
}

// A row whose scope is not JSON cannot break every project handoff save; it
// is left as it is.
func TestProjectHandoffIgnoresARowWhoseScopeIsNotJSON(t *testing.T) {
	w := fixtureWriter(t)
	ctx := context.Background()
	project := "id:not-json"
	by := Provenance{Harness: "codex", Device: "synthetic", Source: "end of session"}
	odd, err := w.Write(ctx, WriteInput{Scope: Scope{Project: &project}, Content: "Odd row.", Purpose: "handoff", Provenance: by, RequestID: "odd-1"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Exec(`UPDATE chunks SET memory_scope='not json' WHERE id=?`, odd.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(ctx, WriteInput{Scope: Scope{Project: &project}, Content: "Project note.", Purpose: "handoff", Provenance: by, RequestID: "odd-2"}, nil, ""); err != nil {
		t.Fatalf("a non-JSON scope row broke the project handoff save: %v", err)
	}
	var archived bool
	if err := w.db.QueryRow("SELECT archived FROM chunks WHERE id=?", odd.ID).Scan(&archived); err != nil || archived {
		t.Fatalf("non-JSON row was changed: archived=%v %v", archived, err)
	}
}

// A correction that reaches a project-wide handoff through the session-scope
// fallback must stay a handoff: the fallback exists so agents can fix their
// own handoff, not to turn it into a decision or other memory.
func TestSessionScopeFallbackKeepsAHandoffAHandoff(t *testing.T) {
	w := fixtureWriter(t)
	ctx := context.Background()
	project, mac := "id:session-purpose", "synthetic-mac"
	session := Scope{Project: &project, Device: &mac}
	by := Provenance{Harness: "codex", Device: "synthetic", Source: "end of session"}
	saved, err := w.Write(ctx, WriteInput{Scope: session, Content: "Parser half done.", Purpose: "handoff", Provenance: by, RequestID: "purpose-1"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, purpose := range []string{"decision", "preference", "lesson", "observation"} {
		_, err := w.Write(ctx, WriteInput{Scope: session, ID: &saved.ID, ExpectedRevision: &saved.Revision, Content: "Use SQLite.", Purpose: purpose,
			Confirmed: true, Provenance: by, RequestID: "purpose-" + purpose}, nil, "")
		if err == nil || !strings.Contains(err.Error(), "memory_not_found") {
			t.Fatalf("a session-scope correction turned a handoff into a %s: %v", purpose, err)
		}
	}
	if record, _ := w.RecordByID(ctx, saved.ID, nil); record.Purpose != "handoff" || record.Revision != saved.Revision {
		t.Fatalf("the handoff changed: %+v", record)
	}
	// Staying a handoff still works, and the exact scope may still change purpose.
	if _, err := w.Write(ctx, WriteInput{Scope: session, ID: &saved.ID, ExpectedRevision: &saved.Revision, Content: "Parser done.", Purpose: "handoff",
		Provenance: by, RequestID: "purpose-handoff"}, nil, ""); err != nil {
		t.Fatalf("a handoff correction through the fallback must still work: %v", err)
	}
	// Nor can it restore an earlier revision that was not a handoff.
	wide := Scope{Project: &project}
	note, err := w.Write(ctx, WriteInput{Scope: wide, Content: "Use SQLite.", Purpose: "decision", Confirmed: true, Provenance: by, RequestID: "purpose-note"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	asHandoff, err := w.Write(ctx, WriteInput{Scope: wide, ID: &note.ID, ExpectedRevision: &note.Revision, Content: "Parser done; tests next.", Purpose: "handoff",
		Confirmed: true, Provenance: by, RequestID: "purpose-as-handoff"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	first := int64(1)
	if _, err := w.Write(ctx, WriteInput{Scope: session, ID: &note.ID, ExpectedRevision: &asHandoff.Revision, RestoreRevision: &first, Purpose: "handoff",
		Confirmed: true, Provenance: by, RequestID: "purpose-restore"}, nil, ""); err == nil || !strings.Contains(err.Error(), "memory_not_found") {
		t.Fatalf("a session-scope restore brought back a decision: %v", err)
	}
}
