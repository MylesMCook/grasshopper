package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

const unavailable = "Grasshopper unavailable; persistence not acknowledged. Do not automatically retry writes."

// busy is what an agent sees when the server is still busy with this
// connection's other requests after one wait and resend. A write sent again
// later with the same request ID is applied at most once.
const busy = "Grasshopper busy, retry shortly; persistence not acknowledged. Retry a write with the same request_id and payload."

// ErrAuthenticationRejected reports a 401 or 403 from the backend.
// Callers can use errors.Is to distinguish rejection from transport failure.
var ErrAuthenticationRejected = errors.New("backend authentication rejected")
var ErrNetworkRestricted = errors.New("client sandbox blocked network access")

// ErrBackendBusy reports that the server answered 429 twice: every agent on
// this machine shares one connection, and the server limits how many of its
// requests run at once.
var ErrBackendBusy = errors.New("backend busy")

// maxRetryAfter bounds how long a request waits on the server's Retry-After.
const maxRetryAfter = 5 * time.Second

// Remote holds a negotiated MCP protocol and session ID for one backend.
// Its requests must be sequential because they update that state.
type Remote struct {
	endpoint string
	token    string
	client   *http.Client
	protocol string
	session  string
}

// NewRemote validates a backend address and credential without contacting it.
func NewRemote(config Config) (*Remote, error) {
	endpoint, err := config.endpoint()
	if err != nil {
		return nil, err
	}
	token, err := config.credential()
	if err != nil {
		return nil, err
	}
	return &Remote{
		endpoint: endpoint.String(), token: token, protocol: "2025-03-26",
		// An attempt may wait up to six seconds for a turn on a busy server
		// before it is served or refused; callers bound the whole call.
		client: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

func rpcID(body []byte) (json.RawMessage, string, string, string, error) {
	var request struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Name string `json:"name"`
			Meta struct {
				Version string `json:"io.modelcontextprotocol/protocolVersion"`
			} `json:"_meta"`
		} `json:"params"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return nil, "", "", "", err
	}
	return request.ID, request.Method, request.Params.Name, request.Params.Meta.Version, nil
}

// Request sends one JSON-RPC message. Its boolean reports a response body:
// HTTP 202 notifications return false, and callers must inspect MCP errors
// in a returned body.
func (r *Remote) Request(ctx context.Context, body []byte) ([]byte, bool, error) {
	if len(body) > 131072 {
		return nil, false, errors.New("MCP input exceeds limit")
	}
	id, method, name, version, err := rpcID(body)
	if err != nil {
		return nil, false, err
	}
	if version == "" {
		version = r.protocol
	}
	// A 429 means the server is busy with this connection's other requests.
	// Wait its Retry-After and send the same message once more; request IDs
	// make a resent write safe.
	var response *http.Response
	for attempt := 1; ; attempt++ {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, r.endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, false, err
		}
		request.Header.Set("Authorization", "Bearer "+r.token)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set("MCP-Protocol-Version", version)
		if method != "" {
			request.Header.Set("Mcp-Method", method)
		}
		if name != "" {
			request.Header.Set("Mcp-Name", name)
		}
		if r.session != "" {
			request.Header.Set("Mcp-Session-Id", r.session)
		}
		response, err = r.client.Do(request)
		if err != nil {
			if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
				return nil, false, ErrNetworkRestricted
			}
			return nil, false, errors.New("backend unavailable")
		}
		if response.StatusCode != http.StatusTooManyRequests {
			break
		}
		wait := retryAfter(response.Header.Get("Retry-After"))
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		response.Body.Close()
		if deadline, ok := ctx.Deadline(); attempt > 1 || (ok && time.Until(deadline) < wait) {
			return nil, false, ErrBackendBusy
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, false, ErrBackendBusy
		}
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusAccepted {
		return nil, false, nil
	}
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return nil, false, ErrAuthenticationRejected
	}
	if response.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("backend rejected request (%d)", response.StatusCode)
	}
	if session := response.Header.Get("Mcp-Session-Id"); session != "" {
		r.session = session
	}
	var reply []byte
	if strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		reply, err = matchingSSE(response.Body, id)
	} else {
		reply, err = io.ReadAll(io.LimitReader(response.Body, 262145))
		if err == nil && len(reply) > 262144 {
			err = errors.New("backend response exceeds limit")
		}
	}
	if err != nil {
		return nil, false, err
	}
	var envelope struct {
		ID     json.RawMessage `json:"id"`
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"result"`
	}
	if err := json.Unmarshal(reply, &envelope); err != nil {
		return nil, false, err
	}
	if id != nil && !bytes.Equal(bytes.TrimSpace(envelope.ID), bytes.TrimSpace(id)) {
		return nil, false, errors.New("unexpected response ID")
	}
	if method == "initialize" && envelope.Result.ProtocolVersion != "" {
		r.protocol = envelope.Result.ProtocolVersion
	}
	return reply, true, nil
}

