package service

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/MylesMCook/grasshopper/internal/memory"
)

// The page is public so a browser can open it without putting a bearer token
// in a URL or cookie. It contains no memory data; the API still requires auth.
//
//go:embed visualizer/index.html visualizer/*.js visualizer/style.css visualizer/favicon.svg visualizer/*.woff2
var visualizerFiles embed.FS

func visualizerAsset(w http.ResponseWriter, r *http.Request, styleHashes []string) bool {
	var filename, contentType string
	switch r.URL.Path {
	case "/visualizer", "/visualizer/":
		filename, contentType = "index.html", "text/html; charset=utf-8"
	case "/visualizer/app.js":
		filename, contentType = "app.js", "text/javascript; charset=utf-8"
	case "/visualizer/theme-init.js":
		filename, contentType = "theme-init.js", "text/javascript; charset=utf-8"
	case "/visualizer/theme.js":
		filename, contentType = "theme.js", "text/javascript; charset=utf-8"
	case "/visualizer/style.css":
		filename, contentType = "style.css", "text/css; charset=utf-8"
	case "/visualizer/favicon.svg":
		filename, contentType = "favicon.svg", "image/svg+xml"
	case "/visualizer/newsreader-latin.woff2":
		filename, contentType = "newsreader-latin.woff2", "font/woff2"
	case "/visualizer/paper-mono.woff2":
		filename, contentType = "paper-mono.woff2", "font/woff2"
	case "/visualizer/geist-mono-latin.woff2":
		filename, contentType = "geist-mono-latin.woff2", "font/woff2"
	default:
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", staticCSP(styleHashes, filename == "index.html"))
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return true
	}
	contents, err := visualizerFiles.ReadFile("visualizer/" + filename)
	if err != nil {
		http.Error(w, "visualizer unavailable", http.StatusInternalServerError)
		return true
	}
	w.Header().Set("Content-Type", contentType)
	_, _ = w.Write(contents)
	return true
}

// Owner reads never write or re-embed stored records. Search shares the MCP
// inference gate; a failed query embedding falls back to disclosed lexical recall.
func visualizerSearch(backend Backend, embedQuery func(context.Context, string) ([]float32, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Scope memory.BrowseScope `json:"scope"`
			Query string             `json:"query"`
		}
		if !decodeVisualizerRead(w, r, &input) {
			return
		}
		if _, err := input.Scope.Key(); err != nil || input.Scope.Legacy || strings.TrimSpace(input.Query) == "" || len(input.Query) > 4096 {
			http.Error(w, "invalid search", http.StatusBadRequest)
			return
		}
		vector, err := embedQuery(r.Context(), input.Query)
		if err != nil {
			vector = nil
		}
		page, devices, projects, err := backend.Store.BrowseSearch(r.Context(), input.Scope, input.Query, vector, backend.Model, 100, 32768)
		var titles map[int64]string
		if err == nil {
			devices, err = visualizerDevices(r.Context(), backend.Store, devices)
		}
		if err == nil {
			titles, err = omittedTitles(r.Context(), backend.Store, page)
		}
		if err == nil {
			err = backend.Store.AttachReviews(r.Context(), page.Records)
		}
		if err != nil {
			if strings.HasPrefix(err.Error(), "invalid") {
				http.Error(w, "invalid search filters", http.StatusBadRequest)
				return
			}
			http.Error(w, "search unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(struct {
			memory.Page
			Devices       []string         `json:"devices"`
			Projects      []string         `json:"projects"`
			OmittedTitles map[int64]string `json:"omitted_titles"`
			SemanticReady bool             `json:"semantic_ready"`
		}{page, devices, projects, titles, vector != nil})
	}
}

