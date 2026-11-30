package service

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// proxyHostsServer serves a visualizer-enabled handler that trusts both an old
// and a new private proxy address, as during a move between addresses.
func proxyHostsServer(t *testing.T, hosts ...string) *httptest.Server {
	t.Helper()
	_, store := testServer(t, true)
	handler, err := NewHandler(Backend{Store: store, Visualizer: true, AllowedProxyHosts: hosts}, testToken)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server
}

func proxyRequest(t *testing.T, server *httptest.Server, method, path, host, origin, bearer, cookie, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if cookie != "" {
		req.Header.Set("Cookie", visualizerCookieName+"="+cookie)
	}
	req.Header.Set("Content-Type", "application/json")
	if path == "/mcp" {
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", "tools/call")
		req.Header.Set("Mcp-Name", "context")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

const proxyHostsMCPBody = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"context","arguments":{"scope":{}},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"proxy-hosts-test","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}}}`

func pairStartBody(device string) string {
	hash := sha256.Sum256([]byte("synthetic-per-device-token-" + device + "-0123456789"))
	return `{"device":"` + device + `","token_hash":"` + hex.EncodeToString(hash[:]) + `"}`
}

func ownerSessionCookie(t *testing.T, server *httptest.Server, host string) string {
	t.Helper()
	resp := proxyRequest(t, server, http.MethodPost, "/visualizer/api/session", host, "https://"+host, testToken, "", "")
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("owner sign-in on %s: %d", host, resp.StatusCode)
	}
	for _, cookie := range resp.Cookies() {
		if cookie.Name == visualizerCookieName {
			if !cookie.Secure {
				t.Fatalf("owner cookie on %s not Secure", host)
			}
			return cookie.Value
		}
	}
	t.Fatalf("owner sign-in on %s set no cookie", host)
	return ""
}

func TestEveryListedProxyHostPassesHostAndOriginChecks(t *testing.T) {
	server := proxyHostsServer(t, "old.example:443", "new.example:8443")
	for _, host := range []string{"old.example:443", "old.example", "new.example:8443"} {
		origin := "https://" + host
		resp := proxyRequest(t, server, http.MethodPost, "/mcp", host, origin, testToken, "", proxyHostsMCPBody)
		data, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), "structuredContent") {
			t.Fatalf("MCP on %s: %d %s", host, resp.StatusCode, data)
		}
		cookie := ownerSessionCookie(t, server, host)
		for _, tc := range []struct{ method, path, body string }{
			{http.MethodPost, "/visualizer/api/context", "{}"},
			{http.MethodGet, "/visualizer/api/pairings", ""},
			{http.MethodPost, "/visualizer/api/startup", `{"scope":{},"budget":3000}`},
		} {
			if resp := proxyRequest(t, server, tc.method, tc.path, host, origin, "", cookie, tc.body); resp.StatusCode != http.StatusOK {
				t.Fatalf("owner API %s on %s: %d", tc.path, host, resp.StatusCode)
			}
		}
		if resp := proxyRequest(t, server, http.MethodPost, "/pair/start", host, origin, "", "", pairStartBody(strings.ReplaceAll(host, ":", "-"))); resp.StatusCode != http.StatusCreated {
			t.Fatalf("pairing on %s: %d", host, resp.StatusCode)
		}
	}
}

func TestUnlistedProxyHostIsRefused(t *testing.T) {
	server := proxyHostsServer(t, "old.example:443", "new.example:443")
	for _, host := range []string{"other.example:443", "other.example", "new.example:8443", "old.example.evil:443"} {
		origin := "https://" + host
		for _, tc := range []struct{ method, path, bearer, body string }{
			{http.MethodPost, "/mcp", testToken, proxyHostsMCPBody},
			{http.MethodPost, "/visualizer/api/session", testToken, ""},
			{http.MethodPost, "/visualizer/api/context", testToken, "{}"},
			{http.MethodPost, "/pair/start", "", pairStartBody("unlisted")},
		} {
			resp := proxyRequest(t, server, tc.method, tc.path, host, origin, tc.bearer, "", tc.body)
			data, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("%s on unlisted %s: %d", tc.path, host, resp.StatusCode)
			}
			if strings.Contains(string(data), host) {
				t.Fatalf("%s error echoed supplied Host", tc.path)
			}
		}
	}
}

