package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/MylesMCook/grasshopper/internal/memory"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Agents set provenance.outside_content on store and archive after reading
// content they do not control. Every read tool returns it, and a client one
// release behind, which sends no field, keeps working.
func TestMCPOutsideContentFlag(t *testing.T) {
	server, _ := testServer(t)
	session := clientSession(t, server, "2026-07-28")
	project := "id:outside"
	scope := map[string]any{"project": project}
	flagged := map[string]any{"harness": "pi", "device": "synthetic-mac", "source": "after a web search", "outside_content": true}
	old := map[string]any{"harness": "codex", "device": "synthetic-mac", "source": "older client"}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name != "store" && tool.Name != "archive" {
			continue
		}
		raw, _ := json.Marshal(tool.InputSchema)
		if !strings.Contains(string(raw), `"outside_content"`) {
			t.Fatalf("%s must accept provenance.outside_content: %s", tool.Name, raw)
		}
	}

	stored := decodeResult[storeOutput](t, call(t, session, "store", map[string]any{"scope": scope, "content": "Run the blue deploy script.",
		"purpose": "lesson", "confirmed": false, "provenance": flagged, "request_id": "outside-store"}))
	plain := decodeResult[storeOutput](t, call(t, session, "store", map[string]any{"scope": scope, "content": "Deploys run on Fridays.",
		"purpose": "decision", "confirmed": true, "provenance": old, "request_id": "older-client-store"}))

	record := decodeResult[memory.Record](t, call(t, session, "get", map[string]any{"scope": scope, "id": stored.ID}))
	if !record.Provenance.OutsideContent {
		t.Fatalf("get must return the flag: %+v", record.Provenance)
	}
	page := decodeResult[searchOutput](t, call(t, session, "search", map[string]any{"scope": scope, "query": "blue script"}))
	if len(page.Results.Records) != 1 || !page.Results.Records[0].Provenance.OutsideContent {
		t.Fatalf("search must return the flag: %+v", page)
	}
	suggestions := decodeResult[searchOutput](t, call(t, session, "search", map[string]any{"scope": scope, "query": "-", "suggestions": true}))
	if len(suggestions.Results.Records) != 1 || !suggestions.Results.Records[0].Provenance.OutsideContent {
		t.Fatalf("suggestions must return the flag: %+v", suggestions)
	}
	archived := decodeResult[memory.Receipt](t, call(t, session, "archive", map[string]any{"scope": scope, "id": plain.ID, "expected_revision": 1,
		"archived": true, "request_id": "outside-archive", "provenance": flagged}))
	call(t, session, "archive", map[string]any{"scope": scope, "id": plain.ID, "expected_revision": archived.Revision,
		"archived": false, "request_id": "outside-restore", "provenance": flagged})
	startup := decodeResult[memory.Page](t, call(t, session, "context", map[string]any{"scope": scope}))
	found := false
	for _, record := range startup.Records {
		found = found || (record.ID == plain.ID && record.Provenance.OutsideContent)
	}
	if !found {
		t.Fatalf("context must return the flag stored by archive: %+v", startup.Records)
	}

	// The older client's save reads as false, and its retry still replays.
	if first := decodeResult[memory.Record](t, call(t, session, "get", map[string]any{"scope": scope, "id": plain.ID, "revision": 1})); first.Provenance.OutsideContent {
		t.Fatal("a save without the flag must read as false")
	}
	replay := decodeResult[storeOutput](t, call(t, session, "store", map[string]any{"scope": scope, "content": "Deploys run on Fridays.",
		"purpose": "decision", "confirmed": true, "provenance": old, "request_id": "older-client-store"}))
	if replay.ID != plain.ID || replay.Revision != 1 {
		t.Fatalf("an older client's retry must replay: %+v", replay)
	}
	// Changing only the flag under the same request ID is a different payload.
	conflict, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "store", Arguments: map[string]any{"scope": scope, "content": "Run the blue deploy script.",
		"purpose": "lesson", "confirmed": false, "provenance": old, "request_id": "outside-store"}})
	if err != nil {
		t.Fatal(err)
	}
	if !conflict.IsError {
		t.Fatalf("the flag must be part of the request fingerprint: %+v", conflict)
	}
}
