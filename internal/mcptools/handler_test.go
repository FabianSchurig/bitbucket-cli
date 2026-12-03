package mcptools_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/mcptools"
)

const (
	testVersion               = "v0.0.1"
	serverConnectErrFmt       = "server connect: %v"
	testClientName            = "test-client"
	clientConnectErrFmt       = "client connect: %v"
	listingToolsErrFmt        = "listing tools: %v"
	expectedSingleToolErrFmt  = "expected 1 tool, got %d"
	unexpectedErrorMsgErrFmt  = "unexpected error message: %s"
	headerContentType         = "Content-Type"
	contentTypeJSON           = "application/json"
	unexpectedErrorErrFmt     = "unexpected error: %s"
	invalidJSONResponseErrFmt = "invalid JSON response: %v"
	newItemTitle              = "New Item"
)

// ─── Test helpers ─────────────────────────────────────────────────────────────

// setupEnv sets Format to json for test output.
func setupEnv(t *testing.T) {
	t.Helper()
	prev := mcptools.Format
	mcptools.Format = "json"
	t.Cleanup(func() { mcptools.Format = prev })
}

// testToolGroup returns a minimal ToolGroup for testing.
func testToolGroup() mcptools.ToolGroup {
	return mcptools.ToolGroup{
		Name:        "test_tool",
		Description: "Test tool for unit tests",
		Operations: []mcptools.OperationDef{
			{
				OperationID: "listItems",
				Method:      "GET",
				Path:        "/repositories/{workspace}/{repo_slug}/items",
				Summary:     "List items",
				Description: "Returns all items",
				Params: []mcptools.ParamDef{
					{Name: "workspace", In: "path", Type: "string", Required: true},
					{Name: "repo_slug", In: "path", Type: "string", Required: true},
					{Name: "state", In: "query", Type: "string"},
				},
				Paginated: true,
			},
			{
				OperationID: "getItem",
				Method:      "GET",
				Path:        "/repositories/{workspace}/{repo_slug}/items/{item_id}",
				Summary:     "Get an item",
				Params: []mcptools.ParamDef{
					{Name: "workspace", In: "path", Type: "string", Required: true},
					{Name: "repo_slug", In: "path", Type: "string", Required: true},
					{Name: "item_id", In: "path", Type: "integer", Required: true},
				},
			},
			{
				OperationID: "createItem",
				Method:      "POST",
				Path:        "/repositories/{workspace}/{repo_slug}/items",
				Summary:     "Create an item",
				Params: []mcptools.ParamDef{
					{Name: "workspace", In: "path", Type: "string", Required: true},
					{Name: "repo_slug", In: "path", Type: "string", Required: true},
				},
				BodyFields: []mcptools.BodyFieldDef{
					{Path: "title", Type: "string", Desc: "Item title"},
					{Path: "content.raw", Type: "string", Desc: "Item content"},
				},
				HasBody: true,
			},
			{
				OperationID: "deleteItem",
				Method:      "DELETE",
				Path:        "/repositories/{workspace}/{repo_slug}/items/{item_id}",
				Summary:     "Delete an item",
				Params: []mcptools.ParamDef{
					{Name: "workspace", In: "path", Type: "string", Required: true},
					{Name: "repo_slug", In: "path", Type: "string", Required: true},
					{Name: "item_id", In: "path", Type: "integer", Required: true},
				},
			},
		},
	}
}

// newTestClient returns a Bitbucket client authenticated with test
// credentials and pointed at baseURL (typically an httptest server).
func newTestClient(t *testing.T, baseURL string) *client.BBClient {
	t.Helper()
	c, err := client.NewClientWithConfig("testuser", "testtoken", baseURL, "", "")
	if err != nil {
		t.Fatalf("NewClientWithConfig: %v", err)
	}
	return c
}

// callTool creates an MCP server whose tool group uses c, connects a client,
// and calls the tool with the given arguments.
func callTool(t *testing.T, group mcptools.ToolGroup, c *client.BBClient, args map[string]any) *mcp.CallToolResult {
	t.Helper()

	ctx, clientSession, serverSession := newConnectedServerClientWith(t, group, c)
	defer func() { _ = serverSession.Close() }()
	defer func() { _ = clientSession.Close() }()

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      group.Name,
		Arguments: args,
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	return res
}

func newConnectedServerClient(t *testing.T, group mcptools.ToolGroup) (context.Context, *mcp.ClientSession, *mcp.ServerSession) {
	t.Helper()
	return newConnectedServerClientWith(t, group, nil)
}

