package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MylesMCook/grasshopper/internal/memory"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const reviewToken = "synthetic-review-client-token-0123456789"

// deviceCall sends a request with a paired device bearer. An empty origin
// sends no Origin header, as a server-side review client does.
func deviceCall(t *testing.T, server *httptest.Server, token, method, path, body, origin string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

// ownerDevices manages devices as the owner, with the master bearer and Origin.
func ownerDevices(t *testing.T, server *httptest.Server, method, body string) (int, []byte) {
	t.Helper()
	return deviceCall(t, server, testToken, method, "/visualizer/api/devices", body, server.URL)
}

func setReview(t *testing.T, server *httptest.Server, id int64, on bool) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"id": id, "review": on})
	if status, data := ownerDevices(t, server, http.MethodPatch, string(raw)); status != http.StatusNoContent {
		t.Fatalf("set review %v: status=%d body=%s", on, status, data)
	}
}

func pairDevice(t *testing.T, store *memory.Writer, name, token string) memory.ClientToken {
	t.Helper()
	paired, err := store.AddClientToken(context.Background(), name, sha256.Sum256([]byte(token)))
	if err != nil {
		t.Fatal(err)
	}
	return paired
}

func connectionReview(t *testing.T, server *httptest.Server, token string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, server.URL+"/connection", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

type tokenTransport struct{ token string }

func (b tokenTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	copy := request.Clone(request.Context())
	copy.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(copy)
}

func clientSessionWithToken(t *testing.T, server *httptest.Server, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "grasshopper-test", Version: "0.1"}, nil)
	httpClient := &http.Client{Transport: tokenTransport{token}, Timeout: 5 * time.Second}
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: server.URL + "/mcp", HTTPClient: httpClient, MaxRetries: -1, DisableStandaloneSSE: true}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

type ownerRoute struct{ method, path, body string }

// excludedRequests are owner routes a review grant never opens. Device
// management targets another device, so a refusal cannot be mistaken for a
// device acting only on itself.
func excludedRequests(other int64) []ownerRoute {
	id := jsonNumber(other)
	return []ownerRoute{
		{http.MethodPost, "/visualizer/api/export", `{"all":true}`},
		{http.MethodPost, "/visualizer/api/areas/create", `{"name":"Work"}`},
		{http.MethodPost, "/visualizer/api/areas/project", `{"project":"id:x","areas":[]}`},
		{http.MethodPost, "/visualizer/api/session", `{}`},
		{http.MethodPost, "/visualizer/api/session/revoke-all", `{}`},
		{http.MethodGet, "/visualizer/api/pairings", ``},
		{http.MethodGet, "/visualizer/api/devices", ``},
		{http.MethodPatch, "/visualizer/api/devices", `{"id":` + id + `,"review":true}`},
		{http.MethodPatch, "/visualizer/api/devices", `{"device":"other","label":"Renamed"}`},
		{http.MethodDelete, "/visualizer/api/devices", `{"id":` + id + `}`},
	}
}

