package service

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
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
	"modernc.org/sqlite"
)

// burstHoldPerWrite is how long each new memory holds the server's write
// connection in TestAWriteBurstLeavesOtherDevicesReading: long enough that
// readers queued behind it would wait seconds on any OS.
const burstHoldPerWrite = 40 * time.Millisecond

func init() {
	// A trigger in that test's database calls this on every new memory, so a
	// write holds the one database connection for a known time.
	sqlite.MustRegisterScalarFunction("burst_test_hold", 0, func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
		time.Sleep(burstHoldPerWrite)
		return nil, nil
	})
}

const (
	burstToken = "synthetic-burst-device-token-0123456789"
	otherToken = "synthetic-other-device-token-0123456789"
)

type burstHarness struct {
	t      *testing.T
	server *httptest.Server
	client *http.Client
	store  *memory.Writer
	logs   *bytes.Buffer
	seq    int
	mu     sync.Mutex
}

// newBurstHarness serves a fixture copy, opened as the server opens its
// database (WAL, with the read pool), with two paired devices and a review
// client the owner granted. prepare runs on the database file before the
// server opens it.
func newBurstHarness(t *testing.T, embedder Embedder, inferenceTimeout time.Duration, prepare func(path string)) *burstHarness {
	t.Helper()
	source := filepath.Join("..", "..", "tests", "fixtures", "go-compat", "memory.db")
	path := filepath.Join(t.TempDir(), "burst.db")
	copied, err := memory.OpenWritableCopy(context.Background(), source, path)
	if err != nil {
		t.Fatal(err)
	}
	copied.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// The fixture mixes vector models; give every memory one two-dimension
	// vector, (1, 0), so the copy opens as a served database does.
	if _, err := db.Exec(`UPDATE chunks SET embedding=X'0000803F00000000', embedding_model='fixture-vector' WHERE kind='memory'`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if prepare != nil {
		prepare(path)
	}
	w, err := memory.OpenWritableExisting(path, "fixture-vector", 2)
	if err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	handler, err := NewHandler(Backend{Store: w, Embedder: embedder, Model: "fixture-vector", InferenceTimeout: inferenceTimeout, Visualizer: true, Logger: slog.New(slog.NewJSONHandler(logs, nil))}, testToken)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(func() {
		server.Close()
		w.Close()
	})
	for device, token := range map[string]string{"burst-device": burstToken, "other-device": otherToken} {
		pairDevice(t, w, device, token)
	}
	setReview(t, server, pairDevice(t, w, "review-client", reviewToken).ID, true)
	// Keep every connection alive so a sustained burst does not redial.
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 256}}
	t.Cleanup(client.CloseIdleConnections)
	return &burstHarness{t: t, server: server, client: client, store: w, logs: logs}
}

func (h *burstHarness) post(token, path string, body any) (*http.Response, time.Duration) {
	data, _ := json.Marshal(body)
	request, _ := http.NewRequest(http.MethodPost, h.server.URL+path, bytes.NewReader(data))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Origin", h.server.URL)
	start := time.Now()
	response, err := h.client.Do(request)
	if err != nil {
		h.t.Error(err)
		return nil, time.Since(start)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	response.Body.Close()
	return response, time.Since(start)
}

func burstTool(name string, args map[string]any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}
}

var (
	burstSearch  = burstTool("search", map[string]any{"scope": map[string]any{"project": "id:project-a"}, "query": "bun"})
	burstContext = burstTool("context", map[string]any{"scope": map[string]any{"project": "id:project-a"}})
	ownerSearch  = map[string]any{"scope": map[string]any{"all_projects": true}, "query": "bun"}
)

// store returns a new, never deduplicated memory for the MCP store tool.
func (h *burstHarness) storeCall() map[string]any {
	h.mu.Lock()
	h.seq++
	n := h.seq
	h.mu.Unlock()
	return burstTool("store", map[string]any{"scope": map[string]any{"project": "id:project-a"}, "content": fmt.Sprintf("Burst memory %d.", n), "purpose": "lesson", "confirmed": true,
		"provenance": map[string]any{"harness": "codex", "device": "burst-device", "source": "burst test"}, "request_id": fmt.Sprintf("burst-%d", n)})
}

// hold sends n requests that stay open until the stalled model's inference
// timeout, and returns a wait for them.
func (h *burstHarness) hold(n int, token, path string, body any) func() {
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if response, _ := h.post(token, path, body); response != nil && response.StatusCode != http.StatusOK {
				h.t.Errorf("held request: %s", response.Status)
			}
		}()
	}
	time.Sleep(300 * time.Millisecond)
	return wg.Wait
}

func statusOf(response *http.Response) string {
	if response == nil {
		return "no response"
	}
	return response.Status
}

