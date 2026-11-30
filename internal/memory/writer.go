package memory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"
)

// WriteInput describes a new memory, correction, or historical restore.
// ID or Key may select an existing record; corrections and restores require
// ExpectedRevision. A restore sets RestoreRevision and leaves Content empty.
type WriteInput struct {
	Scope            Scope      `json:"scope"`
	Content          string     `json:"content"`
	Title            *string    `json:"title"`
	Tags             *string    `json:"tags"`
	MemoryType       *string    `json:"memory_type"`
	Purpose          string     `json:"purpose"`
	Confirmed        bool       `json:"confirmed"`
	Provenance       Provenance `json:"provenance"`
	RequestID        string     `json:"request_id"`
	Key              *string    `json:"key"`
	ID               *int64     `json:"id"`
	ExpectedRevision *int64     `json:"expected_revision"`
	RestoreRevision  *int64     `json:"restore_revision"`
	// Area and Everywhere set the memory's facets (facets.go). Omitted, they
	// leave the current facets unchanged; omitempty keeps request
	// fingerprints from before areas stable.
	Area       *string `json:"area,omitempty"`
	Everywhere *bool   `json:"everywhere,omitempty"`
}

// ArchiveInput requests an archive-state change at an expected revision.
type ArchiveInput struct {
	Scope            Scope      `json:"scope"`
	ID               int64      `json:"id"`
	ExpectedRevision int64      `json:"expected_revision"`
	Archived         bool       `json:"archived"`
	RequestID        string     `json:"request_id"`
	Provenance       Provenance `json:"provenance"`
}

// Receipt identifies the saved revision. Deduplicated means an active record
// matched scope, type, purpose, confirmation, content, title, tags, and key;
// provenance does not participate. Request-ID replay returns its original receipt.
type Receipt struct {
	ID           int64 `json:"id"`
	Revision     int64 `json:"revision"`
	Deduplicated bool  `json:"deduplicated"`
}

// Writer exposes writes to an explicitly opened SQLite file.
// OpenWritableExisting opens a service database; OpenWritableCopy makes an
// isolated copy without changing its source.
//
// Writes go through one connection, so they stay serialized. On a WAL
// database, reads use their own small read-only pool: WAL lets readers run
// while a write is open, so a burst of slow writes never delays another
// device's context or search, and a reader still sees every write committed
// before its query began. Other databases read through the write connection.
type Writer struct {
	*Reader
	db *sql.DB
}

// readConnections sizes the read-only pool of a WAL database.
const readConnections = 4

// newWriter adds the read pool to an open write connection when the database
// uses WAL. It closes db on failure.
func newWriter(db *sql.DB, abs string, wal bool) (*Writer, error) {
	if !wal {
		return &Writer{Reader: &Reader{db: db, tokens: &tokenCache{}}, db: db}, nil
	}
	read, err := sql.Open("sqlite", fileURI(abs, "mode=ro&_pragma=busy_timeout(3000)"))
	if err != nil {
		db.Close()
		return nil, err
	}
	read.SetMaxOpenConns(readConnections)
	read.SetMaxIdleConns(readConnections)
	if err := read.Ping(); err != nil {
		read.Close()
		db.Close()
		return nil, err
	}
	return &Writer{Reader: &Reader{db: read, tokens: &tokenCache{}}, db: db}, nil
}

// Close releases the read pool, then the write connection. SQLite folds the
// WAL back into the database file only when its last connection closes, and
// the read-only pool cannot do that, so the pool closes first. The write
// connection also checkpoints explicitly, so a copy of the database file
// alone holds every save even if a checkpoint on close is skipped.
func (w *Writer) Close() error {
	var err error
	if w.Reader.db != w.db {
		err = w.Reader.db.Close()
	}
	if _, checkpointErr := w.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); checkpointErr != nil {
		err = errors.Join(err, checkpointErr)
	}
	return errors.Join(err, w.db.Close())
}

// OpenWritableExisting opens an existing database without creating or
// migrating it. It rejects memory rows with missing embeddings or vectors
// whose model label or byte length differs from the running model.
func OpenWritableExisting(path, model string, dimensions int) (*Writer, error) {
	if model == "" || dimensions < 1 || dimensions > 4096 {
		return nil, errors.New("valid model and dimensions required")
	}
	db, abs, err := openWritableFile(path)
	if err != nil {
		return nil, err
	}
	var incompatible int
	if err := db.QueryRow(`SELECT count(*) FROM chunks WHERE kind='memory'
 AND (embedding IS NULL OR embedding_model<>? OR length(embedding)<>?)`, model, dimensions*4).Scan(&incompatible); err != nil {
		db.Close()
		return nil, err
	}
	if incompatible != 0 {
		db.Close()
		return nil, fmt.Errorf("%d memory rows need shadow re-embedding before Go can serve this database", incompatible)
	}
	var journalMode string
	if err := db.QueryRow("PRAGMA journal_mode=WAL").Scan(&journalMode); err != nil || journalMode != "wal" {
		db.Close()
		return nil, fmt.Errorf("could not enable WAL journal mode: %v", err)
	}
	return newWriter(db, abs, true)
}