func visualizerRecord(store *memory.Writer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Scope    memory.BrowseScope `json:"scope"`
			ID       int64              `json:"id"`
			Revision *int64             `json:"revision,omitempty"`
		}
		if !decodeVisualizerRead(w, r, &input) {
			return
		}
		if _, err := input.Scope.Key(); err != nil || input.Scope.Legacy || input.ID < 1 || (input.Revision != nil && *input.Revision < 1) {
			http.Error(w, "invalid record request", http.StatusBadRequest)
			return
		}
		record, err := store.BrowseGet(r.Context(), input.Scope, input.ID, input.Revision)
		if err != nil {
			http.Error(w, "record unavailable", http.StatusServiceUnavailable)
			return
		}
		if record == nil {
			http.Error(w, "memory not found", http.StatusNotFound)
			return
		}
		facets := []memory.Record{*record}
		if err := store.AttachFacets(r.Context(), facets); err != nil {
			http.Error(w, "record unavailable", http.StatusServiceUnavailable)
			return
		}
		if err := store.AttachReviews(r.Context(), facets); err != nil {
			http.Error(w, "record unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(facets[0])
	}
}

func decodeVisualizerRead(w http.ResponseWriter, r *http.Request, input any, limit ...int64) bool {
	maximum := int64(32768)
	if len(limit) > 0 {
		maximum = limit[0]
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maximum))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(input); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return false
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return false
	}
	return true
}

func staticCSP(styleHashes []string, document bool) string {
	styleSource := "'self'"
	if document {
		for _, hash := range styleHashes {
			styleSource += " '" + hash + "'"
		}
	}
	return "default-src 'none'; script-src 'self'; style-src " + styleSource + "; font-src 'self'; img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
}

// Device choices include active connections even before they have scoped
// memories. Saved-memory choices retain their project/platform filtering;
// connection names carry no such scope and do not widen record retrieval.
func visualizerDevices(ctx context.Context, store *memory.Writer, devices []string) ([]string, error) {
	tokens, err := store.ListClientTokens(ctx)
	if err != nil {
		return nil, err
	}
	for _, token := range tokens {
		if token.RevokedAt == nil {
			devices = append(devices, token.Device)
		}
	}
	slices.Sort(devices)
	return slices.Compact(devices), nil
}

// serverInfo is what the owner's view reports about the running service.
type serverInfo struct {
	Version  string `json:"version"`
	Model    string `json:"model"`
	Active   int    `json:"memories"`
	Archived int    `json:"archived"`
}

func visualizerContext(store *memory.Writer, version, model string) http.HandlerFunc {
	pager := &ownerPager{snapshots: make(map[string]ownerSnapshot)}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		input := ownerListInput{}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&input); err != nil {
			http.Error(w, "invalid scope", http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
			http.Error(w, "invalid scope", http.StatusBadRequest)
			return
		}
		scope := input.BrowseScope
		if _, err := scope.Key(); err != nil || scope.Legacy {
			http.Error(w, "invalid scope", http.StatusBadRequest)
			return
		}
		page, devices, projects, next, total, err := pager.page(r.Context(), store, input)
		var titles map[int64]string
		var review, archived int
		if err == nil {
			devices, err = visualizerDevices(r.Context(), store, devices)
		}
		if err == nil {
			titles, err = omittedTitles(r.Context(), store, page)
		}
		if err == nil {
			err = store.AttachFacets(r.Context(), page.Records)
		}
		if err == nil {
			err = store.AttachReviews(r.Context(), page.Records)
		}
		if err == nil {
			page.Areas, err = store.Areas(r.Context())
		}
		if err == nil {
			review, archived, err = store.BrowseCounts(r.Context(), scope)
		}
		info := serverInfo{Version: version, Model: model}
		if err == nil {
			info.Active, info.Archived, err = store.Totals(r.Context())
		}
		if err != nil {
			if strings.Contains(err.Error(), "cursor") || strings.Contains(err.Error(), "invalid") || strings.Contains(err.Error(), "snapshot limit") {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			http.Error(w, "context unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		writeOwnerJSON(w, r, store, struct {
			memory.Page
			Devices       []string         `json:"devices"`
			Projects      []string         `json:"projects"`
			OmittedTitles map[int64]string `json:"omitted_titles"`
			Review        int              `json:"review_count"`
			Archived      int              `json:"archived_count"`
			Server        serverInfo       `json:"server"`
			Next          string           `json:"next"`
			Total         int              `json:"total"`
		}{page, devices, projects, titles, review, archived, info, next, total})
	}
}