func newConnectedServerClientWith(t *testing.T, group mcptools.ToolGroup, c *client.BBClient) (context.Context, *mcp.ClientSession, *mcp.ServerSession) {
	t.Helper()

	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: testVersion}, nil)
	mcptools.RegisterToolGroup(server, group, c)

	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()

	serverSession, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf(serverConnectErrFmt, err)
	}

	mcpClient := mcp.NewClient(&mcp.Implementation{Name: testClientName, Version: testVersion}, nil)
	clientSession, err := mcpClient.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf(clientConnectErrFmt, err)
	}

	return ctx, clientSession, serverSession
}

func listTools(t *testing.T, clientSession *mcp.ClientSession, ctx context.Context) []*mcp.Tool {
	t.Helper()

	var tools []*mcp.Tool
	for tool, err := range clientSession.Tools(ctx, nil) {
		if err != nil {
			t.Fatalf(listingToolsErrFmt, err)
		}
		tools = append(tools, tool)
	}
	return tools
}

func schemaProperties(t *testing.T, tool *mcp.Tool) map[string]any {
	t.Helper()

	var schema map[string]any
	raw, err := json.Marshal(tool.InputSchema)
	if err != nil {
		t.Fatalf("marshal input schema: %v", err)
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("unmarshal input schema: %v", err)
	}

	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatal("expected properties in schema")
	}
	return props
}

// advertisedType returns the JSON Schema "type" of a tool input property.
func advertisedType(props map[string]any, name string) string {
	prop, _ := props[name].(map[string]any)
	typ, _ := prop["type"].(string)
	return typ
}

func operationEnum(t *testing.T, tool *mcp.Tool) []any {
	t.Helper()

	props := schemaProperties(t, tool)
	opProp, ok := props["operation"].(map[string]any)
	if !ok {
		t.Fatal("expected operation property in schema")
	}
	enumRaw, ok := opProp["enum"].([]any)
	if !ok {
		t.Fatal("expected enum in operation property")
	}
	return enumRaw
}

// textContent extracts the text from the first TextContent in a result.
func textContent(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatal("empty result content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected TextContent, got %T", res.Content[0])
	}
	return tc.Text
}

// ─── Tests ────────────────────────────────────────────────────────────────────

func TestRegisterToolGroup_ToolListedByClient(t *testing.T) {
	ctx, clientSession, serverSession := newConnectedServerClient(t, testToolGroup())
	defer func() { _ = serverSession.Close() }()
	defer func() { _ = clientSession.Close() }()

	tools := listTools(t, clientSession, ctx)

	if len(tools) != 1 {
		t.Fatalf(expectedSingleToolErrFmt, len(tools))
	}
	if tools[0].Name != "test_tool" {
		t.Errorf("expected tool name 'test_tool', got %q", tools[0].Name)
	}
}

func TestToolHandler_MissingOperation(t *testing.T) {
	res := callTool(t, testToolGroup(), nil, map[string]any{})
	if !res.IsError {
		t.Error("expected error for missing operation")
	}
	text := textContent(t, res)
	if text != "missing required parameter: operation" {
		t.Errorf(unexpectedErrorMsgErrFmt, text)
	}
}

func TestToolHandler_UnknownOperation(t *testing.T) {
	res := callTool(t, testToolGroup(), nil, map[string]any{
		"operation": "doesNotExist",
	})
	if !res.IsError {
		t.Error("expected error for unknown operation")
	}
	text := textContent(t, res)
	if text != "unknown operation: doesNotExist" {
		t.Errorf(unexpectedErrorMsgErrFmt, text)
	}
}

func TestToolHandler_MissingRequiredParam(t *testing.T) {
	res := callTool(t, testToolGroup(), nil, map[string]any{
		"operation": "listItems",
		"workspace": "myws",
		// missing repo_slug
	})
	if !res.IsError {
		t.Error("expected error for missing required param")
	}
	text := textContent(t, res)
	if text != "missing required parameter: repo_slug (for operation listItems)" {
		t.Errorf(unexpectedErrorMsgErrFmt, text)
	}
}

func TestToolHandler_NoAuth(t *testing.T) {
	// bb-mcp registers its tools with a nil client when no credentials are set.
	res := callTool(t, testToolGroup(), nil, map[string]any{
		"operation": "listItems",
		"workspace": "myws",
		"repo_slug": "myrepo",
	})
	if !res.IsError {
		t.Error("expected error for missing auth")
	}
	text := textContent(t, res)
	if !strings.HasPrefix(text, "authentication error: auth required") {
		t.Errorf(unexpectedErrorMsgErrFmt, text)
	}
}

