package mcptools_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/mcptools"
)

func useIDFormat(t *testing.T) {
	t.Helper()
	setupEnv(t)
	mcptools.Format = "id"
}

func idFormatToolGroup() mcptools.ToolGroup {
	repoParams := []mcptools.ParamDef{
		{Name: "workspace", In: "path", Type: "string", Required: true},
		{Name: "repo_slug", In: "path", Type: "string", Required: true},
	}
	op := func(id, path string) mcptools.OperationDef {
		return mcptools.OperationDef{OperationID: id, Method: "GET", Path: "/repositories/{workspace}/{repo_slug}" + path, Params: repoParams, Paginated: true}
	}
	return mcptools.ToolGroup{
		Name:        "id_tool",
		Description: "Operations covering every id-format response shape",
		Operations: []mcptools.OperationDef{
			op("getPatch", "/patch"),
			op("getItem", "/item"),
			op("listCommits", "/commits"),
			op("getUser", "/user"),
			op("getTag", "/tag"),
			op("getDiffstat", "/diffstat"),
			op("listMixed", "/mixed"),
		},
	}
}

// idFormatAPI starts a fake Bitbucket API and returns a client pointed at it.
func idFormatAPI(t *testing.T) *client.BBClient {
	t.Helper()
	page := func(values ...map[string]any) map[string]any { return map[string]any{"values": values} }
	jsonBodies := map[string]any{
		"/item":     map[string]any{"id": 42, "hash": "ignored", "title": "Item"},
		"/commits":  page(map[string]any{"hash": "abc123", "message": "one"}, map[string]any{"hash": "def456", "message": "two"}),
		"/user":     map[string]any{"uuid": "{u-1}", "name": "ignored"},
		"/tag":      map[string]any{"name": "2026-01-01T00:00:00Z", "target": map[string]any{"hash": "nested"}},
		"/diffstat": page(map[string]any{"status": "modified", "lines_added": 3}),
		"/mixed":    page(map[string]any{"id": 1}, map[string]any{"title": "no id"}),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		suffix := strings.TrimPrefix(r.URL.Path, "/2.0/repositories/ws/repo")
		if suffix == "/patch" {
			w.Header().Set(headerContentType, "text/plain")
			_, _ = w.Write([]byte("diff --git a/x b/x\n+added\n"))
			return
		}
		body, ok := jsonBodies[suffix]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set(headerContentType, contentTypeJSON)
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return newTestClient(t, srv.URL+"/2.0")
}

func callOperation(t *testing.T, ctx context.Context, cs *mcp.ClientSession, tool, operation string) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      tool,
		Arguments: map[string]any{"operation": operation, "workspace": "ws", "repo_slug": "repo"},
	})
	if err != nil {
		t.Fatalf("CallTool %s: %v", operation, err)
	}
	return res
}

func TestIDFormat_TextResponseIsErrorAndServerKeepsServing(t *testing.T) {
	useIDFormat(t)
	c := idFormatAPI(t)
	group := idFormatToolGroup()
	ctx, cs, ss := newConnectedServerClientWith(t, group, c)
	t.Cleanup(func() { _ = cs.Close(); _ = ss.Close() })

	res := callOperation(t, ctx, cs, group.Name, "getPatch")
	if !res.IsError {
		t.Fatalf("expected error result for text response, got %q", textContent(t, res))
	}
	if msg := textContent(t, res); !strings.Contains(msg, "returns text") || !strings.Contains(msg, "markdown") {
		t.Errorf("expected text-response hint, got %q", msg)
	}

	res = callOperation(t, ctx, cs, group.Name, "getItem")
	if res.IsError || textContent(t, res) != "42\n" {
		t.Fatalf("expected server to answer the next call with id 42, got error=%v %q", res.IsError, textContent(t, res))
	}
}

func TestIDFormat_IdentifierFields(t *testing.T) {
	useIDFormat(t)
	c := idFormatAPI(t)
	group := idFormatToolGroup()
	ctx, cs, ss := newConnectedServerClientWith(t, group, c)
	t.Cleanup(func() { _ = cs.Close(); _ = ss.Close() })

	tests := []struct {
		operation string
		want      string
		wantErr   string
	}{
		{operation: "getItem", want: "42\n"},
		{operation: "listCommits", want: "abc123\ndef456\n"},
		{operation: "getUser", want: "{u-1}\n"},
		{operation: "getTag", want: "2026-01-01T00:00:00Z\n"},
		{operation: "getDiffstat", wantErr: "no identifier field"},
		{operation: "listMixed", wantErr: "item 1: no identifier field"},
	}
	for _, tc := range tests {
		t.Run(tc.operation, func(t *testing.T) {
			res := callOperation(t, ctx, cs, group.Name, tc.operation)
			got := textContent(t, res)
			if tc.wantErr != "" {
				if !res.IsError || !strings.Contains(got, tc.wantErr) {
					t.Fatalf("expected error containing %q, got error=%v %q", tc.wantErr, res.IsError, got)
				}
				return
			}
			if res.IsError || got != tc.want {
				t.Fatalf("expected %q, got error=%v %q", tc.want, res.IsError, got)
			}
		})
	}
}

func TestRecoverToolPanics_PanicBecomesErrorResult(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: testVersion}, nil)
	tool := &mcp.Tool{Name: "panicky", InputSchema: json.RawMessage(`{"type":"object"}`)}
	server.AddTool(tool, mcptools.RecoverToolPanics(func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		panic("boom")
	}))

	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf(serverConnectErrFmt, err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: testClientName, Version: testVersion}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf(clientConnectErrFmt, err)
	}
	t.Cleanup(func() { _ = cs.Close(); _ = ss.Close() })

	for _, operation := range []string{"explodeFirst", "explodeAgain"} {
		res := callOperation(t, ctx, cs, tool.Name, operation)
		if !res.IsError {
			t.Fatalf("expected error result for %s", operation)
		}
		if msg := textContent(t, res); !strings.Contains(msg, operation) || !strings.Contains(msg, "boom") {
			t.Errorf("expected operation id and panic value in %q", msg)
		}
	}
}