// omittedTitles names records a size-limited page left out. The titles travel
// beside the page rather than inside it, so agent-facing references keep their
// existing shape.
func omittedTitles(ctx context.Context, store *memory.Writer, page memory.Page) (map[int64]string, error) {
	return store.Titles(ctx, page.OmittedIDs)
}

// The owner's actions are attributed to the memory view, not to an agent.
var ownerProvenance = memory.Provenance{Harness: "memory-view", Device: "owner browser", Source: "Owner action in the memory view"}

// reviewHarness marks the owner's writes made through a review grant.
const reviewHarness = "owner-review"

// reviewerKey marks a request authorized by a review grant. Its value is the
// granted credential's device ID.
type reviewerKey struct{}

// reviewer returns the device of a review client, or "" for the owner's own
// browser session or master bearer.
func reviewer(r *http.Request) string {
	device, _ := r.Context().Value(reviewerKey{}).(string)
	return device
}

// actorProvenance attributes an owner write. Writes through a review grant
// are the owner's, made in that device's app, so the view counts them as the
// owner's and names the device.
func actorProvenance(r *http.Request) memory.Provenance {
	if device := reviewer(r); device != "" {
		return memory.Provenance{Harness: reviewHarness, Device: device, Source: "Owner action in " + device}
	}
	return ownerProvenance
}

type ownerSave func(context.Context, memory.WriteInput) (memory.Receipt, bool, error)

// visualizerUpdate saves the owner's text as a new revision and confirms it.
// The exact stored scope, tags, type and key come from the record itself, so
// a client cannot redirect a write to another scope. A historical restore
// accepts only its revision ID; the writer restores the snapshot atomically.
func visualizerUpdate(store *memory.Writer, save ownerSave, audit *auditLog) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Action           string `json:"action"`
			ID               int64  `json:"id"`
			ExpectedRevision int64  `json:"expected_revision"`
			Title            string `json:"title"`
			Content          string `json:"content"`
			Purpose          string `json:"purpose"`
			RequestID        string `json:"request_id"`
			RestoreRevision  *int64 `json:"restore_revision"`
		}
		if !decodeVisualizerRead(w, r, &input, 65536) {
			return
		}
		if input.ID < 1 || input.ExpectedRevision < 1 {
			http.Error(w, "invalid memory update", http.StatusBadRequest)
			return
		}
		current, err := store.RecordByID(r.Context(), input.ID, nil)
		if err != nil {
			http.Error(w, "memory unavailable", http.StatusServiceUnavailable)
			return
		}
		if current == nil {
			http.Error(w, "memory not found", http.StatusNotFound)
			return
		}
		if current.Archived {
			ownerConflict(w, r, store, input.ID, "archived")
			return
		}
		if input.RestoreRevision != nil {
			if *input.RestoreRevision < 1 || *input.RestoreRevision >= input.ExpectedRevision || input.Title != "" || input.Content != "" || input.Purpose != "" {
				http.Error(w, "invalid revision restore", http.StatusBadRequest)
				return
			}
			prior, err := store.RecordByID(r.Context(), input.ID, input.RestoreRevision)
			if err != nil {
				http.Error(w, "memory unavailable", http.StatusServiceUnavailable)
				return
			}
			if prior == nil {
				http.Error(w, "revision not found", http.StatusNotFound)
				return
			}
			// Scope and key are immutable. Taking purpose from the requested
			// snapshot keeps an identical retry stable after restoration changes
			// the current title, tags, type or purpose. The writer restores them.
			receipt, _, err := save(r.Context(), memory.WriteInput{
				Scope: current.Scope, Purpose: prior.Purpose, Confirmed: true, Provenance: actorProvenance(r),
				RequestID: input.RequestID, Key: current.Key, ID: &input.ID,
				ExpectedRevision: &input.ExpectedRevision, RestoreRevision: input.RestoreRevision,
			})
			if err == nil {
				audit.event("owner_write", r, auditFields{action: "restore_revision", id: receipt.ID, revision: receipt.Revision, requestID: input.RequestID})
			}
			ownerWriteResult(w, r, store, input.ID, receipt, err)
			return
		}
		provenance := actorProvenance(r)
		if input.Action != "" && input.Action != "edit" && input.Action != "confirm" {
			http.Error(w, "invalid update action", http.StatusBadRequest)
			return
		}
		if input.Action == "confirm" {
			if input.Title != "" || input.Content != "" || input.Purpose != "" {
				http.Error(w, "confirm accepts no edited fields", http.StatusBadRequest)
				return
			}
			// Use the requested revision, not the mutable current record: an
			// identical retry must generate the same writer fingerprint.
			prior, err := store.RecordByID(r.Context(), input.ID, &input.ExpectedRevision)
			if err != nil || prior == nil {
				http.Error(w, "revision unavailable", http.StatusBadRequest)
				return
			}
			current = prior
			input.Title, input.Content, input.Purpose = prior.Title, prior.Content, prior.Purpose
			provenance = prior.Provenance
		}
		// The owner always sends the title; an empty one means derive it.
		receipt, _, err := save(r.Context(), memory.WriteInput{
			Scope: current.Scope, Content: input.Content, Title: &input.Title, Tags: &current.Tags, MemoryType: &current.MemoryType,
			Purpose: input.Purpose, Confirmed: true, Provenance: provenance, RequestID: input.RequestID,
			Key: current.Key, ID: &input.ID, ExpectedRevision: &input.ExpectedRevision,
		})
		if err == nil {
			action := "edit"
			if input.Action == "confirm" {
				action = "confirm"
			}
			audit.event("owner_write", r, auditFields{action: action, id: receipt.ID, revision: receipt.Revision, requestID: input.RequestID})
		}
		ownerWriteResult(w, r, store, input.ID, receipt, err)
	}
}