// OpenWritableCopy makes a consistent SQLite snapshot with VACUUM INTO.
// The source is unchanged and an existing destination is never replaced.
func OpenWritableCopy(ctx context.Context, source, destination string) (*Writer, error) {
	if _, err := os.Stat(destination); err == nil {
		return nil, errors.New("backup destination already exists")
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	// VACUUM INTO accepts an empty file. Keep CreateTemp's private mode while
	// SQLite populates it, then publish without overwriting the destination.
	temporary, err := os.CreateTemp(filepath.Dir(destination), "."+filepath.Base(destination)+".tmp-*")
	if err != nil {
		return nil, err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Close(); err != nil {
		return nil, err
	}
	sourceReader, err := OpenReadOnly(source)
	if err != nil {
		return nil, err
	}
	defer sourceReader.Close()
	if _, err := sourceReader.db.ExecContext(ctx, "VACUUM INTO ?", temporaryPath); err != nil {
		return nil, err
	}
	if err := os.Chmod(temporaryPath, 0600); err != nil {
		return nil, err
	}
	if err := os.Link(temporaryPath, destination); err != nil {
		if os.IsExist(err) {
			return nil, errors.New("backup destination already exists")
		}
		return nil, err
	}
	// VACUUM INTO writes the copy in rollback-journal mode even from a WAL
	// source, so a fresh copy reads through its write connection. The check
	// keeps a read pool for a copy that is already WAL.
	db, abs, err := openWritableFile(destination)
	if err != nil {
		_ = os.Remove(destination)
		return nil, err
	}
	var journalMode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil {
		db.Close()
		return nil, err
	}
	return newWriter(db, abs, journalMode == "wal")
}

func openWritableFile(path string) (*sql.DB, string, error) {
	// A missing schema is an error, not an invitation to create a second format.
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, "", err
	}
	if !info.Mode().IsRegular() {
		return nil, "", errors.New("database is not a regular file")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return nil, "", errors.New("database must not be readable or writable by other users")
	}
	uri := fileURI(abs, "mode=rw&_txlock=immediate")
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, "", err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA busy_timeout=3000"); err != nil {
		db.Close()
		return nil, "", err
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM pragma_table_info('chunks') WHERE name='memory_scope'").Scan(&count); err != nil || count != 1 {
		db.Close()
		return nil, "", errors.New("shared-memory schema missing")
	}
	var check string
	if err := db.QueryRow("PRAGMA quick_check").Scan(&check); err != nil {
		db.Close()
		return nil, "", err
	}
	if check != "ok" {
		db.Close()
		return nil, "", fmt.Errorf("database quick_check failed: %s", check)
	}
	return db, abs, nil
}

func validateProvenance(p Provenance) error {
	for _, value := range []string{p.Harness, p.Device, p.Source} {
		if strings.TrimSpace(value) == "" || len(value) > 2048 {
			return errors.New("provenance requires bounded harness, device, and source")
		}
	}
	return nil
}

func canonicalJSON(value any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
}