func TestToolHandler_ConcurrentCallsShare429Cooldown(t *testing.T) {
	setupEnv(t)

	const retryAfter = time.Second
	var (
		mu         sync.Mutex
		limitedAt  time.Time
		earlyCalls int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		switch {
		case limitedAt.IsZero():
			limitedAt = time.Now()
			mu.Unlock()
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		case time.Since(limitedAt) < retryAfter:
			earlyCalls++
		}
		mu.Unlock()
		w.Header().Set(headerContentType, contentTypeJSON)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "title": "Item"})
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL+"/2.0")
	// Response hooks run in registration order, so this one fires after the
	// client has recorded the cooldown.
	limited := make(chan struct{})
	var once sync.Once
	c.OnAfterResponse(func(_ *resty.Client, resp *resty.Response) error {
		if resp.StatusCode() == http.StatusTooManyRequests {
			once.Do(func() { close(limited) })
		}
		return nil
	})

	ctx, clientSession, serverSession := newConnectedServerClientWith(t, testToolGroup(), c)
	defer func() { _ = serverSession.Close() }()
	defer func() { _ = clientSession.Close() }()

	call := func() (*mcp.CallToolResult, error) {
		return clientSession.CallTool(ctx, &mcp.CallToolParams{
			Name:      "test_tool",
			Arguments: map[string]any{"operation": "getItem", "workspace": "ws", "repo_slug": "repo", "item_id": 1},
		})
	}

	var wg sync.WaitGroup
	results := make([]*mcp.CallToolResult, 2)
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		results[0], errs[0] = call()
	}()
	<-limited
	go func() {
		defer wg.Done()
		results[1], errs[1] = call()
	}()
	wg.Wait()

	for i, res := range results {
		if errs[i] != nil {
			t.Fatalf("call %d: %v", i, errs[i])
		}
		if res.IsError {
			t.Fatalf("call %d: %s", i, textContent(t, res))
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if earlyCalls != 0 {
		t.Errorf("expected no request during the Retry-After cooldown, got %d", earlyCalls)
	}
}

func TestToolHandler_RetryAfterBeyondCap_ReturnsRateLimitError(t *testing.T) {
	setupEnv(t)

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	res := callTool(t, testToolGroup(), newTestClient(t, srv.URL+"/2.0"), map[string]any{
		"operation": "getItem",
		"workspace": "ws",
		"repo_slug": "repo",
		"item_id":   1,
	})
	if !res.IsError {
		t.Fatal("expected rate-limit error")
	}
	if text := textContent(t, res); !strings.Contains(text, "retry in 3600 s") {
		t.Errorf(unexpectedErrorMsgErrFmt, text)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("expected 1 request (no retry past the cap), got %d", got)
	}
}

func TestToolHandler_GET_Success(t *testing.T) {
	setupEnv(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("expected GET, got %s", r.Method)
		}
		expected := "/2.0/repositories/myws/myrepo/items/42"
		if r.URL.Path != expected {
			t.Errorf("expected path %s, got %s", expected, r.URL.Path)
		}
		w.Header().Set(headerContentType, contentTypeJSON)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "title": "Test Item"})
	}))
	defer srv.Close()

	res := callTool(t, testToolGroup(), newTestClient(t, srv.URL+"/2.0"), map[string]any{
		"operation": "getItem",
		"workspace": "myws",
		"repo_slug": "myrepo",
		"item_id":   42,
	})
	if res.IsError {
		t.Fatalf(unexpectedErrorErrFmt, textContent(t, res))
	}

	text := textContent(t, res)
	var result map[string]any
	if err := json.Unmarshal([]byte(text), &result); err != nil {
		t.Fatalf(invalidJSONResponseErrFmt, err)
	}
	if result["title"] != "Test Item" {
		t.Errorf("expected title 'Test Item', got %v", result["title"])
	}
}