// visualizerCreate saves a new memory the owner writes, already kept, for
// every project or one durable project. Owner-written memories are
// preferences: rules the owner wants agents to follow.
func visualizerCreate(store *memory.Writer, save ownerSave, audit *auditLog) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Project   *string `json:"project"`
			Title     string  `json:"title"`
			Content   string  `json:"content"`
			RequestID string  `json:"request_id"`
		}
		if !decodeVisualizerRead(w, r, &input, 65536) {
			return
		}
		scope := memory.Scope{Project: input.Project}
		if _, err := scope.Key(); err != nil {
			http.Error(w, "invalid project", http.StatusBadRequest)
			return
		}
		// An empty title means derive it, as in an edit.
		receipt, _, err := save(r.Context(), memory.WriteInput{
			Scope: scope, Content: input.Content, Title: &input.Title,
			Purpose: "preference", Confirmed: true, Provenance: actorProvenance(r), RequestID: input.RequestID,
		})
		if err == nil {
			audit.event("owner_write", r, auditFields{action: "create", id: receipt.ID, revision: receipt.Revision, requestID: input.RequestID})
		}
		ownerWriteResult(w, r, store, 0, receipt, err)
	}
}

// visualizerMove moves a memory to another project, device or platform. The
// writer copies it (same text, purpose, confirmation and original source) and
// archives the original in one transaction, so a failed or stale move changes
// nothing and a retry with the same request ID replays.
func visualizerMove(store *memory.Writer, move func(context.Context, memory.MoveInput, string) (memory.Receipt, error), audit *auditLog) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			ID               int64           `json:"id"`
			ExpectedRevision int64           `json:"expected_revision"`
			Project          *string         `json:"project"`
			Device           json.RawMessage `json:"device"`
			Platform         json.RawMessage `json:"platform"`
			RequestID        string          `json:"request_id"`
		}
		if !decodeVisualizerRead(w, r, &input) {
			return
		}
		if input.ID < 1 || input.ExpectedRevision < 1 || strings.TrimSpace(input.RequestID) == "" || len(input.RequestID) > 100 {
			http.Error(w, "invalid move request", http.StatusBadRequest)
			return
		}
		source, err := store.RecordByID(r.Context(), input.ID, &input.ExpectedRevision)
		if err != nil {
			http.Error(w, "memory unavailable", http.StatusServiceUnavailable)
			return
		}
		if source == nil {
			ownerConflict(w, r, store, input.ID, "revision_conflict")
			return
		}
		// A device or platform left out of the request stays as the memory has it.
		device, deviceErr := restriction(input.Device, source.Scope.Device)
		platform, platformErr := restriction(input.Platform, source.Scope.Platform)
		if deviceErr != nil || platformErr != nil {
			http.Error(w, "invalid move request", http.StatusBadRequest)
			return
		}
		receipt, err := move(r.Context(), memory.MoveInput{ID: input.ID, ExpectedRevision: input.ExpectedRevision, Project: input.Project, Device: device, Platform: platform, RequestID: input.RequestID, Provenance: actorProvenance(r)}, source.Content)
		switch {
		case err == nil:
			audit.event("owner_write", r, auditFields{action: "move", id: receipt.ID, revision: receipt.Revision, requestID: input.RequestID})
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_ = json.NewEncoder(w).Encode(struct {
				memory.Receipt
				MovedFrom int64 `json:"moved_from"`
			}{receipt, input.ID})
		case strings.HasPrefix(err.Error(), "invalid move"):
			http.Error(w, err.Error(), http.StatusBadRequest)
		case strings.HasPrefix(err.Error(), "move_target_exists"):
			ownerConflict(w, r, store, input.ID, "move_target_exists")
		default:
			ownerWriteResult(w, r, store, input.ID, receipt, err)
		}
	}
}