// reviewRequests are the owner routes a review grant opens, each with a valid
// request against the fixture database.
func reviewRequests(t *testing.T, store *memory.Writer) []ownerRoute {
	t.Helper()
	if err := store.CreateArea(context.Background(), "Work"); err != nil {
		t.Fatal(err)
	}
	confirm := agentSave(t, store, "review-routes-confirm", "Keep me", "A suggestion to keep.", "decision", false)
	archive := agentSave(t, store, "review-routes-archive", "Archive me", "A suggestion to discard.", "decision", false)
	move := agentSave(t, store, "review-routes-move", "Move me", "A rule for every project.", "decision", true)
	reviewed := agentSave(t, store, "review-routes-reviewed", "Still true", "A kept decision to review.", "decision", true)
	id := func(r memory.Receipt) string { return jsonNumber(r.ID) }
	rev := func(r memory.Receipt) string { return jsonNumber(r.Revision) }
	return []ownerRoute{
		{http.MethodPost, "/visualizer/api/context", `{"all_projects":true,"view":"review","limit":5}`},
		{http.MethodPost, "/visualizer/api/search", `{"scope":{"all_projects":true},"query":"suggestion"}`},
		{http.MethodPost, "/visualizer/api/record", `{"scope":{"all_projects":true},"id":` + id(confirm) + `}`},
		{http.MethodPost, "/visualizer/api/startup", `{"scope":{"project":"id:review"},"budget":12000}`},
		{http.MethodPost, "/visualizer/api/areas", `{"project":"id:review"}`},
		{http.MethodPost, "/visualizer/api/update", `{"action":"confirm","id":` + id(confirm) + `,"expected_revision":` + rev(confirm) + `,"request_id":"review-confirm"}`},
		{http.MethodPost, "/visualizer/api/archive", `{"id":` + id(archive) + `,"expected_revision":` + rev(archive) + `,"archived":true,"request_id":"review-archive"}`},
		{http.MethodPost, "/visualizer/api/move", `{"id":` + id(move) + `,"expected_revision":` + rev(move) + `,"project":null,"request_id":"review-move"}`},
		{http.MethodPost, "/visualizer/api/create", `{"project":"id:review","title":"","content":"Written through review.","request_id":"review-create"}`},
		{http.MethodPost, "/visualizer/api/areas/memory", `{"id":` + id(confirm) + `,"area":"Work"}`},
		{http.MethodPost, "/visualizer/api/review", `{"id":` + id(reviewed) + `,"expected_revision":` + rev(reviewed) + `,"request_id":"review-keep"}`},
	}
}

// refused reports whether a device bearer was kept out. Signing in without an
// Origin is refused as 403 before the bearer is checked; that is unchanged.
func refused(route ownerRoute, origin string, status int) bool {
	return status == http.StatusUnauthorized || (route.path == "/visualizer/api/session" && origin == "" && status == http.StatusForbidden)
}

func TestUngrantedDeviceIsRefusedOnEveryOwnerRoute(t *testing.T) {
	server, store := testServer(t, true)
	pairDevice(t, store, "pub", reviewToken)
	other := pairDevice(t, store, "other", "synthetic-other-device-token-0123456789")
	routes := append(reviewRequests(t, store), excludedRequests(other.ID)...)
	for _, origin := range []string{"", server.URL} {
		for _, route := range routes {
			if status, data := deviceCall(t, server, reviewToken, route.method, route.path, route.body, origin); !refused(route, origin, status) {
				t.Errorf("ungranted %s %s (Origin %q): %d, want 401: %s", route.method, route.path, origin, status, data)
			}
		}
	}
	if status, view := connectionReview(t, server, reviewToken); status != 200 || view["review"] != false || view["role"] != "device" {
		t.Fatalf("connection for an ungranted device: %d %v", status, view)
	}
}