func TestToolHandler_GET_PaginatedList(t *testing.T) {
	setupEnv(t)

	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		w.Header().Set(headerContentType, contentTypeJSON)
		switch {
		case r.URL.Path == "/2.0/repositories/myws/myrepo/items" && callCount == 1:
			nextURL := "http://" + r.Host + "/page2"
			_ = json.NewEncoder(w).Encode(map[string]any{
				"values": []any{map[string]any{"id": 1, "title": "Item 1"}},
				"next":   nextURL,
			})
		case r.URL.Path == "/page2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"values": []any{map[string]any{"id": 2, "title": "Item 2"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	res := callTool(t, testToolGroup(), newTestClient(t, srv.URL+"/2.0"), map[string]any{
		"operation": "listItems",
		"workspace": "myws",
		"repo_slug": "myrepo",
	})
	if res.IsError {
		t.Fatalf(unexpectedErrorErrFmt, textContent(t, res))
	}

	text := textContent(t, res)
	var items []any
	if err := json.Unmarshal([]byte(text), &items); err != nil {
		t.Fatalf(invalidJSONResponseErrFmt, err)
	}
	if len(items) != 2 {
		t.Errorf("expected 2 items, got %d", len(items))
	}
	if callCount != 2 {
		t.Errorf("expected 2 HTTP calls (pagination), got %d", callCount)
	}
}

func TestToolHandler_POST_WithBodyFields(t *testing.T) {
	setupEnv(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decoding body: %v", err)
		}
		if body["title"] != newItemTitle {
			t.Errorf("expected title %q, got %v", newItemTitle, body["title"])
		}
		content, _ := body["content"].(map[string]any)
		if content["raw"] != "Hello world" {
			t.Errorf("expected content.raw 'Hello world', got %v", content["raw"])
		}
		w.Header().Set(headerContentType, contentTypeJSON)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 99, "title": newItemTitle})
	}))
	defer srv.Close()

	res := callTool(t, testToolGroup(), newTestClient(t, srv.URL+"/2.0"), map[string]any{
		"operation":        "createItem",
		"workspace":        "myws",
		"repo_slug":        "myrepo",
		"body_title":       newItemTitle,
		"body_content_raw": "Hello world",
	})
	if res.IsError {
		t.Fatalf(unexpectedErrorErrFmt, textContent(t, res))
	}

	text := textContent(t, res)
	var result map[string]any
	if err := json.Unmarshal([]byte(text), &result); err != nil {
		t.Fatalf(invalidJSONResponseErrFmt, err)
	}
	if result["title"] != newItemTitle {
		t.Errorf("expected title %q, got %v", newItemTitle, result["title"])
	}
}

func TestToolHandler_DELETE_Success(t *testing.T) {
	setupEnv(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("expected DELETE, got %s", r.Method)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	res := callTool(t, testToolGroup(), newTestClient(t, srv.URL+"/2.0"), map[string]any{
		"operation": "deleteItem",
		"workspace": "myws",
		"repo_slug": "myrepo",
		"item_id":   42,
	})
	if res.IsError {
		t.Fatalf(unexpectedErrorErrFmt, textContent(t, res))
	}

	text := textContent(t, res)
	if text != "OK" {
		t.Errorf("expected 'OK', got %q", text)
	}
}

func TestToolHandler_POST_WithRawBody(t *testing.T) {
	setupEnv(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decoding body: %v", err)
		}
		if body["custom"] != "field" {
			t.Errorf("expected custom field, got %v", body["custom"])
		}
		w.Header().Set(headerContentType, contentTypeJSON)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 1})
	}))
	defer srv.Close()

	res := callTool(t, testToolGroup(), newTestClient(t, srv.URL+"/2.0"), map[string]any{
		"operation": "createItem",
		"workspace": "myws",
		"repo_slug": "myrepo",
		"body":      `{"custom":"field"}`,
	})
	if res.IsError {
		t.Fatalf(unexpectedErrorErrFmt, textContent(t, res))
	}
}

// ─── Integration tests using InMemoryTransport ───────────────────────────────
// These tests validate the full MCP protocol round-trip without hitting
// Bitbucket API. They use modified test infrastructure to intercept HTTP calls.

func TestToolHandler_MultipleOperationsPerTool(t *testing.T) {
	// Verify that a single tool exposes multiple operations via the operation enum.
	group := testToolGroup()

	ctx, clientSession, serverSession := newConnectedServerClient(t, group)
	defer func() { _ = serverSession.Close() }()
	defer func() { _ = clientSession.Close() }()

	tools := listTools(t, clientSession, ctx)

	if len(tools) != 1 {
		t.Fatalf(expectedSingleToolErrFmt, len(tools))
	}

	enumRaw := operationEnum(t, tools[0])

	if len(enumRaw) != 4 {
		t.Errorf("expected 4 operations in enum, got %d", len(enumRaw))
	}

	expectedOps := map[string]bool{
		"listItems":  true,
		"getItem":    true,
		"createItem": true,
		"deleteItem": true,
	}
	for _, op := range enumRaw {
		opStr, ok := op.(string)
		if !ok {
			t.Errorf("expected string enum value, got %T", op)
			continue
		}
		if !expectedOps[opStr] {
			t.Errorf("unexpected operation in enum: %s", opStr)
		}
	}
}

