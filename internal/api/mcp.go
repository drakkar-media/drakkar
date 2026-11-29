package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/drakkar-media/drakkar/internal/version"
)

// mcpPath is where the Model Context Protocol (Streamable HTTP) endpoint is
// served. It lives under /api/ so the normal auth middleware applies.
const mcpPath = "/api/mcp"

// mcpMaxResultBytes caps how much of a REST response is handed back to the
// model in one tool result; larger responses are truncated with a notice.
const mcpMaxResultBytes = 200_000

const mcpInstructions = `Drakkar is a Usenet streaming media manager: it searches indexers for movies and TV episodes, picks releases, and exposes them to Plex/Jellyfin through a virtual filesystem without downloading them in full.

Typical flows:
- "Is X available / what is its status?": search_library, then get_library_item.
- "Add a new movie or show": discover_search to find the TMDB id, then request_media.
- "Why is X not available?": get_library_item, list_releases (rejection reasons) and get_grab_history.
- "Grab something now": search_now (background search) or list_releases + select_release.
- Anything else: list_api_endpoints, then api_request.

Tools act with the permissions of the API token's user; admin-only actions return 403 for non-admin tokens.`

// newMCPHandler returns the MCP endpoint. Every tool is a thin adapter over an
// existing REST route: the call is replayed in-process through dispatch (the
// full Drakkar router, auth middleware included) with the caller's own API
// token, so validation, admin gating and side effects stay identical to the
// web UI and the REST API.
//
// Only API-token auth (Authorization: Bearer / X-Api-Key) is accepted. Session
// cookies are refused so a page in a logged-in browser cannot drive the
// endpoint cross-site.
func newMCPHandler(dispatch http.Handler) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "drakkar",
		Title:   "Drakkar",
		Version: version.Version,
	}, &mcp.ServerOptions{Instructions: mcpInstructions})
	registerMCPTools(server, dispatch)

	streamable := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true},
	)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mcpAuthHeaders(r.Header) == nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="drakkar"`)
			respondError(w, http.StatusUnauthorized, fmt.Errorf("MCP requires an API token (Authorization: Bearer <token>); create one under Users → API tokens"))
			return
		}
		streamable.ServeHTTP(w, r)
	})
}

// mcpAuthHeaders returns the API-token headers to forward to internal REST
// calls, or nil when the request carries no API token.
func mcpAuthHeaders(h http.Header) http.Header {
	out := http.Header{}
	if v := strings.TrimSpace(h.Get("X-Api-Key")); v != "" {
		out.Set("X-Api-Key", v)
	}
	if v := strings.TrimSpace(h.Get("Authorization")); len(v) > 7 && strings.EqualFold(v[:7], "bearer ") {
		out.Set("Authorization", v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// mcpRESTCall is one in-process REST request made on behalf of a tool call.
type mcpRESTCall struct {
	Method string
	Path   string
	Query  url.Values
	Body   any
}

// mcpDispatcher replays tool calls as REST requests against the router.
type mcpDispatcher struct {
	next http.Handler
}

func (d mcpDispatcher) do(ctx context.Context, req *mcp.CallToolRequest, call mcpRESTCall) (*mcp.CallToolResult, error) {
	var headers http.Header
	if req != nil && req.Extra != nil {
		headers = mcpAuthHeaders(req.Extra.Header)
	}
	if headers == nil {
		return mcpErrorResult("missing API token"), nil
	}
	target := call.Path
	if len(call.Query) > 0 {
		target += "?" + call.Query.Encode()
	}
	var body io.Reader = http.NoBody
	if call.Body != nil {
		raw, err := json.Marshal(call.Body)
		if err != nil {
			return mcpErrorResult("encode request body: " + err.Error()), nil
		}
		body = bytes.NewReader(raw)
	}
	// Drop the outer request's chi routing state, or the router would reuse it
	// and route on the /api/mcp path instead of target.
	ctx = context.WithValue(ctx, chi.RouteCtxKey, (*chi.Context)(nil))
	httpReq := httptest.NewRequestWithContext(ctx, call.Method, target, body)
	for k, v := range headers {
		httpReq.Header[k] = v
	}
	httpReq.Header.Set("Accept", "application/json")
	if call.Body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	d.next.ServeHTTP(rec, httpReq)

	if strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
		return mcpErrorResult(fmt.Sprintf("%s %s is not an API route (see list_api_endpoints)", call.Method, call.Path)), nil
	}
	text := mcpCompactJSON(rec.Body.Bytes())
	if len(text) > mcpMaxResultBytes {
		text = text[:mcpMaxResultBytes] + "\n…[truncated: response exceeded " + strconv.Itoa(mcpMaxResultBytes) + " bytes; narrow the query or use paging]"
	}
	if rec.Code >= 400 {
		return mcpErrorResult(fmt.Sprintf("%s %s → HTTP %d: %s", call.Method, call.Path, rec.Code, text)), nil
	}
	if text == "" {
		text = fmt.Sprintf(`{"status":%d}`, rec.Code)
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
}

// mcpCompactJSON re-encodes JSON without indentation (saves model tokens);
// non-JSON bodies are returned unchanged.
func mcpCompactJSON(raw []byte) string {
	raw = bytes.TrimSpace(raw)
	var buf bytes.Buffer
	if json.Valid(raw) && json.Compact(&buf, raw) == nil {
		return buf.String()
	}
	return string(raw)
}

func mcpErrorResult(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}
}

// mcpBlockedPath reports why the generic api_request tool may not call path,
// or "" when it may. Blocked: the MCP endpoint itself (recursion), endless SSE
// streams, credential/user management, and backup transfer/restore (huge
// bodies or irreversible).
func mcpBlockedPath(path string) string {
	switch {
	case !strings.HasPrefix(path, "/api/"):
		return "path must start with /api/"
	case strings.Contains(path, "..") || strings.ContainsAny(path, "?#"):
		return "path must be a plain route without '..', query string or fragment (use the query argument)"
	case path == mcpPath || strings.HasPrefix(path, mcpPath+"/"):
		return "the MCP endpoint cannot call itself"
	case path == "/api/events":
		return "the event stream never ends and cannot be read through a tool"
	case strings.HasPrefix(path, "/api/auth/"), strings.HasPrefix(path, "/api/setup/"), strings.HasPrefix(path, "/api/users"):
		return "credential and user management is not available over MCP; use the web UI"
	case strings.HasPrefix(path, "/api/system/backups/") && path != "/api/system/backups/":
		return "backup download, upload, restore and delete are not available over MCP; use the web UI"
	}
	return ""
}

func boolPtr(b bool) *bool { return &b }

var (
	mcpReadOnly    = &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)}
	mcpReadOnlyExt = &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(true)}
	mcpWrite       = &mcp.ToolAnnotations{DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(true)}
	mcpWriteIdem   = &mcp.ToolAnnotations{DestructiveHint: boolPtr(false), IdempotentHint: true, OpenWorldHint: boolPtr(false)}
	mcpAnyRequest  = &mcp.ToolAnnotations{DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(true)}
)

// Tool inputs. jsonschema tags become the tool's input-schema descriptions.
type (
	mcpNoInput    struct{}
	mcpQueryInput struct {
		Query string `json:"query" jsonschema:"title or part of a title to search for"`
	}
	mcpIDInput struct {
		ID int64 `json:"id" jsonschema:"Drakkar library item id (from search_library or list_library)"`
	}
	mcpListLibraryInput struct {
		Kind     string `json:"kind,omitempty" jsonschema:"movie, tv or all (default all)"`
		State    string `json:"state,omitempty" jsonschema:"all, available, active, failed or missing (default all)"`
		Query    string `json:"query,omitempty" jsonschema:"optional title filter"`
		Sort     string `json:"sort,omitempty" jsonschema:"status (needs attention first, default), added, title or year"`
		Page     int    `json:"page,omitempty" jsonschema:"1-based page number (default 1)"`
		PageSize int    `json:"pageSize,omitempty" jsonschema:"items per page, max 200 (default 50)"`
	}
	mcpRequestMediaInput struct {
		MediaType string `json:"mediaType" jsonschema:"movie or tv"`
		TmdbID    int64  `json:"tmdbId" jsonschema:"TMDB id from discover_search"`
		Seasons   []int  `json:"seasons,omitempty" jsonschema:"TV only: season numbers to request; omit for the default monitoring"`
	}
	mcpReleaseInput struct {
		ReleaseID int64 `json:"releaseId" jsonschema:"release candidate id from list_releases"`
	}
	mcpQueueActionInput struct {
		QueueID int64  `json:"queueId" jsonschema:"queue item id from get_queue"`
		Action  string `json:"action" jsonschema:"retry, pause or resume"`
	}
	mcpCalendarInput struct {
		Month string `json:"month,omitempty" jsonschema:"YYYY-MM (default current month)"`
	}
	mcpEndpointsInput struct {
		Filter string `json:"filter,omitempty" jsonschema:"optional substring to filter paths, tags or summaries"`
	}
	mcpAPIRequestInput struct {
		Method string            `json:"method" jsonschema:"GET, POST, PUT or DELETE"`
		Path   string            `json:"path" jsonschema:"route path starting with /api/, with ids filled in, e.g. /api/library/42/details"`
		Query  map[string]string `json:"query,omitempty" jsonschema:"query string parameters"`
		Body   any               `json:"body,omitempty" jsonschema:"JSON request body for POST/PUT"`
	}
)

func registerMCPTools(s *mcp.Server, next http.Handler) {
	d := mcpDispatcher{next: next}
	simple := func(name, desc string, ann *mcp.ToolAnnotations, call mcpRESTCall) {
		mcp.AddTool(s, &mcp.Tool{Name: name, Description: desc, Annotations: ann},
			func(ctx context.Context, req *mcp.CallToolRequest, _ mcpNoInput) (*mcp.CallToolResult, any, error) {
				res, err := d.do(ctx, req, call)
				return res, nil, err
			})
	}
	get := func(path string) mcpRESTCall { return mcpRESTCall{Method: http.MethodGet, Path: path} }

	simple("get_overview", "Dashboard overview: library counts, recent activity, upcoming items and active downloads.", mcpReadOnly, get("/api/dashboard/home"))
	simple("get_queue", "Current work queue (searching, fetching, preflight, publishing, failed items) with queue item ids.", mcpReadOnly, get("/api/queue"))
	simple("list_requests", "Media requests (from Seerr or added in Drakkar) and their status.", mcpReadOnly, get("/api/requests"))
	simple("get_health_summary", "Health-check summary of published files (healthy, broken, unchecked).", mcpReadOnly, get("/api/health/summary"))
	simple("list_streams", "Active playback streams through the virtual filesystem.", mcpReadOnly, get("/api/streams"))

	mcp.AddTool(s, &mcp.Tool{Name: "search_library", Description: "Search Drakkar's library (movies, shows, episodes) by title. Returns ids, availability and queue state.", Annotations: mcpReadOnly},
		func(ctx context.Context, req *mcp.CallToolRequest, in mcpQueryInput) (*mcp.CallToolResult, any, error) {
			res, err := d.do(ctx, req, mcpRESTCall{Method: http.MethodGet, Path: "/api/library/search", Query: url.Values{"q": {in.Query}}})
			return res, nil, err
		})

	mcp.AddTool(s, &mcp.Tool{Name: "list_library", Description: "Paged, filterable list of library items with aggregate counts.", Annotations: mcpReadOnly},
		func(ctx context.Context, req *mcp.CallToolRequest, in mcpListLibraryInput) (*mcp.CallToolResult, any, error) {
			q := url.Values{}
			setIf := func(k, v string) {
				if v = strings.TrimSpace(v); v != "" {
					q.Set(k, v)
				}
			}
			setIf("kind", in.Kind)
			setIf("state", in.State)
			setIf("q", in.Query)
			setIf("sort", in.Sort)
			page, size := max(in.Page, 1), in.PageSize
			if size <= 0 {
				size = 50
			}
			q.Set("page", strconv.Itoa(page))
			q.Set("pageSize", strconv.Itoa(min(size, 200)))
			res, err := d.do(ctx, req, mcpRESTCall{Method: http.MethodGet, Path: "/api/library", Query: q})
			return res, nil, err
		})

	idTool := func(name, desc, method, pathFmt string, ann *mcp.ToolAnnotations) {
		mcp.AddTool(s, &mcp.Tool{Name: name, Description: desc, Annotations: ann},
			func(ctx context.Context, req *mcp.CallToolRequest, in mcpIDInput) (*mcp.CallToolResult, any, error) {
				if in.ID <= 0 {
					return mcpErrorResult("id must be a positive library item id"), nil, nil
				}
				res, err := d.do(ctx, req, mcpRESTCall{Method: method, Path: fmt.Sprintf(pathFmt, in.ID)})
				return res, nil, err
			})
	}
	idTool("get_library_item", "Full details of one library item: metadata, state, current file, episodes (for shows).", http.MethodGet, "/api/library/%d/details", mcpReadOnly)
	idTool("list_releases", "Release candidates found for a library item, with scores and rejection reasons.", http.MethodGet, "/api/releases/%d", mcpReadOnly)
	idTool("get_grab_history", "History of releases grabbed for a library item and how each attempt ended.", http.MethodGet, "/api/library/%d/grab-history", mcpReadOnly)
	idTool("search_now", "Start a forced indexer search for a library item in the background. Returns immediately; check get_library_item or get_queue afterwards.", http.MethodPost, "/api/library/%d/search", mcpWrite)

	mcp.AddTool(s, &mcp.Tool{Name: "discover_search", Description: "Search TMDB for movies and shows that may not be in the library yet. Returns TMDB ids for request_media.", Annotations: mcpReadOnlyExt},
		func(ctx context.Context, req *mcp.CallToolRequest, in mcpQueryInput) (*mcp.CallToolResult, any, error) {
			res, err := d.do(ctx, req, mcpRESTCall{Method: http.MethodGet, Path: "/api/discover/search", Query: url.Values{"query": {in.Query}}})
			return res, nil, err
		})

	mcp.AddTool(s, &mcp.Tool{Name: "request_media", Description: "Add a movie or show to Drakkar by TMDB id so it gets searched and published.", Annotations: mcpWrite},
		func(ctx context.Context, req *mcp.CallToolRequest, in mcpRequestMediaInput) (*mcp.CallToolResult, any, error) {
			mt := strings.ToLower(strings.TrimSpace(in.MediaType))
			if mt != "movie" && mt != "tv" {
				return mcpErrorResult(`mediaType must be "movie" or "tv"`), nil, nil
			}
			if in.TmdbID <= 0 {
				return mcpErrorResult("tmdbId is required"), nil, nil
			}
			body := map[string]any{"mediaType": mt, "tmdbId": in.TmdbID}
			if mt == "tv" && len(in.Seasons) > 0 {
				body["seasons"] = in.Seasons
			}
			res, err := d.do(ctx, req, mcpRESTCall{Method: http.MethodPost, Path: "/api/discover/request", Body: body})
			return res, nil, err
		})

	mcp.AddTool(s, &mcp.Tool{Name: "select_release", Description: "Grab a specific release candidate (from list_releases) for its library item, replacing the automatic choice.", Annotations: mcpWrite},
		func(ctx context.Context, req *mcp.CallToolRequest, in mcpReleaseInput) (*mcp.CallToolResult, any, error) {
			if in.ReleaseID <= 0 {
				return mcpErrorResult("releaseId is required"), nil, nil
			}
			res, err := d.do(ctx, req, mcpRESTCall{Method: http.MethodPost, Path: fmt.Sprintf("/api/releases/%d/select", in.ReleaseID)})
			return res, nil, err
		})

	mcp.AddTool(s, &mcp.Tool{Name: "queue_item_action", Description: "Retry, pause or resume one queue item.", Annotations: mcpWriteIdem},
		func(ctx context.Context, req *mcp.CallToolRequest, in mcpQueueActionInput) (*mcp.CallToolResult, any, error) {
			action := strings.ToLower(strings.TrimSpace(in.Action))
			if action != "retry" && action != "pause" && action != "resume" {
				return mcpErrorResult(`action must be "retry", "pause" or "resume"`), nil, nil
			}
			if in.QueueID <= 0 {
				return mcpErrorResult("queueId is required"), nil, nil
			}
			res, err := d.do(ctx, req, mcpRESTCall{Method: http.MethodPost, Path: fmt.Sprintf("/api/queue/%d/%s", in.QueueID, action)})
			return res, nil, err
		})

	mcp.AddTool(s, &mcp.Tool{Name: "release_calendar", Description: "Upcoming and recent air/release dates for monitored items in a month.", Annotations: mcpReadOnly},
		func(ctx context.Context, req *mcp.CallToolRequest, in mcpCalendarInput) (*mcp.CallToolResult, any, error) {
			q := url.Values{}
			if m := strings.TrimSpace(in.Month); m != "" {
				q.Set("month", m)
			}
			res, err := d.do(ctx, req, mcpRESTCall{Method: http.MethodGet, Path: "/api/release-calendar", Query: q})
			return res, nil, err
		})

	endpoints := mcpEndpointIndex()
	mcp.AddTool(s, &mcp.Tool{Name: "list_api_endpoints", Description: "List Drakkar REST endpoints (method, path, summary) for use with api_request.", Annotations: mcpReadOnly},
		func(_ context.Context, _ *mcp.CallToolRequest, in mcpEndpointsInput) (*mcp.CallToolResult, any, error) {
			filter := strings.ToLower(strings.TrimSpace(in.Filter))
			var b strings.Builder
			for _, line := range endpoints {
				if filter == "" || strings.Contains(strings.ToLower(line), filter) {
					b.WriteString(line)
					b.WriteByte('\n')
				}
			}
			if b.Len() == 0 {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "no matching endpoints"}}}, nil, nil
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: b.String()}}}, nil, nil
		})

	mcp.AddTool(s, &mcp.Tool{Name: "api_request", Description: "Call any Drakkar REST endpoint (see list_api_endpoints) when no dedicated tool fits. Can change settings or delete data; confirm destructive calls with the user first.", Annotations: mcpAnyRequest},
		func(ctx context.Context, req *mcp.CallToolRequest, in mcpAPIRequestInput) (*mcp.CallToolResult, any, error) {
			method := strings.ToUpper(strings.TrimSpace(in.Method))
			switch method {
			case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete:
			default:
				return mcpErrorResult("method must be GET, POST, PUT or DELETE"), nil, nil
			}
			path := strings.TrimSpace(in.Path)
			if reason := mcpBlockedPath(path); reason != "" {
				return mcpErrorResult(reason), nil, nil
			}
			q := url.Values{}
			for k, v := range in.Query {
				q.Set(k, v)
			}
			call := mcpRESTCall{Method: method, Path: path, Query: q}
			if in.Body != nil && (method == http.MethodPost || method == http.MethodPut) {
				call.Body = in.Body
			}
			res, err := d.do(ctx, req, call)
			return res, nil, err
		})
}

// mcpEndpointIndex flattens the embedded OpenAPI spec into sorted
// "METHOD /path — summary" lines, skipping paths api_request refuses.
func mcpEndpointIndex() []string {
	var spec struct {
		Paths map[string]map[string]struct {
			Summary string   `json:"summary"`
			Tags    []string `json:"tags"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(openapiSpec, &spec); err != nil {
		return nil
	}
	var lines []string
	for path, ops := range spec.Paths {
		if mcpBlockedPath(mcpSamplePath(path)) != "" {
			continue
		}
		for method, op := range ops {
			m := strings.ToUpper(method)
			switch m {
			case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete:
			default:
				continue
			}
			line := m + " " + path
			if op.Summary != "" {
				line += " — " + op.Summary
			}
			if len(op.Tags) > 0 {
				line += " [" + strings.Join(op.Tags, ", ") + "]"
			}
			lines = append(lines, line)
		}
	}
	sort.Slice(lines, func(i, j int) bool {
		pi, pj := strings.SplitN(lines[i], " ", 3), strings.SplitN(lines[j], " ", 3)
		if pi[1] != pj[1] {
			return pi[1] < pj[1]
		}
		return pi[0] < pj[0]
	})
	return lines
}

// mcpSamplePath fills OpenAPI path templates ({id}) with a placeholder so
// they can be checked by mcpBlockedPath.
func mcpSamplePath(path string) string {
	var b strings.Builder
	inParam := false
	for _, c := range path {
		switch {
		case c == '{':
			inParam = true
			b.WriteString("x")
		case c == '}':
			inParam = false
		case !inParam:
			b.WriteRune(c)
		}
	}
	return b.String()
}