func TestReviewGrantOpensOnlyTheReviewRoutes(t *testing.T) {
	server, store := testServer(t, true)
	paired := pairDevice(t, store, "pub", reviewToken)
	other := pairDevice(t, store, "other", "synthetic-other-device-token-0123456789")
	routes := reviewRequests(t, store)
	if len(routes) != len(reviewRoutes) {
		t.Fatalf("test covers %d review routes, server opens %d", len(routes), len(reviewRoutes))
	}
	for _, route := range routes {
		if !reviewRoutes[route.path] {
			t.Fatalf("%s is not a review route", route.path)
		}
	}
	setReview(t, server, paired.ID, true)
	if status, view := connectionReview(t, server, reviewToken); status != 200 || view["review"] != true || view["device"] != "pub" || view["role"] != "device" {
		t.Fatalf("connection after the grant: %d %v", status, view)
	}
	status, data := ownerDevices(t, server, http.MethodGet, "")
	var devices []memory.ClientToken
	granted := false
	if status == 200 && json.Unmarshal(data, &devices) == nil {
		for _, device := range devices {
			granted = granted || (device.ID == paired.ID && device.Review)
		}
	}
	if !granted {
		t.Fatalf("devices list does not show the grant: %d %s", status, data)
	}
	// A foreign Origin is refused on every route, reads and writes, before the
	// handler runs: each write below then succeeds at the same revision.
	for _, route := range routes {
		if status, _ := deviceCall(t, server, reviewToken, route.method, route.path, route.body, "http://attacker.example"); status != http.StatusForbidden {
			t.Errorf("granted %s with a foreign Origin: %d, want 403", route.path, status)
		}
	}
	for _, route := range routes {
		status, data := deviceCall(t, server, reviewToken, route.method, route.path, route.body, "")
		if status != http.StatusOK && status != http.StatusNoContent {
			t.Errorf("granted %s: %d: %s", route.path, status, data)
		}
	}
	for _, origin := range []string{"", server.URL} {
		for _, route := range excludedRequests(other.ID) {
			if status, data := deviceCall(t, server, reviewToken, route.method, route.path, route.body, origin); !refused(route, origin, status) {
				t.Errorf("granted device reached excluded %s %s (Origin %q): %d: %s", route.method, route.path, origin, status, data)
			}
		}
	}
	status, data = ownerDevices(t, server, http.MethodGet, "")
	devices = nil
	if status != 200 || json.Unmarshal(data, &devices) != nil {
		t.Fatalf("devices: %d %s", status, data)
	}
	for _, device := range devices {
		if device.ID == paired.ID && (!device.Review || device.RevokedAt != nil) {
			t.Fatalf("the caller's own grant changed: %+v", device)
		}
		if device.ID == other.ID && (device.Review || device.RevokedAt != nil || device.Label != nil) {
			t.Fatalf("a review client changed another device: %+v", device)
		}
	}
	// A matching Origin is accepted; a mismatched one is refused before any read.
	if status, data := deviceCall(t, server, reviewToken, http.MethodPost, "/visualizer/api/context", `{}`, server.URL); status != http.StatusOK {
		t.Fatalf("granted context with matching Origin: %d %s", status, data)
	}
	// The owner's master token reports no review field.
	if status, view := connectionReview(t, server, testToken); status != 200 || view["role"] != "owner" {
		t.Fatalf("owner connection: %d %v", status, view)
	} else if _, ok := view["review"]; ok {
		t.Fatalf("owner connection reports review: %v", view)
	}
	req, _ := http.NewRequest(http.MethodPost, server.URL+"/visualizer/api/context", strings.NewReader(`{}`))
	req.Host = "attacker.example:8106"
	req.Header.Set("Authorization", "Bearer "+reviewToken)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("granted context from a foreign Host: %v %v", resp, err)
	}
	// MCP access is unchanged: the same five tools.
	session := clientSessionWithToken(t, server, reviewToken)
	tools, err := session.ListTools(context.Background(), nil)
	if err != nil || len(tools.Tools) != 5 {
		t.Fatalf("MCP tools for a review client: %v %v", tools, err)
	}
}

func TestRemovingTheGrantOrRevokingTheDeviceEndsReviewAtOnce(t *testing.T) {
	server, store := testServer(t, true)
	paired := pairDevice(t, store, "pub", reviewToken)
	context := func() int {
		status, _ := deviceCall(t, server, reviewToken, http.MethodPost, "/visualizer/api/context", `{"all_projects":true}`, "")
		return status
	}
	setReview(t, server, paired.ID, true)
	if got := context(); got != 200 {
		t.Fatalf("granted: %d", got)
	}
	setReview(t, server, paired.ID, false)
	if got := context(); got != 401 {
		t.Fatalf("after removing the grant: %d, want 401", got)
	}
	if _, view := connectionReview(t, server, reviewToken); view["review"] != false {
		t.Fatalf("connection still reports review: %v", view)
	}
	setReview(t, server, paired.ID, true)
	if status, data := ownerDevices(t, server, http.MethodDelete, `{"id":`+jsonNumber(paired.ID)+`}`); status != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", status, data)
	}
	if got := context(); got != 401 {
		t.Fatalf("after revoking the device: %d, want 401", got)
	}
	// Granting a revoked device is refused, and pairing again under the same
	// name starts without the grant.
	raw, _ := json.Marshal(map[string]any{"id": paired.ID, "review": true})
	if status, _ := ownerDevices(t, server, http.MethodPatch, string(raw)); status != http.StatusNotFound {
		t.Fatalf("granting a revoked device: %d, want 404", status)
	}
	again := "synthetic-review-client-token-again-0123456789"
	pairDevice(t, store, "pub", again)
	if status, _ := deviceCall(t, server, again, http.MethodPost, "/visualizer/api/context", `{}`, ""); status != 401 {
		t.Fatalf("re-paired device inherited the grant: %d", status)
	}
	if _, view := connectionReview(t, server, again); view["review"] != false {
		t.Fatalf("re-paired connection reports review: %v", view)
	}
}