func TestToolHandler_GeneratedPRToolGroup(t *testing.T) {
	// Smoke test: verify the generated PRToolGroup can be registered.
	ctx, clientSession, serverSession := newConnectedServerClient(t, mcptools.PRToolGroup)
	defer func() { _ = serverSession.Close() }()
	defer func() { _ = clientSession.Close() }()

	tools := listTools(t, clientSession, ctx)

	if len(tools) != 1 {
		t.Fatalf(expectedSingleToolErrFmt, len(tools))
	}
	if tools[0].Name != "bitbucket_pr" {
		t.Errorf("expected tool name 'bitbucket_pr', got %q", tools[0].Name)
	}
}

func TestToolHandler_AllGeneratedToolGroups(t *testing.T) {
	// Smoke test: verify all generated tool groups can be registered.
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: testVersion}, nil)

	for _, g := range mcptools.AllToolGroups {
		mcptools.RegisterToolGroup(server, g, nil)
	}

	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()

	serverSession, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf(serverConnectErrFmt, err)
	}
	defer func() { _ = serverSession.Close() }()

	mcpClient := mcp.NewClient(&mcp.Implementation{Name: testClientName, Version: testVersion}, nil)
	clientSession, err := mcpClient.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf(clientConnectErrFmt, err)
	}
	defer func() { _ = clientSession.Close() }()

	var tools []*mcp.Tool
	for tool, err := range clientSession.Tools(ctx, nil) {
		if err != nil {
			t.Fatalf(listingToolsErrFmt, err)
		}
		tools = append(tools, tool)
	}

	if len(tools) != len(mcptools.AllToolGroups) {
		t.Errorf("expected %d tools, got %d", len(mcptools.AllToolGroups), len(tools))
	}
}

func TestGeneratedToolSchemas_AdvertiseDeclaredTypes(t *testing.T) {
	jsonSchemaTypes := map[string]bool{"string": true, "integer": true, "boolean": true}

	for _, g := range mcptools.AllToolGroups {
		t.Run(g.Name, func(t *testing.T) {
			ctx, clientSession, serverSession := newConnectedServerClient(t, g)
			defer func() { _ = serverSession.Close() }()
			defer func() { _ = clientSession.Close() }()
			props := schemaProperties(t, listTools(t, clientSession, ctx)[0])

			declared := map[string]map[string]bool{}
			declare := func(opID, key, typ string) {
				if !jsonSchemaTypes[typ] {
					t.Errorf("%s: %s declares type %q, want one of string/integer/boolean", opID, key, typ)
				}
				if declared[key] == nil {
					declared[key] = map[string]bool{}
				}
				declared[key][typ] = true
			}
			for _, op := range g.Operations {
				for _, p := range op.Params {
					declare(op.OperationID, p.Name, p.Type)
				}
				for _, bf := range op.BodyFields {
					declare(op.OperationID, "body_"+strings.ReplaceAll(bf.Path, ".", "_"), bf.Type)
				}
			}

			for key, types := range declared {
				want := "string"
				if len(types) == 1 {
					for typ := range types {
						want = typ
					}
				}
				if got := advertisedType(props, key); got != want {
					t.Errorf("%s: declared %v, want advertised type %q, got %q", key, types, want, got)
				}
			}
		})
	}
}

func TestPRTool_AdvertisesTypedBodyFields(t *testing.T) {
	ctx, clientSession, serverSession := newConnectedServerClient(t, mcptools.PRToolGroup)
	defer func() { _ = serverSession.Close() }()
	defer func() { _ = clientSession.Close() }()
	props := schemaProperties(t, listTools(t, clientSession, ctx)[0])

	for key, want := range map[string]string{
		"body_close_source_branch": "boolean",
		"body_draft":               "boolean",
		"body_inline_to":           "integer",
		"body_title":               "string",
	} {
		if got := advertisedType(props, key); got != want {
			t.Errorf("%s: expected type %q, got %q", key, want, got)
		}
	}
}