func TestOneProxyHostOriginDoesNotAuthorizeTheOther(t *testing.T) {
	server := proxyHostsServer(t, "old.example:443", "new.example:443")
	oldCookie := ownerSessionCookie(t, server, "old.example:443")
	for _, tc := range []struct{ host, origin string }{
		{"old.example:443", "https://new.example"},
		{"new.example:443", "https://old.example"},
		{"old.example", "https://new.example:443"},
	} {
		if resp := proxyRequest(t, server, http.MethodPost, "/visualizer/api/context", tc.host, tc.origin, "", oldCookie, "{}"); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("owner context Host %s Origin %s: %d", tc.host, tc.origin, resp.StatusCode)
		}
		if resp := proxyRequest(t, server, http.MethodPost, "/visualizer/api/startup", tc.host, tc.origin, "", oldCookie, `{"scope":{},"budget":3000}`); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("owner read Host %s Origin %s: %d", tc.host, tc.origin, resp.StatusCode)
		}
		if resp := proxyRequest(t, server, http.MethodGet, "/visualizer/api/pairings", tc.host, tc.origin, "", oldCookie, ""); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("pairing admin Host %s Origin %s: %d", tc.host, tc.origin, resp.StatusCode)
		}
		if resp := proxyRequest(t, server, http.MethodPost, "/visualizer/api/session", tc.host, tc.origin, testToken, "", ""); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("sign-in Host %s Origin %s: %d", tc.host, tc.origin, resp.StatusCode)
		}
		if resp := proxyRequest(t, server, http.MethodPost, "/mcp", tc.host, tc.origin, testToken, "", proxyHostsMCPBody); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("MCP Host %s Origin %s: %d", tc.host, tc.origin, resp.StatusCode)
		}
		if resp := proxyRequest(t, server, http.MethodPost, "/pair/start", tc.host, tc.origin, "", "", pairStartBody("cross")); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("pairing Host %s Origin %s: %d", tc.host, tc.origin, resp.StatusCode)
		}
	}
}

func TestParseProxyHosts(t *testing.T) {
	for _, tc := range []struct {
		list string
		want []string
	}{
		{"", nil},
		{"memory.example:443", []string{"memory.example:443"}},
		{"old.example:443,new.example:443", []string{"old.example:443", "new.example:443"}},
		{" old.example:443 , new.example:8443 ", []string{"old.example:443", "new.example:8443"}},
		{"[::1]:8456,memory.example:443", []string{"[::1]:8456", "memory.example:443"}},
	} {
		got, err := ParseProxyHosts(tc.list)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("ParseProxyHosts(%q) = %q, %v; want %q", tc.list, got, err, tc.want)
		}
	}
	for _, tc := range []struct{ list, want string }{
		{",", "empty"},
		{"old.example:443,", "empty"},
		{",old.example:443", "empty"},
		{"old.example:443,,new.example:443", "empty"},
		{"old.example:443, ", "empty"},
		{"old.example:443,old.example:443", "duplicate"},
		{"old.example:443, old.example:443", "duplicate"},
		{"old.example:443,new.example", "exact hostname and port"},
		{"https://old.example:443", "exact hostname and port"},
		{"old.example:443,new.example:0", "exact hostname and port"},
		{"old.example:443 new.example:443", "exact hostname and port"},
	} {
		if _, err := ParseProxyHosts(tc.list); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("ParseProxyHosts(%q) error %v; want %q", tc.list, err, tc.want)
		}
	}
}

func TestRejectMalformedProxyHostInList(t *testing.T) {
	_, store := testServer(t)
	for _, hosts := range [][]string{{"memory.example:443", ""}, {"memory.example:443", "memory.example:443"}, {"memory.example:443", "bad"}} {
		if _, err := NewHandler(Backend{Store: store, AllowedProxyHosts: hosts}, testToken); err == nil {
			t.Fatalf("accepted invalid proxy hosts %q", hosts)
		}
	}
}