// restriction reads an optional device or platform: absent keeps current, null
// clears it, and a string sets it.
func restriction(raw json.RawMessage, current *string) (*string, error) {
	if len(raw) == 0 {
		return current, nil
	}
	var value *string
	return value, json.Unmarshal(raw, &value)
}

// visualizerArchive hides or restores a memory at an expected revision.
func visualizerArchive(store *memory.Writer, audit *auditLog) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			ID               int64  `json:"id"`
			ExpectedRevision int64  `json:"expected_revision"`
			Archived         bool   `json:"archived"`
			RequestID        string `json:"request_id"`
		}
		if !decodeVisualizerRead(w, r, &input) {
			return
		}
		if input.ID < 1 || input.ExpectedRevision < 1 {
			http.Error(w, "invalid archive request", http.StatusBadRequest)
			return
		}
		current, err := store.RecordByID(r.Context(), input.ID, nil)
		if err != nil {
			http.Error(w, "memory unavailable", http.StatusServiceUnavailable)
			return
		}
		if current == nil {
			http.Error(w, "memory not found", http.StatusNotFound)
			return
		}
		// Archiving changes only whether a memory loads, so it keeps its author
		// (the audit log records the owner). The requested revision, not the
		// mutable current one, keeps an identical retry's fingerprint stable.
		provenance := actorProvenance(r)
		if prior, err := store.RecordByID(r.Context(), input.ID, &input.ExpectedRevision); err == nil && prior != nil {
			provenance = prior.Provenance
			// A handoff replacement or a move records who did it, not who wrote the
			// memory, so take the author from the revision before that archive.
			if strings.HasPrefix(provenance.Source, "Replaced by handoff") || strings.HasPrefix(provenance.Source, "Moved to memory") {
				provenance = actorProvenance(r)
				before := prior.Revision - 1
				if before >= 1 {
					if earlier, err := store.RecordByID(r.Context(), input.ID, &before); err == nil && earlier != nil {
						provenance = earlier.Provenance
					}
				}
			}
		}
		receipt, err := store.Archive(r.Context(), memory.ArchiveInput{Scope: current.Scope, ID: input.ID, ExpectedRevision: input.ExpectedRevision, Archived: input.Archived, RequestID: input.RequestID, Provenance: provenance})
		if err == nil {
			action := "archive"
			if !input.Archived {
				action = "unarchive"
			}
			audit.event("owner_write", r, auditFields{action: action, id: receipt.ID, revision: receipt.Revision, requestID: input.RequestID})
		}
		ownerWriteResult(w, r, store, input.ID, receipt, err)
	}
}