func TestToolHandler_POST_TypedBodyFields(t *testing.T) {
	setupEnv(t)

	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body = nil
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decoding body: %v", err)
		}
		w.Header().Set(headerContentType, contentTypeJSON)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 1})
	}))
	defer srv.Close()
	t.Setenv("BITBUCKET_BASE_URL", srv.URL+"/2.0")

	for _, tc := range []struct {
		name  string
		draft any
	}{
		{"boolean argument", true},
		{"string argument", "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := callTool(t, mcptools.PRToolGroup, map[string]any{
				"operation":                "createAPullRequest",
				"workspace":                "myws",
				"repo_slug":                "myrepo",
				"body_title":               newItemTitle,
				"body_draft":               tc.draft,
				"body_close_source_branch": false,
			})
			if res.IsError {
				t.Fatalf(unexpectedErrorErrFmt, textContent(t, res))
			}
			if body["draft"] != true {
				t.Errorf("expected draft to be JSON boolean true, got %#v", body["draft"])
			}
			if body["close_source_branch"] != false {
				t.Errorf("expected close_source_branch to be JSON boolean false, got %#v", body["close_source_branch"])
			}
		})
	}
}

func TestToolHandler_POST_IntegersAbove2Pow53StayExact(t *testing.T) {
	setupEnv(t)

	var path, body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.Header().Set(headerContentType, contentTypeJSON)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":1}`))
	}))
	defer srv.Close()
	t.Setenv("BITBUCKET_BASE_URL", srv.URL+"/2.0")

	const big = "9007199254740993"
	res := callTool(t, mcptools.PRToolGroup, map[string]any{
		"operation":        "createACommentOnAPullRequest",
		"workspace":        "myws",
		"repo_slug":        "myrepo",
		"pull_request_id":  json.Number(big),
		"body_content_raw": "reply",
		"body_parent_id":   json.Number(big),
	})
	if res.IsError {
		t.Fatalf(unexpectedErrorErrFmt, textContent(t, res))
	}
	if want := "/2.0/repositories/myws/myrepo/pullrequests/" + big + "/comments"; path != want {
		t.Errorf("expected path %s, got %s", want, path)
	}
	if want := `"parent":{"id":` + big + `}`; !strings.Contains(body, want) {
		t.Errorf("expected body to contain %s, got %s", want, body)
	}
}

func TestToolHandler_POST_InvalidTypedBodyField(t *testing.T) {
	setupEnv(t)

	res := callTool(t, mcptools.PRToolGroup, map[string]any{
		"operation":  "createAPullRequest",
		"workspace":  "myws",
		"repo_slug":  "myrepo",
		"body_draft": "maybe",
	})
	if !res.IsError {
		t.Fatal("expected error for non-boolean body_draft")
	}
	if text := textContent(t, res); !strings.Contains(text, "body_draft") {
		t.Errorf(unexpectedErrorMsgErrFmt, text)
	}
}

func TestToolHandler_SendsExplicitFalseAndZero(t *testing.T) {
	setupEnv(t)

	var query, body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	t.Setenv("BITBUCKET_BASE_URL", srv.URL+"/2.0")

	group := mcptools.ToolGroup{
		Name: "test_tool",
		Operations: []mcptools.OperationDef{{
			OperationID: "updateItem",
			Method:      "PUT",
			Path:        "/items",
			Params: []mcptools.ParamDef{
				{Name: "notify", In: "query", Type: "boolean"},
				{Name: "retries", In: "query", Type: "integer"},
				{Name: "comment", In: "query", Type: "string"},
			},
			BodyFields: []mcptools.BodyFieldDef{
				{Path: "enabled", Type: "boolean"},
				{Path: "limits.max", Type: "integer"},
			},
			HasBody: true,
		}},
	}
	res := callTool(t, group, map[string]any{
		"operation":       "updateItem",
		"notify":          false,
		"retries":         0,
		"comment":         "",
		"body_enabled":    false,
		"body_limits_max": 0,
	})
	if res.IsError {
		t.Fatalf(unexpectedErrorErrFmt, textContent(t, res))
	}
	if want := "notify=false&retries=0"; query != want {
		t.Errorf("query = %q, want %q (empty strings count as unset)", query, want)
	}
	if want := `{"enabled":false,"limits":{"max":0}}`; body != want {
		t.Errorf("body = %s, want %s", body, want)
	}
}

func TestToolHandler_RawBodyRejectedForOperationWithoutBody(t *testing.T) {
	setupEnv(t)

	res := callTool(t, testToolGroup(), map[string]any{
		"operation": "deleteItem",
		"workspace": "myws",
		"repo_slug": "myrepo",
		"item_id":   1,
		"body":      `{"ignored":true}`,
	})
	if !res.IsError {
		t.Fatal("expected an error for a raw body on an operation without a request body")
	}
	if text := textContent(t, res); !strings.Contains(text, "does not accept body") {
		t.Errorf(unexpectedErrorMsgErrFmt, text)
	}
}

