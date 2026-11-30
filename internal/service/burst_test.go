package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MylesMCook/grasshopper/internal/memory"
)

// A fifth request from one credential waits briefly and then gets 429 with
// Retry-After, while another device's request is answered at once. The limit counts
// MCP and owner-API requests from the same bearer together, for a paired
// device, the owner bearer and a review client the owner granted.
func TestOneBearerBurstLeavesOtherAgentsAnswered(t *testing.T) {
	previous := bearerWait
	bearerWait = 500 * time.Millisecond
	t.Cleanup(func() { bearerWait = previous })
	source := filepath.Join("..", "..", "tests", "fixtures", "go-compat", "memory.db")
	w, err := memory.OpenWritableCopy(context.Background(), source, filepath.Join(t.TempDir(), "burst.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	release := make(chan struct{})
	var logs bytes.Buffer
	handler, err := NewHandler(Backend{Store: w, Embedder: stalledEmbedder{release}, Model: "synthetic-model", InferenceTimeout: 1500 * time.Millisecond, Visualizer: true, Logger: slog.New(slog.NewJSONHandler(&logs, nil))}, testToken)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	burst, other := strings.Repeat("b", 40), strings.Repeat("o", 40)
	for device, token := range map[string]string{"burst-device": burst, "other-device": other} {
		if _, err := w.AddClientToken(context.Background(), device, sha256.Sum256([]byte(token))); err != nil {
			t.Fatal(err)
		}
	}
	setReview(t, server, pairDevice(t, w, "review-client", reviewToken).ID, true)
	post := func(token, path string, body any) (*http.Response, time.Duration) {
		data, _ := json.Marshal(body)
		request, _ := http.NewRequest(http.MethodPost, server.URL+path, bytes.NewReader(data))
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set("Origin", server.URL)
		start := time.Now()
		response, err := server.Client().Do(request)
		if err != nil {
			t.Error(err)
			return nil, time.Since(start)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		return response, time.Since(start)
	}
	tool := func(name string, args map[string]any) map[string]any {
		return map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}
	}
	search := tool("search", map[string]any{"scope": map[string]any{"project": "id:project-a"}, "query": "bun"})
	ownerSearch := map[string]any{"scope": map[string]any{"all_projects": true}, "query": "bun"}
	for _, test := range []struct {
		name, token, path string
		body              any
	}{
		{"device MCP", burst, "/mcp", search},
		{"owner API", testToken, "/visualizer/api/search", ownerSearch},
		{"review client owner API", reviewToken, "/visualizer/api/search", ownerSearch},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Each search waits on the stalled model until the inference timeout,
			// holding its request open.
			var wg sync.WaitGroup
			for i := 0; i < bearerInFlight; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if response, _ := post(test.token, test.path, test.body); response != nil && response.StatusCode != http.StatusOK {
						t.Errorf("held request: %d", response.StatusCode)
					}
				}()
			}
			time.Sleep(300 * time.Millisecond)
			// A fifth request from the same bearer waits for a slot. While it
			// waits, another device's request is served at once.
			type outcome struct {
				response *http.Response
				elapsed  time.Duration
			}
			fifth := make(chan outcome, 1)
			go func() {
				response, elapsed := post(test.token, "/mcp", search)
				fifth <- outcome{response, elapsed}
			}()
			time.Sleep(50 * time.Millisecond)
			response, elapsed := post(other, "/mcp", tool("context", map[string]any{"scope": map[string]any{"project": "id:project-a"}}))
			if response == nil || response.StatusCode != http.StatusOK || elapsed > time.Second {
				t.Errorf("another device waited on the burst: %v after %v", statusOf(response), elapsed)
			}
			select {
			case refused := <-fifth:
				t.Errorf("fifth request returned before another device was served: %v after %v", statusOf(refused.response), refused.elapsed)
			default:
			}
			refused := <-fifth
			if refused.response == nil || refused.response.StatusCode != http.StatusTooManyRequests || refused.response.Header.Get("Retry-After") != "1" ||
				refused.elapsed < bearerWait || refused.elapsed > bearerWait+time.Second {
				t.Errorf("excess request from a busy bearer did not wait %v and then get 429 with Retry-After: %v after %v", bearerWait, statusOf(refused.response), refused.elapsed)
			}
			wg.Wait()
		})
	}
	close(release)
	if !strings.Contains(logs.String(), `"event":"throttled"`) {
		t.Fatalf("throttling was not logged: %s", logs.String())
	}
}

func statusOf(response *http.Response) string {
	if response == nil {
		return "no response"
	}
	return response.Status
}