// visualizerReview is the owner's Keep on a kept decision or lesson that came
// due for review. It marks the memory reviewed at the revision the owner saw
// without adding a revision; repeating it only moves the review time.
func visualizerReview(store *memory.Writer, audit *auditLog) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			ID               int64  `json:"id"`
			ExpectedRevision int64  `json:"expected_revision"`
			RequestID        string `json:"request_id"`
		}
		if !decodeVisualizerRead(w, r, &input) {
			return
		}
		if input.ID < 1 || input.ExpectedRevision < 1 {
			http.Error(w, "invalid review request", http.StatusBadRequest)
			return
		}
		err := store.MarkReviewed(r.Context(), input.ID, input.ExpectedRevision)
		switch {
		case err == nil:
			audit.event("owner_write", r, auditFields{action: "review", id: input.ID, revision: input.ExpectedRevision, requestID: input.RequestID})
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_ = json.NewEncoder(w).Encode(memory.Receipt{ID: input.ID, Revision: input.ExpectedRevision})
		case strings.HasPrefix(err.Error(), "not_reviewable"):
			http.Error(w, err.Error(), http.StatusBadRequest)
		default:
			ownerWriteResult(w, r, store, input.ID, memory.Receipt{}, err)
		}
	}
}

func ownerWriteResult(w http.ResponseWriter, r *http.Request, store *memory.Writer, id int64, receipt memory.Receipt, err error) {
	switch {
	case err == nil:
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(receipt)
	case strings.HasPrefix(err.Error(), "revision_conflict"):
		ownerConflict(w, r, store, id, "revision_conflict")
	case strings.HasPrefix(err.Error(), "idempotency_conflict"):
		ownerConflict(w, r, store, id, "idempotency_conflict")
	case strings.HasPrefix(err.Error(), "duplicate_conflict"), strings.HasPrefix(err.Error(), "dedup_key_conflict"):
		ownerConflict(w, r, store, id, "duplicate_conflict")
	case strings.HasPrefix(err.Error(), "revision_not_found"):
		http.Error(w, "revision not found", http.StatusNotFound)
	case strings.HasPrefix(err.Error(), "memory_not_found"):
		http.Error(w, "memory not found", http.StatusNotFound)
	case strings.HasPrefix(err.Error(), "content must be"), strings.HasPrefix(err.Error(), "invalid purpose"), strings.HasPrefix(err.Error(), "project must use"),
		strings.HasPrefix(err.Error(), "metadata too large"), strings.HasPrefix(err.Error(), "request_id must"), strings.HasPrefix(err.Error(), "handoff is"):
		http.Error(w, err.Error(), http.StatusBadRequest)
	default:
		http.Error(w, "memory not saved", http.StatusServiceUnavailable)
	}
}

// ownerConflict rejects a stale or contradictory change without writing and
// returns the record as it now stands, so the owner can reconcile.
func ownerConflict(w http.ResponseWriter, r *http.Request, store *memory.Writer, id int64, reason string) {
	current, err := store.RecordByID(r.Context(), id, nil)
	if err != nil {
		http.Error(w, "memory unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(struct {
		Error   string         `json:"error"`
		Current *memory.Record `json:"current"`
	}{reason, current})
}

// visualizerStartup previews the startup context the service would send an
// agent for one exact scope and one of the two budgets its clients use.
func visualizerStartup(store *memory.Writer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Scope  memory.Scope `json:"scope"`
			Budget int          `json:"budget"`
		}
		if !decodeVisualizerRead(w, r, &input) {
			return
		}
		if _, err := input.Scope.Key(); err != nil || input.Scope.Legacy || (input.Budget != 12000 && input.Budget != 3000) {
			http.Error(w, "invalid startup preview", http.StatusBadRequest)
			return
		}
		preview, err := store.StartupPreview(r.Context(), input.Scope, input.Budget)
		if err != nil {
			http.Error(w, "startup preview unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		writeOwnerJSON(w, r, store, preview)
	}
}