func TestReposTool_AdvertisesInlineUploads(t *testing.T) {
	ctx, clientSession, serverSession := newConnectedServerClient(t, mcptools.ReposToolGroup)
	defer func() { _ = serverSession.Close() }()
	defer func() { _ = clientSession.Close() }()

	if got := advertisedType(schemaProperties(t, listTools(t, clientSession, ctx)[0]), "upload_files"); got != "object" {
		t.Errorf("upload_files: expected type object, got %q", got)
	}

	ctx, clientSession, serverSession = newConnectedServerClient(t, mcptools.PRToolGroup)
	defer func() { _ = serverSession.Close() }()
	defer func() { _ = clientSession.Close() }()
	if _, ok := schemaProperties(t, listTools(t, clientSession, ctx)[0])["upload_files"]; ok {
		t.Error("upload_files must only be advertised by tools with an upload operation")
	}
}

func TestToolHandler_UploadsInlineFiles(t *testing.T) {
	setupEnv(t)

	var (
		path, rawQuery string
		fields         = map[string]string{}
		files          = map[string]string{}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, rawQuery = r.URL.Path, r.URL.RawQuery
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parsing multipart form: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for name, values := range r.MultipartForm.Value {
			fields[name] = strings.Join(values, ",")
		}
		for name, headers := range r.MultipartForm.File {
			f, err := headers[0].Open()
			if err != nil {
				t.Errorf("opening %s: %v", name, err)
				continue
			}
			b, _ := io.ReadAll(f)
			_ = f.Close()
			files[name] = string(b)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	t.Setenv("BITBUCKET_BASE_URL", srv.URL+"/2.0")

	res := callTool(t, mcptools.ReposToolGroup, map[string]any{
		"operation": "createACommitByUploadingAFile",
		"workspace": "myws",
		"repo_slug": "myrepo",
		"message":   "Add docs",
		"branch":    "docs",
		"upload_files": map[string]any{
			"docs/README.md": "# Title\n",
			"/notes.txt":     "",
		},
	})
	if res.IsError {
		t.Fatalf(unexpectedErrorErrFmt, textContent(t, res))
	}
	if want := "/2.0/repositories/myws/myrepo/src"; path != want {
		t.Errorf("path = %s, want %s", path, want)
	}
	if rawQuery != "" {
		t.Errorf("query = %q, want the parameters in the form", rawQuery)
	}
	if want := map[string]string{"message": "Add docs", "branch": "docs"}; !reflect.DeepEqual(fields, want) {
		t.Errorf("form fields = %#v, want %#v", fields, want)
	}
	if want := map[string]string{"docs/README.md": "# Title\n", "notes.txt": ""}; !reflect.DeepEqual(files, want) {
		t.Errorf("files = %#v, want %#v", files, want)
	}
}

func TestToolHandler_InvalidInlineUploads(t *testing.T) {
	setupEnv(t)

	for name, uploads := range map[string]any{
		"not an object":      `{"a.md":"x"}`,
		"non-string content": map[string]any{"a.md": 1},
		"empty path":         map[string]any{"/": "x"},
		"duplicate path":     map[string]any{"a.md": "x", "/a.md": "y"},
	} {
		t.Run(name, func(t *testing.T) {
			res := callTool(t, mcptools.ReposToolGroup, map[string]any{
				"operation":    "createACommitByUploadingAFile",
				"workspace":    "myws",
				"repo_slug":    "myrepo",
				"upload_files": uploads,
			})
			if !res.IsError || !strings.Contains(textContent(t, res), "invalid upload_files") {
				t.Errorf("expected an invalid upload_files error, got %#v", res.Content)
			}
		})
	}
}

// ─── Git context inference tests ──────────────────────────────────────────────

// setupFakeGitRepo creates a temporary directory with a minimal .git/config
// pointing to the given remote URL and changes the working directory there.
func setupFakeGitRepo(t *testing.T, remoteURL string) {
	t.Helper()
	root := t.TempDir()
	gitDir := filepath.Join(root, ".git")
	if err := os.Mkdir(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	config := "[remote \"origin\"]\n\turl = " + remoteURL + "\n"
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}

	origDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origDir) })
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
}