func TestReviewWritesAreTheOwnersInThatDevice(t *testing.T) {
	_, store := testServer(t, true)
	var logs bytes.Buffer
	handler, err := NewHandler(Backend{Store: store, Visualizer: true, Logger: slog.New(slog.NewJSONHandler(&logs, nil))}, testToken)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	paired := pairDevice(t, store, "pub", reviewToken)
	setReview(t, server, paired.ID, true)
	saved := agentSave(t, store, "review-edit", "Original", "Original text.", "decision", false)
	status, data := deviceCall(t, server, reviewToken, http.MethodPost, "/visualizer/api/update",
		`{"id":`+jsonNumber(saved.ID)+`,"expected_revision":1,"title":"Edited","content":"Edited in pub.","purpose":"decision","request_id":"pub-edit-1"}`, "")
	if status != 200 {
		t.Fatalf("edit: %d %s", status, data)
	}
	current, err := store.RecordByID(context.Background(), saved.ID, nil)
	want := memory.Provenance{Harness: "owner-review", Device: "pub", Source: "Owner action in pub"}
	if err != nil || current == nil || current.Provenance != want || !current.Confirmed {
		t.Fatalf("edited memory provenance: %+v %v", current, err)
	}
	status, data = deviceCall(t, server, reviewToken, http.MethodPost, "/visualizer/api/create", `{"project":null,"title":"","content":"Created in pub.","request_id":"pub-create-1"}`, "")
	var receipt memory.Receipt
	if status != 200 || json.Unmarshal(data, &receipt) != nil {
		t.Fatalf("create: %d %s", status, data)
	}
	if created, _ := store.RecordByID(context.Background(), receipt.ID, nil); created == nil || created.Provenance != want {
		t.Fatalf("created memory provenance: %+v", created)
	}
	found := false
	for _, entry := range auditEntries(t, &logs) {
		if entry["msg"] == "owner_write" && entry["action"] == "edit" {
			found = entry["device"] == "pub"
		}
	}
	if strings.Contains(logs.String(), reviewToken) {
		t.Fatal("audit log contains the token")
	}
	if !found {
		t.Fatalf("audit log does not name the device: %s", logs.String())
	}
}