func digest(value any) (string, error) {
	data, err := canonicalJSON(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func checkRequestID(request string) error {
	if strings.TrimSpace(request) == "" || len(request) > 128 {
		return errors.New("request_id must be 1-128 bytes")
	}
	return nil
}

func replay(ctx context.Context, tx *sql.Tx, request, fingerprint string) (*Receipt, error) {
	var previous, raw string
	err := tx.QueryRowContext(ctx, "SELECT fingerprint,receipt FROM memory_requests WHERE request_id=?", request).Scan(&previous, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if previous != fingerprint {
		return nil, errors.New("idempotency_conflict: request_id was used with a different payload")
	}
	var receipt Receipt
	if err := json.Unmarshal([]byte(raw), &receipt); err != nil {
		return nil, err
	}
	return &receipt, nil
}

func acknowledge(ctx context.Context, tx *sql.Tx, request, fingerprint string, receipt Receipt) (Receipt, error) {
	raw, err := canonicalJSON(receipt)
	if err != nil {
		return Receipt{}, err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO memory_requests(request_id,fingerprint,receipt) VALUES(?,?,?)", request, fingerprint, string(raw))
	return receipt, err
}

func getInTx(ctx context.Context, tx *sql.Tx, scope Scope, id int64, revision *int64) (*Record, error) {
	key, err := scope.Key()
	if err != nil {
		return nil, err
	}
	current, err := scanRecord(tx.QueryRowContext(ctx, "SELECT "+recordColumns+" FROM chunks WHERE id=? AND kind='memory' AND memory_scope=?", id, key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if revision == nil || *revision == current.Revision {
		return &current, nil
	}
	var raw string
	err = tx.QueryRowContext(ctx, "SELECT record FROM memory_revisions WHERE memory_id=? AND revision=?", id, *revision).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var old Record
	if err := json.Unmarshal([]byte(raw), &old); err != nil {
		return nil, err
	}
	oldKey, err := old.Scope.Key()
	if err != nil {
		return nil, err
	}
	if old.ID != id || old.Revision != *revision || oldKey != key {
		return nil, errors.New("revision scope mismatch")
	}
	return &old, nil
}

func snapshot(ctx context.Context, tx *sql.Tx, record Record) error {
	raw, err := canonicalJSON(record)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO memory_revisions(memory_id,revision,record,embedding,embedding_model)
 SELECT id,revision,?,embedding,embedding_model FROM chunks WHERE id=?`, string(raw), record.ID)
	return err
}

func commitOrRollback(tx *sql.Tx, err *error) {
	if *err != nil {
		_ = tx.Rollback()
		return
	}
	*err = tx.Commit()
}

// Write saves a new record, correction, or historical restore in one
// transaction. Corrections require the expected revision; request IDs replay
// the same receipt or reject a different payload. A nil vector leaves a new
// record available to lexical search only.
func (w *Writer) Write(ctx context.Context, input WriteInput, vector []float32, model string) (receipt Receipt, err error) {
	if _, err = input.Scope.Key(); err != nil {
		return receipt, err
	}
	if input.ID == nil && input.ExpectedRevision == nil {
		if err := input.Scope.durableProject(); err != nil {
			return receipt, err
		}
	}
	if input.Scope.Legacy {
		return receipt, errors.New("new writes cannot target legacy scope")
	}
	if err = validateProvenance(input.Provenance); err != nil {
		return receipt, err
	}
	if err = checkRequestID(input.RequestID); err != nil {
		return receipt, err
	}
	switch input.Purpose {
	case "preference", "decision", "lesson", "handoff", "observation":
	default:
		return receipt, errors.New("invalid purpose")
	}
	if input.Key != nil && (strings.TrimSpace(*input.Key) == "" || len(*input.Key) > 128) {
		return receipt, errors.New("invalid preference key")
	}
	if vector != nil {
		if len(vector) == 0 || model == "" {
			return receipt, errors.New("invalid embedding")
		}
		for _, v := range vector {
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				return receipt, errors.New("invalid embedding")
			}
		}
	}
	// A retry is compared with the payload the agent sent, which is also what
	// earlier releases fingerprinted, so it replays whatever scope is stored.
	fingerprint, err := digest(input)
	if err != nil {
		return receipt, err
	}
	if input.Purpose == "handoff" && input.ID == nil && input.ExpectedRevision == nil && input.Scope.Project != nil {
		// A new handoff records project progress that every machine on the
		// project needs. A correction keeps the scope it names, so a handoff an
		// earlier release stored per device stays correctable by ID or key.
		input.Scope.Device, input.Scope.Platform = nil, nil
	}
	scopeKey, err := input.Scope.Key()
	if err != nil {
		return receipt, err
	}
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return receipt, err
	}
	defer commitOrRollback(tx, &err)
	return writeTx(ctx, tx, input, scopeKey, fingerprint, vector, model, 0)
}

// writeTx performs an already validated write inside the caller's
// transaction, so Move can copy and archive atomically. Move names its source
// as moveSource so handoff retirement leaves it for Move's own archive, which
// checks its revision and records where it moved; other callers pass 0.
func writeTx(ctx context.Context, tx *sql.Tx, input WriteInput, scopeKey, fingerprint string, vector []float32, model string, moveSource int64) (receipt Receipt, err error) {
	if previous, replayErr := replay(ctx, tx, input.RequestID, fingerprint); replayErr != nil {
		return receipt, replayErr
	} else if previous != nil {
		return *previous, nil
	}
	id := input.ID
	if id == nil && input.Key != nil {
		var found int64
		queryErr := tx.QueryRowContext(ctx, "SELECT id FROM chunks WHERE kind='memory' AND memory_scope=? AND preference_key=?", scopeKey, *input.Key).Scan(&found)
		if queryErr == nil {
			id = &found
		} else if !errors.Is(queryErr, sql.ErrNoRows) {
			return receipt, queryErr
		}
	}
	if wide, ok := projectWide(input.Scope); ok && id == nil && input.Key != nil && input.ExpectedRevision != nil {
		// A correction by key with the session scope that saved a handoff.
		wideKey, keyErr := wide.Key()
		if keyErr != nil {
			return receipt, keyErr
		}
		var found int64
		queryErr := tx.QueryRowContext(ctx, "SELECT id FROM chunks WHERE kind='memory' AND purpose='handoff' AND memory_scope=? AND preference_key=?", wideKey, *input.Key).Scan(&found)
		if queryErr == nil {
			id = &found
		} else if !errors.Is(queryErr, sql.ErrNoRows) {
			return receipt, queryErr
		}
	}
	var current *Record
	// viaSessionScope marks a correction that reached a project-wide handoff
	// through the session scope that saved it. That route exists only to fix the
	// handoff, so the result must stay a handoff.
	viaSessionScope := false
	if id != nil {
		current, err = getInTx(ctx, tx, input.Scope, *id, nil)
		if err != nil {
			return receipt, err
		}
		if current == nil {
			if current, err = projectWideHandoff(ctx, tx, input.Scope, *id); err != nil {
				return receipt, err
			}
			if current != nil {
				viaSessionScope = true
				input.Scope = current.Scope
				if scopeKey, err = current.Scope.Key(); err != nil {
					return receipt, err
				}
			}
		}
		if current == nil {
			return receipt, errors.New("memory_not_found")
		}
	}
	if current != nil {
		if input.ExpectedRevision == nil || *input.ExpectedRevision != current.Revision {
			return receipt, fmt.Errorf("revision_conflict: current revision %d", current.Revision)
		}
		if current.Confirmed && !input.Confirmed {
			return receipt, errors.New("confirmation_conflict: observation cannot replace confirmed content")
		}
		if input.Key != nil && (current.Key == nil || *input.Key != *current.Key) {
			return receipt, errors.New("preference key is immutable")
		}
	} else if input.ExpectedRevision != nil || input.RestoreRevision != nil {
		return receipt, errors.New("revision_conflict: no existing record")
	}
	var restored *Record
	if input.RestoreRevision != nil {
		if input.Content != "" {
			return receipt, errors.New("restore requires empty content")
		}
		restored, err = getInTx(ctx, tx, input.Scope, *id, input.RestoreRevision)
		if err != nil {
			return receipt, err
		}
		if restored == nil {
			return receipt, errors.New("revision_not_found")
		}
	}
	content := input.Content
	if restored != nil {
		content = restored.Content
	}
	if strings.TrimSpace(content) == "" || len(content) > 32768 {
		return receipt, errors.New("content must be 1-32768 bytes")
	}
	// The limit binds new handoff text, from a save, correction or move, after
	// replay so a retry of a request saved before the limit still replays.
	// Restoring a historical revision brings back text that was already kept.
	if n := utf8.RuneCountInString(content); input.Purpose == "handoff" && restored == nil && n > maxHandoffChars {
		return receipt, fmt.Errorf("handoff is %d characters; keep it to %d and put details in files or the task tracker", n, maxHandoffChars)
	}
	// A correction keeps metadata it does not resend. A title derived from the
	// old text was never chosen, so it follows the new text instead.
	title := firstRunes(content, 80)
	if current != nil && current.Title != firstRunes(current.Content, 80) {
		title = current.Title
	}
	if input.Title != nil && strings.TrimSpace(*input.Title) != "" {
		title = *input.Title
	} else if input.Title != nil {
		// An explicitly cleared title is derived from the text again.
		title = firstRunes(content, 80)
	}
	if restored != nil {
		title = restored.Title
	}
	tags := ""
	if current != nil {
		tags = current.Tags
	}
	if input.Tags != nil {
		tags = *input.Tags
	}
	if restored != nil {
		tags = restored.Tags
	}
	if len(title) > 512 || len(tags) > 2048 {
		return receipt, errors.New("metadata too large")
	}
	memoryType := "knowledge"
	if current != nil {
		memoryType = current.MemoryType
	}
	if input.MemoryType != nil {
		memoryType = *input.MemoryType
	}
	if restored != nil {
		memoryType = restored.MemoryType
	}
	switch memoryType {
	case "identity", "knowledge", "episode", "procedure":
	default:
		return receipt, errors.New("invalid memory_type: use knowledge, identity, episode or procedure, or omit it; preference, decision, lesson, handoff and observation go in purpose")
	}
	purpose := input.Purpose
	if restored != nil {
		purpose = restored.Purpose
	}
	if viaSessionScope && purpose != "handoff" {
		// Outside its handoff, the record stays out of reach of the session scope.
		return receipt, errors.New("memory_not_found")
	}
	contentHash, err := digest([]string{content, title, tags})
	if err != nil {
		return receipt, err
	}
	if current == nil {
		var exactID, exactRevision int64
		var exactKey sql.NullString
		queryErr := tx.QueryRowContext(ctx, `SELECT id,revision,preference_key FROM chunks WHERE kind='memory' AND archived=0 AND memory_scope=? AND memory_type=? AND purpose=? AND confirmed=? AND content_hash=?`, scopeKey, memoryType, purpose, input.Confirmed, contentHash).Scan(&exactID, &exactRevision, &exactKey)
		if queryErr == nil {
			if (input.Key == nil) != (!exactKey.Valid) || (input.Key != nil && *input.Key != exactKey.String) {
				return receipt, errors.New("dedup_key_conflict: exact content already has a different key")
			}
			// A duplicate save changes nothing, facets included; reclassify by ID.
			return acknowledge(ctx, tx, input.RequestID, fingerprint, Receipt{exactID, exactRevision, true})
		}
		if !errors.Is(queryErr, sql.ErrNoRows) {
			return receipt, queryErr
		}
	} else if err = checkDuplicate(ctx, tx, scopeKey, memoryType, purpose, input.Confirmed, contentHash, current.ID); err != nil {
		return receipt, err
	}
	now := time.Now().UTC().Format("2006-01-02T15:04:05.999999-07:00")
	// Restored text keeps the outside_content flag of the revision it came
	// from, whoever restores it; the restorer is still recorded.
	provenance := input.Provenance
	if restored != nil {
		provenance.OutsideContent = provenance.OutsideContent || restored.Provenance.OutsideContent
	}
	provenanceJSON, err := canonicalJSON(provenance)
	if err != nil {
		return receipt, err
	}
	var revision int64
	if current != nil {
		if err = snapshot(ctx, tx, *current); err != nil {
			return receipt, err
		}
		result, execErr := tx.ExecContext(ctx, `UPDATE chunks SET content=?,title=?,descriptors=?,memory_type=?,purpose=?,confirmed=?,provenance=?,content_hash=?,revision=revision+1,updated_at=?,archived=0,embedding=NULL,embedding_model='' WHERE id=? AND revision=?`, content, title, tags, memoryType, purpose, input.Confirmed, string(provenanceJSON), contentHash, now, current.ID, current.Revision)
		if execErr != nil {
			return receipt, execErr
		}
		changed, _ := result.RowsAffected()
		if changed != 1 {
			return receipt, errors.New("revision_conflict: concurrent update")
		}
		id = &current.ID
		revision = current.Revision + 1
	} else {
		result, execErr := tx.ExecContext(ctx, `INSERT INTO chunks(kind,content,title,descriptors,memory_type,purpose,confirmed,provenance,content_hash,created_at,updated_at,memory_scope,preference_key,agent_id)
 VALUES('memory',?,?,?,?,?,?,?,?,?,?,?,?,?)`, content, title, tags, memoryType, purpose, input.Confirmed, string(provenanceJSON), contentHash, now, now, scopeKey, input.Key, input.Provenance.Harness)
		if execErr != nil {
			return receipt, execErr
		}
		newID, idErr := result.LastInsertId()
		if idErr != nil {
			return receipt, idErr
		}
		id = &newID
		revision = 1
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM chunks_fts WHERE rowid=?", *id); err != nil {
		return receipt, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO chunks_fts(rowid,title,content,snippet,symbol_name,descriptors) VALUES(?,?,?,'','',?)", *id, title, content, tags); err != nil {
		return receipt, err
	}
	if vector != nil {
		blob := vectorBlob(vector)
		_, err = tx.ExecContext(ctx, "UPDATE chunks SET embedding=?,embedding_model=? WHERE id=?", blob, model, *id)
		if err != nil {
			return receipt, err
		}
	} else if input.RestoreRevision != nil {
		_, err = tx.ExecContext(ctx, `UPDATE chunks SET embedding=(SELECT embedding FROM memory_revisions WHERE memory_id=? AND revision=?),embedding_model=COALESCE((SELECT embedding_model FROM memory_revisions WHERE memory_id=? AND revision=?),'') WHERE id=?`, *id, *input.RestoreRevision, *id, *input.RestoreRevision, *id)
		if err != nil {
			return receipt, err
		}
	}
	newRecord, err := getInTx(ctx, tx, input.Scope, *id, nil)
	if err != nil {
		return receipt, err
	}
	if newRecord == nil {
		return receipt, errors.New("memory_not_found")
	}
	if err = snapshot(ctx, tx, *newRecord); err != nil {
		return receipt, err
	}
	if err = setFacetTx(ctx, tx, input.Scope, *id, input.Area, input.Everywhere); err != nil {
		return receipt, err
	}
	if !newRecord.Archived && newRecord.Purpose == "handoff" {
		if err = retireHandoffs(ctx, tx, input.Scope, scopeKey, *id, moveSource, input.Provenance); err != nil {
			return receipt, err
		}
	}
	return acknowledge(ctx, tx, input.RequestID, fingerprint, Receipt{*id, revision, false})
}

// projectWide returns the project-wide scope when scope narrows a project to a
// device or platform.
func projectWide(scope Scope) (Scope, bool) {
	if scope.Legacy || scope.Project == nil || (scope.Device == nil && scope.Platform == nil) {
		return Scope{}, false
	}
	return Scope{Project: scope.Project}, true
}

// projectWideHandoff finds memory id when an agent names it with the session
// scope that saved it: a new project handoff drops device and platform before
// storing, so the agent's own scope no longer matches. Only a project-wide
// handoff in the same project qualifies; anything else stays not found.
func projectWideHandoff(ctx context.Context, tx *sql.Tx, scope Scope, id int64) (*Record, error) {
	wide, ok := projectWide(scope)
	if !ok {
		return nil, nil
	}
	record, err := getInTx(ctx, tx, wide, id, nil)
	if err != nil || record == nil || record.Purpose != "handoff" {
		return nil, err
	}
	return record, nil
}

// checkDuplicate refuses a change that would make a second active memory with
// the same exact identity in a scope, which idx_memory_exact allows only once.
func checkDuplicate(ctx context.Context, tx *sql.Tx, scopeKey, memoryType, purpose string, confirmed bool, contentHash string, except int64) error {
	var other int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM chunks WHERE kind='memory' AND archived=0 AND memory_scope=? AND memory_scope!='legacy' AND memory_type=? AND purpose=? AND confirmed=? AND content_hash=? AND id<>?`, scopeKey, memoryType, purpose, confirmed, contentHash, except).Scan(&other)
	if err == nil {
		return fmt.Errorf("duplicate_conflict: memory %d already has this text", other)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

// maxHandoffChars bounds a handoff so startup context stays short.
const maxHandoffChars = 600

// retireHandoffs archives the earlier active handoffs that a new handoff
// replaces, inside the same transaction. A project-wide handoff replaces every
// handoff in its project whatever their device or platform (earlier releases
// stored some per device). Any other handoff, such as a restored per-device
// one, replaces only its exact scope, so it never hides the project-wide
// handoff from other devices. Archiving adds a revision rather than deleting,
// so the owner can still read or restore a replaced handoff. Its provenance
// names the replacing record. A nonzero keep is a move's source, which the
// move archives itself.
func retireHandoffs(ctx context.Context, tx *sql.Tx, scope Scope, scopeKey string, replacement, keep int64, by Provenance) error {
	var project *string
	if scope.Device == nil && scope.Platform == nil {
		project = scope.Project
	}
	// A scope that is not JSON (legacy or damaged) never matches a project, and
	// CASE keeps json_extract from failing on it whatever order SQLite
	// evaluates the predicates in.
	rows, err := tx.QueryContext(ctx, `SELECT id,memory_scope FROM chunks WHERE kind='memory' AND archived=0 AND purpose='handoff' AND id NOT IN (?,?)
 AND (memory_scope=? OR (? IS NOT NULL AND json_extract(CASE WHEN json_valid(memory_scope) THEN memory_scope ELSE '{}' END,'$.project')=?))`, replacement, keep, scopeKey, project, project)
	if err != nil {
		return err
	}
	type stored struct {
		id  int64
		raw string
	}
	var olds []stored
	for rows.Next() {
		var old stored
		if err := rows.Scan(&old.id, &old.raw); err != nil {
			rows.Close()
			return err
		}
		olds = append(olds, old)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	// Reload each candidate by ID in its stored scope text, which may order
	// keys differently from Scope.Key; skip one that is no longer there.
	reload := func(old stored) (*Record, error) {
		record, err := scanRecord(tx.QueryRowContext(ctx, "SELECT "+recordColumns+" FROM chunks WHERE id=? AND kind='memory' AND memory_scope=?", old.id, old.raw))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return &record, err
	}
	now := time.Now().UTC().Format("2006-01-02T15:04:05.999999-07:00")
	for _, stored := range olds {
		id := stored.id
		old, err := reload(stored)
		if err != nil {
			return err
		}
		if old == nil {
			continue
		}
		// The replaced handoff keeps its outside_content flag, as any archive does.
		provenanceJSON, err := canonicalJSON(Provenance{Harness: by.Harness, Device: by.Device, Source: fmt.Sprintf("Replaced by handoff %d", replacement),
			OutsideContent: by.OutsideContent || old.Provenance.OutsideContent})
		if err != nil {
			return err
		}
		if err := snapshot(ctx, tx, *old); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE chunks SET archived=1,revision=revision+1,updated_at=?,provenance=? WHERE id=? AND revision=?", now, string(provenanceJSON), id, old.Revision); err != nil {
			return err
		}
		current, err := reload(stored)
		if err != nil {
			return err
		}
		if current == nil {
			return errors.New("memory_not_found")
		}
		if err := snapshot(ctx, tx, *current); err != nil {
			return err
		}
	}
	return nil
}

// Store vectors as little-endian float32 values; Search checks the byte
// length against the query dimensions before decoding.
func vectorBlob(vector []float32) []byte {
	blob := make([]byte, len(vector)*4)
	for i, value := range vector {
		binary.LittleEndian.PutUint32(blob[4*i:], math.Float32bits(value))
	}
	return blob
}

func firstRunes(value string, count int) string {
	if utf8.RuneCountInString(value) <= count {
		return value
	}
	for i := range value {
		if count == 0 {
			return value[:i]
		}
		count--
	}
	return value
}

// Archive changes visibility at the expected revision and records both
// versions in history. The Archived flag selects archive or restore; request
// IDs give retries the same receipt.
func (w *Writer) Archive(ctx context.Context, input ArchiveInput) (receipt Receipt, err error) {
	if _, err = input.Scope.Key(); err != nil {
		return receipt, err
	}
	if err = validateProvenance(input.Provenance); err != nil {
		return receipt, err
	}
	if err = checkRequestID(input.RequestID); err != nil {
		return receipt, err
	}
	fingerprint, err := digest(input)
	if err != nil {
		return receipt, err
	}
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return receipt, err
	}
	defer commitOrRollback(tx, &err)
	return archiveTx(ctx, tx, input, fingerprint)
}

// archiveTx changes visibility inside the caller's transaction. Restoring a
// handoff makes it the scope's current handoff, so the others are archived.
func archiveTx(ctx context.Context, tx *sql.Tx, input ArchiveInput, fingerprint string) (receipt Receipt, err error) {
	if previous, replayErr := replay(ctx, tx, input.RequestID, fingerprint); replayErr != nil {
		return receipt, replayErr
	} else if previous != nil {
		return *previous, nil
	}
	old, err := getInTx(ctx, tx, input.Scope, input.ID, nil)
	if err != nil {
		return receipt, err
	}
	if old == nil {
		if old, err = projectWideHandoff(ctx, tx, input.Scope, input.ID); err != nil {
			return receipt, err
		}
		if old != nil {
			input.Scope = old.Scope
		}
	}
	if old == nil {
		return receipt, errors.New("memory_not_found")
	}
	if old.Revision != input.ExpectedRevision {
		return receipt, fmt.Errorf("revision_conflict: current revision %d", old.Revision)
	}
	if old.Archived && !input.Archived {
		var scopeKey, memoryType, purpose, contentHash string
		var confirmed bool
		if err = tx.QueryRowContext(ctx, "SELECT memory_scope,memory_type,purpose,confirmed,content_hash FROM chunks WHERE id=?", old.ID).Scan(&scopeKey, &memoryType, &purpose, &confirmed, &contentHash); err != nil {
			return receipt, err
		}
		if err = checkDuplicate(ctx, tx, scopeKey, memoryType, purpose, confirmed, contentHash, old.ID); err != nil {
			return receipt, err
		}
	}
	if err = snapshot(ctx, tx, *old); err != nil {
		return receipt, err
	}
	// Archiving changes whether a memory loads, not where its text came from,
	// so an archiver that did not set outside_content keeps the memory's flag.
	// The fingerprint above still covers only what the caller sent.
	provenance := input.Provenance
	provenance.OutsideContent = provenance.OutsideContent || old.Provenance.OutsideContent
	provenanceJSON, err := canonicalJSON(provenance)
	if err != nil {
		return receipt, err
	}
	now := time.Now().UTC().Format("2006-01-02T15:04:05.999999-07:00")
	result, err := tx.ExecContext(ctx, "UPDATE chunks SET archived=?,revision=revision+1,updated_at=?,provenance=? WHERE id=? AND revision=?", input.Archived, now, string(provenanceJSON), input.ID, old.Revision)
	if err != nil {
		return receipt, err
	}
	changed, _ := result.RowsAffected()
	if changed != 1 {
		return receipt, errors.New("revision_conflict: concurrent update")
	}
	current, err := getInTx(ctx, tx, input.Scope, input.ID, nil)
	if err != nil {
		return receipt, err
	}
	if current == nil {
		return receipt, errors.New("memory_not_found")
	}
	if err = snapshot(ctx, tx, *current); err != nil {
		return receipt, err
	}
	if !input.Archived && current.Purpose == "handoff" {
		scopeKey, keyErr := current.Scope.Key()
		if keyErr != nil {
			return receipt, keyErr
		}
		if err = retireHandoffs(ctx, tx, current.Scope, scopeKey, input.ID, 0, input.Provenance); err != nil {
			return receipt, err
		}
	}
	return acknowledge(ctx, tx, input.RequestID, fingerprint, Receipt{input.ID, old.Revision + 1, false})
}

// MoveInput moves a memory to another place: the full target project, device
// and platform, where nil means every project, device or platform.
type MoveInput struct {
	ID               int64      `json:"id"`
	ExpectedRevision int64      `json:"expected_revision"`
	Project          *string    `json:"project"`
	Device           *string    `json:"device"`
	Platform         *string    `json:"platform"`
	RequestID        string     `json:"request_id"`
	Provenance       Provenance `json:"provenance"`
}

// Move saves a copy of a memory at the other scope, with the same text,
// purpose, confirmation and original provenance, and archives the original
// with a note naming the copy, in one transaction. A moved handoff becomes the
// target's current handoff, so the one there is archived as replaced. A stale
// revision, the memory's own place, or a target that already holds the same
// memory changes nothing. Retries with the same request ID replay.
func (w *Writer) Move(ctx context.Context, input MoveInput, vector []float32, model string) (receipt Receipt, err error) {
	if err = validateProvenance(input.Provenance); err != nil {
		return receipt, err
	}
	if strings.TrimSpace(input.RequestID) == "" || len(input.RequestID) > 100 || input.ID < 1 || input.ExpectedRevision < 1 {
		return receipt, errors.New("invalid move request")
	}
	fingerprint, err := digest(input)
	if err != nil {
		return receipt, err
	}
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return receipt, err
	}
	defer commitOrRollback(tx, &err)
	if previous, replayErr := replay(ctx, tx, input.RequestID, fingerprint); replayErr != nil {
		return receipt, replayErr
	} else if previous != nil {
		return *previous, nil
	}
	var scopeJSON string
	if err = tx.QueryRowContext(ctx, "SELECT memory_scope FROM chunks WHERE id=? AND kind='memory'", input.ID).Scan(&scopeJSON); errors.Is(err, sql.ErrNoRows) {
		return receipt, errors.New("memory_not_found")
	} else if err != nil {
		return receipt, err
	}
	var source Scope
	if err = json.Unmarshal([]byte(scopeJSON), &source); err != nil {
		return receipt, err
	}
	old, err := getInTx(ctx, tx, source, input.ID, nil)
	if err != nil {
		return receipt, err
	}
	if old == nil {
		return receipt, errors.New("memory_not_found")
	}
	if old.Archived || old.Revision != input.ExpectedRevision {
		return receipt, fmt.Errorf("revision_conflict: current revision %d", old.Revision)
	}
	target := Scope{Project: input.Project, Device: input.Device, Platform: input.Platform}
	if err = target.durableProject(); err != nil {
		return receipt, fmt.Errorf("invalid move target: %w", err)
	}
	targetKey, err := target.Key()
	if err != nil {
		return receipt, fmt.Errorf("invalid move target: %w", err)
	}
	if targetKey == scopeJSON || old.Scope.Legacy {
		return receipt, errors.New("invalid move target: move to another place")
	}
	copyInput := WriteInput{Scope: target, Content: old.Content, Title: &old.Title, Tags: &old.Tags, MemoryType: &old.MemoryType,
		Purpose: old.Purpose, Confirmed: old.Confirmed, Provenance: old.Provenance, RequestID: input.RequestID + ":copy", Key: old.Key}
	if old.Key != nil {
		// A key is unique per scope, archived rows included. Moving onto an
		// archived holder (often this memory's own earlier place) revives it as
		// a new revision; an active holder is a different memory.
		var holder, holderRevision int64
		var holderArchived bool
		queryErr := tx.QueryRowContext(ctx, "SELECT id,revision,archived FROM chunks WHERE kind='memory' AND memory_scope=? AND preference_key=?", targetKey, *old.Key).Scan(&holder, &holderRevision, &holderArchived)
		switch {
		case queryErr == nil && !holderArchived:
			return receipt, errors.New("move_target_exists: a memory with this key already exists there")
		case queryErr == nil:
			copyInput.ID, copyInput.ExpectedRevision = &holder, &holderRevision
		case !errors.Is(queryErr, sql.ErrNoRows):
			return receipt, queryErr
		}
	}
	copyFingerprint, err := digest(copyInput)
	if err != nil {
		return receipt, err
	}
	copied, err := writeTx(ctx, tx, copyInput, targetKey, copyFingerprint, vector, model, old.ID)
	if err != nil {
		return receipt, err
	}
	if copied.Deduplicated {
		return receipt, errors.New("move_target_exists: the same memory already exists there")
	}
	if err = copyFacetTx(ctx, tx, old.ID, copied.ID, copyInput.Scope); err != nil {
		return receipt, err
	}
	note := input.Provenance
	note.Source = fmt.Sprintf("Moved to memory %d", copied.ID)
	archiveInput := ArchiveInput{Scope: old.Scope, ID: old.ID, ExpectedRevision: old.Revision, Archived: true, RequestID: input.RequestID + ":archive", Provenance: note}
	archiveFingerprint, err := digest(archiveInput)
	if err != nil {
		return receipt, err
	}
	if _, err = archiveTx(ctx, tx, archiveInput, archiveFingerprint); err != nil {
		return receipt, err
	}
	return acknowledge(ctx, tx, input.RequestID, fingerprint, copied)
}