func TestToolHandler_InferWorkspaceRepoFromGit(t *testing.T) {
	setupEnv(t)
	setupFakeGitRepo(t, "git@bitbucket.org:git-ws/git-repo.git")
	t.Setenv("BITBUCKET_WORKSPACE", "")
	t.Setenv("BITBUCKET_REPO_SLUG", "")

	var receivedPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		w.Header().Set(headerContentType, contentTypeJSON)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "title": "Test Item"})
	}))
	defer srv.Close()

	// Call without workspace or repo_slug — should infer from git remote.
	res := callTool(t, testToolGroup(), newTestClient(t, srv.URL+"/2.0"), map[string]any{
		"operation": "getItem",
		"item_id":   42,
	})
	if res.IsError {
		t.Fatalf("expected success but got error: %s", textContent(t, res))
	}

	if !strings.Contains(receivedPath, "/repositories/git-ws/git-repo/") {
		t.Errorf("expected inferred workspace/repo in path, got %s", receivedPath)
	}
}

func TestToolHandler_InferWorkspaceRepoFromHTTPS(t *testing.T) {
	setupEnv(t)
	setupFakeGitRepo(t, "https://bitbucket.org/https-ws/https-repo.git")
	t.Setenv("BITBUCKET_WORKSPACE", "")
	t.Setenv("BITBUCKET_REPO_SLUG", "")

	var receivedPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		w.Header().Set(headerContentType, contentTypeJSON)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "title": "Item"})
	}))
	defer srv.Close()

	res := callTool(t, testToolGroup(), newTestClient(t, srv.URL+"/2.0"), map[string]any{
		"operation": "getItem",
		"item_id":   1,
	})
	if res.IsError {
		t.Fatalf("expected success but got error: %s", textContent(t, res))
	}

	if !strings.Contains(receivedPath, "/repositories/https-ws/https-repo/") {
		t.Errorf("expected HTTPS-inferred path, got %s", receivedPath)
	}
}

func TestToolHandler_ExplicitParamsOverrideGit(t *testing.T) {
	setupEnv(t)
	setupFakeGitRepo(t, "git@bitbucket.org:inferred-ws/inferred-repo.git")
	t.Setenv("BITBUCKET_WORKSPACE", "")
	t.Setenv("BITBUCKET_REPO_SLUG", "")

	var receivedPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		w.Header().Set(headerContentType, contentTypeJSON)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "title": "Test Item"})
	}))
	defer srv.Close()

	// Provide explicit workspace/repo_slug — should override git remote.
	res := callTool(t, testToolGroup(), newTestClient(t, srv.URL+"/2.0"), map[string]any{
		"operation": "getItem",
		"workspace": "explicit-ws",
		"repo_slug": "explicit-repo",
		"item_id":   42,
	})
	if res.IsError {
		t.Fatalf("expected success but got error: %s", textContent(t, res))
	}

	if !strings.Contains(receivedPath, "/repositories/explicit-ws/explicit-repo/") {
		t.Errorf("expected explicit params to override git, got %s", receivedPath)
	}
}

func TestToolHandler_EnvVarOverridesGit(t *testing.T) {
	setupEnv(t)
	setupFakeGitRepo(t, "git@bitbucket.org:inferred-ws/inferred-repo.git")
	t.Setenv("BITBUCKET_WORKSPACE", "env-ws")
	t.Setenv("BITBUCKET_REPO_SLUG", "env-repo")

	var receivedPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		w.Header().Set(headerContentType, contentTypeJSON)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "title": "Test Item"})
	}))
	defer srv.Close()

	// No workspace/repo_slug in args — env vars should win over git.
	res := callTool(t, testToolGroup(), newTestClient(t, srv.URL+"/2.0"), map[string]any{
		"operation": "getItem",
		"item_id":   42,
	})
	if res.IsError {
		t.Fatalf("expected success but got error: %s", textContent(t, res))
	}

	if !strings.Contains(receivedPath, "/repositories/env-ws/env-repo/") {
		t.Errorf("expected env vars to override git inference, got %s", receivedPath)
	}
}

func TestToolHandler_NoGitRepo_StillRequiresParams(t *testing.T) {
	// Change to a directory with no .git
	origDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origDir) })
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}

	t.Setenv("BITBUCKET_WORKSPACE", "")
	t.Setenv("BITBUCKET_REPO_SLUG", "")

	res := callTool(t, testToolGroup(), nil, map[string]any{
		"operation": "getItem",
		"item_id":   42,
	})
	if !res.IsError {
		t.Error("expected error for missing workspace/repo_slug when not in git repo")
	}
	text := textContent(t, res)
	if !strings.Contains(text, "missing required parameter") {
		t.Errorf("expected missing required parameter error, got: %s", text)
	}
}