// Every agent on a machine shares that machine's credential. A quick call
// from one of them, queued behind searches that wait on the model, waits for
// a slot instead of failing: the wait outlasts the model's timeout.
func TestASharedConnectionWaitsOutStalledSearches(t *testing.T) {
	if bearerWait <= 5*time.Second {
		t.Fatalf("bearerWait %v must outlast the default 5 s inference timeout", bearerWait)
	}
	release := make(chan struct{})
	defer close(release)
	const inference = 5 * time.Second // the default
	h := newBurstHarness(t, stalledEmbedder{release}, inference, nil)
	wait := h.hold(bearerInFlight, burstToken, "/mcp", burstSearch)
	response, elapsed := h.post(burstToken, "/mcp", burstContext)
	if response == nil || response.StatusCode != http.StatusOK || elapsed >= bearerWait {
		t.Fatalf("a sibling agent's context call was refused or slow: %s after %v", statusOf(response), elapsed)
	}
	wait()
}

// With one credential's slots all taken, its next request waits and then gets
// 429 with Retry-After, while another device is answered at once. This holds
// for a paired device, the owner bearer and a review client the owner
// granted; owner sign-in is never limited.
func TestExcessRequestWaitsThenGets429WhileOthersAreServed(t *testing.T) {
	previous := bearerWait
	bearerWait = 500 * time.Millisecond
	t.Cleanup(func() { bearerWait = previous })
	release := make(chan struct{})
	defer close(release)
	h := newBurstHarness(t, stalledEmbedder{release}, 1500*time.Millisecond, nil)
	for _, test := range []struct {
		name, token, path string
		body              any
	}{
		{"device MCP", burstToken, "/mcp", burstSearch},
		{"owner API", testToken, "/visualizer/api/search", ownerSearch},
		{"review client owner API", reviewToken, "/visualizer/api/search", ownerSearch},
	} {
		t.Run(test.name, func(t *testing.T) {
			wait := h.hold(bearerInFlight, test.token, test.path, test.body)
			type outcome struct {
				response *http.Response
				elapsed  time.Duration
			}
			excess := make(chan outcome, 1)
			go func() {
				response, elapsed := h.post(test.token, "/mcp", burstSearch)
				excess <- outcome{response, elapsed}
			}()
			time.Sleep(50 * time.Millisecond)
			response, elapsed := h.post(otherToken, "/mcp", burstContext)
			if response == nil || response.StatusCode != http.StatusOK || elapsed > time.Second {
				t.Errorf("another device waited on the burst: %s after %v", statusOf(response), elapsed)
			}
			if test.token == testToken {
				signIn, elapsed := h.post(testToken, "/visualizer/api/session", nil)
				if signIn == nil || signIn.StatusCode != http.StatusNoContent || elapsed > time.Second {
					t.Errorf("owner sign-in was limited: %s after %v", statusOf(signIn), elapsed)
				}
			}
			var refused outcome
			select {
			case refused = <-excess:
				t.Errorf("excess request returned before others were served: %s after %v", statusOf(refused.response), refused.elapsed)
			default:
				refused = <-excess
			}
			if refused.response == nil || refused.response.StatusCode != http.StatusTooManyRequests || refused.response.Header.Get("Retry-After") != "1" ||
				refused.elapsed < bearerWait || refused.elapsed > bearerWait+time.Second {
				t.Errorf("excess request did not wait %v and then get 429 with Retry-After: %s after %v", bearerWait, statusOf(refused.response), refused.elapsed)
			}
			wait()
		})
	}
	if !strings.Contains(h.logs.String(), `"event":"throttled"`) {
		t.Fatalf("throttling was not logged: %s", h.logs.String())
	}
}

// Writes share one connection, and each new memory here holds it for 40 ms.
// Another device's context call reads through the read pool, so a sustained
// burst of writes from one credential does not delay it on any OS.
func TestAWriteBurstLeavesOtherDevicesReading(t *testing.T) {
	h := newBurstHarness(t, constantEmbedder{}, 0, func(path string) {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(`CREATE TRIGGER burst_test_hold AFTER INSERT ON chunks BEGIN SELECT burst_test_hold(); END`); err != nil {
			t.Fatal(err)
		}
	})
	// Both devices are already connected, as agents are in practice.
	for _, token := range []string{burstToken, otherToken} {
		if response, _ := h.post(token, "/mcp", burstContext); response == nil || response.StatusCode != http.StatusOK {
			t.Fatalf("warm-up: %s", statusOf(response))
		}
	}
	stop := make(chan struct{})
	var burst sync.WaitGroup
	for i := 0; i < 64; i++ {
		burst.Add(1)
		go func() {
			defer burst.Done()
			for {
				select {
				case <-stop:
					return
				default:
					h.post(burstToken, "/mcp", h.storeCall())
				}
			}
		}()
	}
	time.Sleep(300 * time.Millisecond)
	var others sync.WaitGroup
	for i := 0; i < 2; i++ {
		others.Add(1)
		go func() {
			defer others.Done()
			for call := 0; call < 3; call++ {
				response, elapsed := h.post(otherToken, "/mcp", burstContext)
				if response == nil || response.StatusCode != http.StatusOK || elapsed > raceSlowdown*time.Second {
					t.Errorf("another device waited on the burst: %s after %v", statusOf(response), elapsed)
				}
			}
		}()
	}
	others.Wait()
	close(stop)
	burst.Wait()
}
