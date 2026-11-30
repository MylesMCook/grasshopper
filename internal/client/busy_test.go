package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// busyServer answers the first refusals tools/call requests with 429 and
// Retry-After, then passes them to the real service. It records every
// tools/call body it receives.
func busyServer(t *testing.T, refusals int, retryAfter string) (string, func() []string) {
	t.Helper()
	real, config, _ := testClientServer(t)
	var mu sync.Mutex
	var bodies []string
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"tools/call"`) {
			mu.Lock()
			bodies = append(bodies, string(body))
			refuse := len(bodies) <= refusals
			mu.Unlock()
			if refuse {
				w.Header().Set("Retry-After", retryAfter)
				http.Error(w, "busy", http.StatusTooManyRequests)
				return
			}
		}
		request, _ := http.NewRequestWithContext(r.Context(), r.Method, real.URL+r.URL.Path, bytes.NewReader(body))
		request.Header = r.Header.Clone()
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer response.Body.Close()
		for key, values := range response.Header {
			w.Header()[key] = values
		}
		w.WriteHeader(response.StatusCode)
		_, _ = io.Copy(w, response.Body)
	}))
	t.Cleanup(front.Close)
	var settings Config
	data, err := os.ReadFile(config)
	if err != nil || json.Unmarshal(data, &settings) != nil {
		t.Fatalf("read config: %v", err)
	}
	settings.URL = front.URL + "/mcp"
	data, _ = json.Marshal(settings)
	busyConfig := filepath.Join(filepath.Dir(config), "busy-client.json")
	if err := os.WriteFile(busyConfig, data, 0600); err != nil {
		t.Fatal(err)
	}
	return busyConfig, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), bodies...)
	}
}

const busyStore = `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"store","arguments":{"scope":{},"content":"Saved after one busy reply.","purpose":"lesson","confirmed":false,"provenance":{"harness":"codex","device":"synthetic-mac","source":"busy test"},"request_id":"busy-store-1"}}}`

// A 429 from the server is waited out once, for the server's Retry-After,
// and the same request is sent again. A write is safe to resend because its
// request ID makes it idempotent.
func TestBridgeWaitsOutOneBusyReplyAndResends(t *testing.T) {
	config, sent := busyServer(t, 1, "1")
	start := time.Now()
	var output bytes.Buffer
	if err := Bridge(context.Background(), config, strings.NewReader(busyStore+"\n"), &output); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	bodies := sent()
	if len(bodies) != 2 || bodies[0] != bodies[1] {
		t.Fatalf("want the same write sent twice, got %d: %q", len(bodies), bodies)
	}
	if elapsed < time.Second || !strings.Contains(output.String(), `"receipt"`) || strings.Contains(output.String(), `"error"`) {
		t.Fatalf("busy reply was not waited out and resent (%v): %s", elapsed, output.String())
	}
}

// A second 429 is reported as busy, not as an outage, and acknowledges
// nothing.
func TestBridgeReportsBusyAfterASecondRefusal(t *testing.T) {
	config, sent := busyServer(t, 2, "1")
	var output bytes.Buffer
	if err := Bridge(context.Background(), config, strings.NewReader(busyStore+"\n"), &output); err != nil {
		t.Fatal(err)
	}
	text := output.String()
	if len(sent()) != 2 || !strings.Contains(text, "busy, retry shortly") || strings.Contains(text, "unavailable") ||
		!strings.Contains(text, "persistence not acknowledged") || strings.Contains(text, `"receipt"`) {
		t.Fatalf("want two attempts and a busy error, got %d: %s", len(sent()), text)
	}
}

// The wait follows Retry-After up to five seconds. A caller whose deadline
// falls before the wait ends gets busy at once instead of sleeping.
func TestBusyWaitIsBounded(t *testing.T) {
	for header, want := range map[string]time.Duration{"": time.Second, "abc": time.Second, "0": time.Second, "2": 2 * time.Second, "30": 5 * time.Second} {
		if got := retryAfter(header); got != want {
			t.Errorf("Retry-After %q: waited %v, want %v", header, got, want)
		}
	}
	config, sent := busyServer(t, 1, "3")
	loaded, err := LoadConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	remote, err := NewRemote(loaded)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, err = remote.Request(ctx, []byte(busyStore))
	if !errors.Is(err, ErrBackendBusy) || time.Since(start) > 400*time.Millisecond || len(sent()) != 1 {
		t.Fatalf("short deadline: err=%v after %v, %d attempts", err, time.Since(start), len(sent()))
	}
}