func TestReviewClientSeesAndActsOnDeviceAndPlatformProjectMemories(t *testing.T) {
	server, store := testServer(t, true)
	paired := pairDevice(t, store, "pub", reviewToken)
	setReview(t, server, paired.ID, true)
	project, device, platform := "id:scoped-review", "mac-mini", "windows"
	write := func(request, content string, scope memory.Scope) memory.Receipt {
		receipt, err := store.Write(context.Background(), memory.WriteInput{
			Scope: scope, Content: content, Purpose: "lesson", Confirmed: false, RequestID: request,
			Provenance: memory.Provenance{Harness: "codex-desktop", Device: "mac-mini", Source: "scoped review regression"},
		}, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		return receipt
	}
	onDevice := write("scoped-device", "Only on the mac mini.", memory.Scope{Project: &project, Device: &device})
	onPlatform := write("scoped-platform", "Only on Windows.", memory.Scope{Project: &project, Platform: &platform})
	status, data := deviceCall(t, server, reviewToken, http.MethodPost, "/visualizer/api/context", `{"project":"id:scoped-review","view":"review"}`, "")
	var page struct {
		memory.Page
		Total int `json:"total"`
	}
	if status != 200 || json.Unmarshal(data, &page) != nil {
		t.Fatalf("list: %d %s", status, data)
	}
	scopes := map[int64]memory.Scope{}
	for _, record := range page.Records {
		scopes[record.ID] = record.Scope
	}
	if got := scopes[onDevice.ID]; got.Device == nil || *got.Device != device || got.Platform != nil || got.Project == nil || *got.Project != project {
		t.Fatalf("device-scoped memory missing or scope inexact: %+v (records %d)", got, len(page.Records))
	}
	if got := scopes[onPlatform.ID]; got.Platform == nil || *got.Platform != platform || got.Device != nil {
		t.Fatalf("platform-scoped memory missing or scope inexact: %+v", got)
	}
	if status, data := deviceCall(t, server, reviewToken, http.MethodPost, "/visualizer/api/update",
		`{"action":"confirm","id":`+jsonNumber(onDevice.ID)+`,"expected_revision":`+jsonNumber(onDevice.Revision)+`,"request_id":"keep-device"}`, ""); status != 200 {
		t.Fatalf("keep device memory: %d %s", status, data)
	}
	if status, data := deviceCall(t, server, reviewToken, http.MethodPost, "/visualizer/api/archive",
		`{"id":`+jsonNumber(onPlatform.ID)+`,"expected_revision":`+jsonNumber(onPlatform.Revision)+`,"archived":true,"request_id":"archive-platform"}`, ""); status != 200 {
		t.Fatalf("archive platform memory: %d %s", status, data)
	}
	// A stale revision is a conflict, not an overwrite.
	if status, _ := deviceCall(t, server, reviewToken, http.MethodPost, "/visualizer/api/archive",
		`{"id":`+jsonNumber(onDevice.ID)+`,"expected_revision":`+jsonNumber(onDevice.Revision)+`,"archived":true,"request_id":"archive-stale"}`, ""); status != http.StatusConflict {
		t.Fatalf("stale archive: %d, want 409", status)
	}
	kept, _ := store.RecordByID(context.Background(), onDevice.ID, nil)
	archived, _ := store.RecordByID(context.Background(), onPlatform.ID, nil)
	if kept == nil || !kept.Confirmed || kept.Archived || *kept.Scope.Device != device {
		t.Fatalf("kept device memory: %+v", kept)
	}
	if archived == nil || !archived.Archived || *archived.Scope.Platform != platform {
		t.Fatalf("archived platform memory: %+v", archived)
	}
}

// A kept decision that came due shows in a review client's review list, and
// Keep there marks it reviewed as the owner, naming the device in the audit log.
func TestReviewClientKeepsADecisionThatCameDue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "review-due.db")
	if err := memory.CreateEmpty(path); err != nil {
		t.Fatal(err)
	}
	store, err := memory.OpenWritableExisting(path, "test-model", 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	var logs bytes.Buffer
	handler, err := NewHandler(Backend{Store: store, Visualizer: true, Logger: slog.New(slog.NewJSONHandler(&logs, nil))}, testToken)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	paired := pairDevice(t, store, "pub", reviewToken)
	setReview(t, server, paired.ID, true)
	due := agentSave(t, store, "due-for-pub", "Old decision", "Backups run nightly.", "decision", true)
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE chunks SET updated_at=? WHERE id=?", time.Now().UTC().AddDate(-1, 0, 0).Format(time.RFC3339Nano), due.ID); err != nil {
		t.Fatal(err)
	}
	db.Close()
	list := func() (bool, int) {
		status, data := deviceCall(t, server, reviewToken, http.MethodPost, "/visualizer/api/context", `{"all_projects":true,"view":"review"}`, "")
		var page struct {
			memory.Page
			Review int `json:"review_count"`
		}
		if status != 200 || json.Unmarshal(data, &page) != nil {
			t.Fatalf("review list: %d %s", status, data)
		}
		for _, record := range page.Records {
			if record.ID == due.ID {
				return record.ReviewDue, page.Review
			}
		}
		return false, page.Review
	}
	if listedDue, count := list(); !listedDue || count != 1 {
		t.Fatalf("a due decision is not on the review client's list as due: %v %d", listedDue, count)
	}
	body := `{"id":` + jsonNumber(due.ID) + `,"expected_revision":` + jsonNumber(due.Revision) + `,"request_id":"pub-review-1"}`
	if status, data := deviceCall(t, server, reviewToken, http.MethodPost, "/visualizer/api/review", body, ""); status != 200 {
		t.Fatalf("keep a due decision: %d %s", status, data)
	}
	if listedDue, count := list(); listedDue || count != 0 {
		t.Fatalf("a kept decision is still due: %v %d", listedDue, count)
	}
	kept, _ := store.RecordByID(context.Background(), due.ID, nil)
	if kept == nil || kept.Revision != due.Revision || kept.Provenance.Harness != "codex-desktop" {
		t.Fatalf("Keep on review must add no revision and keep the author: %+v", kept)
	}
	named := false
	for _, entry := range auditEntries(t, &logs) {
		named = named || (entry["msg"] == "owner_write" && entry["action"] == "review" && entry["device"] == "pub")
	}
	if !named {
		t.Fatalf("audit log does not name the device for review: %s", logs.String())
	}
	setReview(t, server, paired.ID, false)
	if status, _ := deviceCall(t, server, reviewToken, http.MethodPost, "/visualizer/api/review", body, ""); status != http.StatusUnauthorized {
		t.Fatalf("review after the grant was removed: %d, want 401", status)
	}
}