// retryAfter reads a 429's Retry-After in whole seconds, from one second up
// to maxRetryAfter. A missing or unreadable value waits one second.
func retryAfter(header string) time.Duration {
	seconds, err := strconv.Atoi(strings.TrimSpace(header))
	if err != nil || seconds < 1 {
		return time.Second
	}
	return min(time.Duration(seconds)*time.Second, maxRetryAfter)
}

func matchingSSE(stream io.Reader, id json.RawMessage) ([]byte, error) {
	scanner := bufio.NewScanner(io.LimitReader(stream, 262145))
	scanner.Buffer(make([]byte, 4096), 262145)
	var data strings.Builder
	check := func() ([]byte, bool) {
		payload := strings.TrimSpace(data.String())
		data.Reset()
		if payload == "" {
			return nil, false
		}
		var reply struct {
			ID json.RawMessage `json:"id"`
		}
		if json.Unmarshal([]byte(payload), &reply) != nil {
			return nil, false
		}
		return []byte(payload), id == nil || bytes.Equal(bytes.TrimSpace(reply.ID), bytes.TrimSpace(id))
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if payload, found := check(); found {
				return payload, nil
			}
		} else if value, ok := strings.CutPrefix(line, "data:"); ok {
			data.WriteString(strings.TrimSpace(value))
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if payload, found := check(); found {
		return payload, nil
	}
	return nil, errors.New("backend did not acknowledge request")
}

// Context performs MCP initialization and calls the context tool. It returns
// structured content only after checking transport and MCP errors.
func (r *Remote) Context(ctx context.Context, scope Scope, budget int) (json.RawMessage, error) {
	initialize, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "grasshopper-hook", "version": "1.0"}}})
	answer, acknowledged, err := r.Request(ctx, initialize)
	if err != nil {
		return nil, fmt.Errorf("initialization not acknowledged: %w", err)
	}
	if !acknowledged {
		return nil, errors.New("initialization not acknowledged")
	}
	var initReply struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(answer, &initReply) != nil || initReply.Error != nil {
		return nil, errors.New("initialization rejected")
	}
	_, _, err = r.Request(ctx, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if err != nil {
		return nil, err
	}
	call, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "context", "arguments": map[string]any{"scope": scope, "budget": budget}}})
	answer, acknowledged, err = r.Request(ctx, call)
	if err != nil {
		return nil, fmt.Errorf("context not acknowledged: %w", err)
	}
	if !acknowledged {
		return nil, errors.New("context not acknowledged")
	}
	var reply struct {
		Error  json.RawMessage `json:"error"`
		Result struct {
			IsError           bool            `json:"isError"`
			StructuredContent json.RawMessage `json:"structuredContent"`
		} `json:"result"`
	}
	if json.Unmarshal(answer, &reply) != nil || reply.Error != nil || reply.Result.IsError || len(reply.Result.StructuredContent) == 0 {
		return nil, errors.New("context rejected")
	}
	return reply.Result.StructuredContent, nil
}

// ConnectionIdentity is the host's authenticated role and registered device.
// An owner credential has no registered device identity.
type ConnectionIdentity struct {
	Role    string `json:"role"`
	Device  string `json:"device"`
	Version string `json:"version"`
}

// ErrIdentityUnsupported indicates an older host; callers may verify MCP access
// but must not infer device registration from that verification.
var ErrIdentityUnsupported = errors.New("host does not report connection identity")

// Identity checks this credential without fetching memories or changing state.
func (r *Remote) Identity(ctx context.Context) (ConnectionIdentity, error) {
	var identity ConnectionIdentity
	endpoint := strings.TrimSuffix(r.endpoint, "/mcp") + "/connection"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return identity, err
	}
	request.Header.Set("Authorization", "Bearer "+r.token)
	response, err := r.client.Do(request)
	if err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			return identity, ErrNetworkRestricted
		}
		return identity, errors.New("backend unavailable")
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case 404:
		return identity, ErrIdentityUnsupported
	case 401, 403:
		return identity, ErrAuthenticationRejected
	case 200:
	default:
		return identity, errors.New("connection identity unavailable")
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 2049))
	if err != nil || len(body) > 2048 {
		return identity, errors.New("invalid connection identity")
	}
	if json.Unmarshal(body, &identity) != nil || identity.Version == "" ||
		(identity.Role != "owner" && identity.Role != "device") ||
		(identity.Role == "owner" && identity.Device != "") ||
		(identity.Role == "device" && (strings.TrimSpace(identity.Device) == "" || len(identity.Device) > 64 || strings.IndexFunc(identity.Device, unicode.IsControl) >= 0)) {
		return ConnectionIdentity{}, errors.New("invalid connection identity")
	}
	return identity, nil
}
