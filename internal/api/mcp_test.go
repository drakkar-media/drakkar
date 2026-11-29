package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/drakkar-media/drakkar/internal/auth"
)

type bearerTransport struct {
	token string
	next  http.RoundTripper
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(r)
}

func newMCPTestServer(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	token := "mcp-test-token"
	repo := &authUserRepoStub{count: 1, apiTokenHash: auth.HashToken(token)}
	router := Router(statusStub{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, NewEventBroker(), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, repo, nil)
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)
	return srv, token
}

func connectMCP(t *testing.T, srv *httptest.Server, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   srv.URL + mcpPath,
		HTTPClient: &http.Client{Transport: bearerTransport{token: token, next: http.DefaultTransport}},
		MaxRetries: -1,
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func toolText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func TestMCPRejectsRequestsWithoutAPIToken(t *testing.T) {
	srv, _ := newMCPTestServer(t)
	for name, header := range map[string]string{"none": "", "wrong": "Bearer nope"} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+mcpPath, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s token: status %d, want 401", name, resp.StatusCode)
		}
	}
}

func TestMCPAuthHeadersIgnoreCookies(t *testing.T) {
	h := http.Header{}
	h.Set("Cookie", auth.CookieName+"=session")
	h.Set("Authorization", "Basic abc")
	if got := mcpAuthHeaders(h); got != nil {
		t.Fatalf("cookie/basic auth must not count as an MCP token, got %v", got)
	}
	h.Set("X-Api-Key", "k")
	if got := mcpAuthHeaders(h); got.Get("X-Api-Key") != "k" || got.Get("Cookie") != "" {
		t.Fatalf("unexpected forwarded headers %v", got)
	}
}

func TestMCPToolsListAndDispatch(t *testing.T) {
	srv, token := newMCPTestServer(t)
	session := connectMCP(t, srv, token)
	ctx := context.Background()

	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	names := map[string]bool{}
	for _, tool := range tools.Tools {
		names[tool.Name] = true
	}
	for _, want := range []string{"search_library", "get_library_item", "discover_search", "request_media", "get_queue", "api_request", "list_api_endpoints"} {
		if !names[want] {
			t.Errorf("tool %q missing", want)
		}
	}

	// A generic call is replayed through the router with the caller's token.
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "api_request", Arguments: map[string]any{"method": "GET", "path": "/api/status"}})
	if err != nil {
		t.Fatalf("call api_request: %v", err)
	}
	if res.IsError || !strings.Contains(toolText(t, res), "drakkar") {
		t.Fatalf("api_request /api/status: isError=%v text=%q", res.IsError, toolText(t, res))
	}

	// Blocked paths never reach the router.
	for _, path := range []string{"/api/auth/tokens", mcpPath, "/api/events", "/api/users", "/api/system/backups/x/restore", "/health", "/api/../health", "/api/does-not-exist"} {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "api_request", Arguments: map[string]any{"method": "GET", "path": path}})
		if err != nil {
			t.Fatalf("call %s: %v", path, err)
		}
		if !res.IsError {
			t.Errorf("api_request %s should be refused, got %q", path, toolText(t, res))
		}
	}

	// Upstream HTTP errors surface as tool errors, not protocol errors.
	res, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "get_library_item", Arguments: map[string]any{"id": 0}})
	if err != nil {
		t.Fatalf("call get_library_item: %v", err)
	}
	if !res.IsError {
		t.Errorf("get_library_item id=0 should be a tool error")
	}

	res, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "list_api_endpoints", Arguments: map[string]any{"filter": "library"}})
	if err != nil || res.IsError || !strings.Contains(toolText(t, res), "/api/library") {
		t.Fatalf("list_api_endpoints: err=%v res=%v", err, res)
	}
	if strings.Contains(toolText(t, res), "/api/auth/") {
		t.Errorf("list_api_endpoints must not list blocked auth routes")
	}
}