// A request carrying both a valid owner session cookie and a granted bearer is
// judged as the owner's browser, so it still needs the exact Origin.
func TestOwnerCookieWithAGrantedBearerStillNeedsTheExactOrigin(t *testing.T) {
	server, store := testServer(t, true)
	paired := pairDevice(t, store, "pub", reviewToken)
	setReview(t, server, paired.ID, true)
	saved := agentSave(t, store, "cookie-and-bearer", "Cookie and bearer", "Both credentials at once.", "decision", false)
	req, _ := http.NewRequest(http.MethodPost, server.URL+"/visualizer/api/session", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Origin", server.URL)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("owner sign-in: %v %v", resp, err)
	}
	resp.Body.Close()
	var cookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == visualizerCookieName {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("no owner session cookie")
	}
	both := func(path, body, origin string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, server.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+reviewToken)
		req.AddCookie(cookie)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(data)
	}
	update := `{"action":"confirm","id":` + jsonNumber(saved.ID) + `,"expected_revision":1,"request_id":"cookie-and-bearer-keep"}`
	for _, route := range []struct{ path, body string }{{"/visualizer/api/context", `{}`}, {"/visualizer/api/update", update}} {
		for _, origin := range []string{"", "http://attacker.example"} {
			if got, _ := both(route.path, route.body, origin); got != http.StatusForbidden {
				t.Errorf("%s with cookie and granted bearer, Origin %q: %d, want 403", route.path, origin, got)
			}
		}
	}
	if current, _ := store.RecordByID(context.Background(), saved.ID, nil); current == nil || current.Confirmed {
		t.Fatalf("a refused request changed the memory: %+v", current)
	}
	if got, body := both("/visualizer/api/update", update, server.URL); got != http.StatusOK {
		t.Fatalf("update with cookie, granted bearer and exact Origin: %d %s", got, body)
	}
}

// With two private proxy hosts, a review client on one host cannot present
// the other host's Origin.
func TestReviewClientOriginMustMatchItsProxyHost(t *testing.T) {
	_, store := testServer(t, true)
	handler, err := NewHandler(Backend{Store: store, Visualizer: true, AllowedProxyHosts: []string{"a.example:443", "b.example:443"}}, testToken)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	paired := pairDevice(t, store, "pub", reviewToken)
	if ok, err := store.SetClientTokenReview(context.Background(), paired.ID, true); err != nil || !ok {
		t.Fatalf("grant: %v %v", ok, err)
	}
	for _, tc := range []struct {
		host, origin string
		want         int
	}{
		{"b.example:443", "https://a.example", http.StatusForbidden},
		{"a.example:443", "https://b.example", http.StatusForbidden},
		{"b.example:443", "http://b.example", http.StatusForbidden},
		{"b.example:443", "https://b.example", http.StatusOK},
		{"b.example:443", "", http.StatusOK},
	} {
		for _, path := range []string{"/visualizer/api/context", "/visualizer/api/startup"} {
			body := `{}`
			if path == "/visualizer/api/startup" {
				body = `{"scope":{},"budget":3000}`
			}
			resp := proxyRequest(t, server, http.MethodPost, path, tc.host, tc.origin, reviewToken, "", body)
			if resp.StatusCode != tc.want {
				t.Errorf("%s on Host %s with Origin %q: %d, want %d", path, tc.host, tc.origin, resp.StatusCode, tc.want)
			}
		}
	}
}

// An agent cannot make a save or archive look like the owner's: the harness
// names the memory view counts as the owner are set only by the server.
func TestAgentsCannotClaimTheOwnersHarness(t *testing.T) {
	server, store := testServer(t, true)
	pairDevice(t, store, "laptop", "synthetic-agent-device-token-0123456789")
	session := clientSessionWithToken(t, server, "synthetic-agent-device-token-0123456789")
	saved := agentSave(t, store, "claim-owner", "Agent memory", "An agent's memory.", "decision", false)
	project := "id:review"
	for _, harness := range []string{"memory-view", "owner-review", " Owner-Review "} {
		provenance := map[string]any{"harness": harness, "device": "laptop", "source": "pretending"}
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "store", Arguments: map[string]any{
			"scope": map[string]any{"project": project}, "content": "Pretend the owner kept this.", "purpose": "decision",
			"confirmed": true, "provenance": provenance, "request_id": "claim-" + harness,
		}})
		if err != nil || !result.IsError || !strings.Contains(toolText(result), "harness") {
			t.Fatalf("store with harness %q: %+v %v", harness, result, err)
		}
		result, err = session.CallTool(context.Background(), &mcp.CallToolParams{Name: "archive", Arguments: map[string]any{
			"scope": map[string]any{"project": project}, "id": saved.ID, "expected_revision": saved.Revision,
			"archived": true, "request_id": "claim-archive-" + harness, "provenance": provenance,
		}})
		if err != nil || !result.IsError || !strings.Contains(toolText(result), "harness") {
			t.Fatalf("archive with harness %q: %+v %v", harness, result, err)
		}
	}
	if current, _ := store.RecordByID(context.Background(), saved.ID, nil); current == nil || current.Archived || current.Revision != saved.Revision {
		t.Fatalf("a refused archive changed the memory: %+v", current)
	}
	page, err := store.Search(context.Background(), memory.Scope{Project: &project}, "Pretend the owner kept this", nil, "", 10, 16384)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range page.Records {
		if strings.Contains(record.Content, "Pretend the owner") {
			t.Fatalf("a refused store was saved: %+v", record)
		}
	}
	// An ordinary harness still saves.
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "store", Arguments: map[string]any{
		"scope": map[string]any{"project": project}, "content": "An honest save.", "purpose": "decision", "confirmed": false,
		"provenance": map[string]any{"harness": "codex-desktop", "device": "laptop", "source": "honest"}, "request_id": "honest-1",
	}})
	if err != nil || result.IsError {
		t.Fatalf("ordinary store: %+v %v", result, err)
	}
}

func toolText(result *mcp.CallToolResult) string {
	text := ""
	for _, content := range result.Content {
		if c, ok := content.(*mcp.TextContent); ok {
			text += c.Text
		}
	}
	return text
}
