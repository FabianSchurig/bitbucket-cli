package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/config"
	"github.com/FabianSchurig/bitbucket-cli/internal/mcptools"
	"github.com/FabianSchurig/bitbucket-cli/internal/prompts"
)

// connect starts an in-memory client session against server.
func connect(t *testing.T, server *mcp.Server) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })

	client := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "v0.0.1"}, nil)
	clientSession, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = clientSession.Close() })
	return clientSession
}

func listedTools(t *testing.T, session *mcp.ClientSession) map[string]*mcp.Tool {
	t.Helper()
	tools := map[string]*mcp.Tool{}
	for tool, err := range session.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatalf("tool listing failed: %v", err)
		}
		tools[tool.Name] = tool
	}
	return tools
}

func TestNewSSEHandler_CrossOriginProtection(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0.0.1"}, nil)
	handler := newSSEHandler(server)

	tests := []struct {
		name        string
		method      string
		origin      string
		host        string
		wantBlocked bool
	}{
		{
			name:        "same-origin POST allowed",
			method:      http.MethodPost,
			origin:      "http://localhost:8080",
			host:        "localhost:8080",
			wantBlocked: false,
		},
		{
			name:        "cross-origin POST blocked",
			method:      http.MethodPost,
			origin:      "http://evil.example.com",
			host:        "localhost:8080",
			wantBlocked: true,
		},
		{
			name:        "safe GET allowed regardless of origin",
			method:      http.MethodGet,
			origin:      "http://evil.example.com",
			host:        "localhost:8080",
			wantBlocked: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, "http://"+tt.host+"/mcp", nil)
			req.Header.Set("Origin", tt.origin)
			req.Host = tt.host
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			blocked := rr.Code == http.StatusForbidden
			if blocked != tt.wantBlocked {
				t.Errorf("got status %d, wantBlocked=%v", rr.Code, tt.wantBlocked)
			}
		})
	}
}

func TestRegisterAllTools(t *testing.T) {
	cfg, err := config.Parse([]byte(`
server:
  allowed_methods: ["GET", "POST", "PUT", "PATCH", "DELETE"]
  ignored_tools: []
`))
	if err != nil {
		t.Fatal(err)
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0.0.1"}, nil)
	registered := registerAllTools(server, cfg, nil)

	tools := listedTools(t, connect(t, server))
	if len(tools) != len(mcptools.AllToolGroups) {
		t.Fatalf("expected %d registered MCP tools, got %d", len(mcptools.AllToolGroups), len(tools))
	}
	for _, name := range registered {
		if tools[name] == nil {
			t.Errorf("registerAllTools reported %q, but it is not listed", name)
		}
	}
	if len(registered) != len(tools) {
		t.Errorf("registerAllTools reported %d tools, %d listed", len(registered), len(tools))
	}
}

func TestRegisterAllTools_FiltersDELETE(t *testing.T) {
	cfg, err := config.Parse([]byte(`
server:
  allowed_methods: ["GET", "POST", "PUT", "PATCH"]
`))
	if err != nil {
		t.Fatal(err)
	}

	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0.0.1"}, nil)
	registerAllTools(server, cfg, nil)

	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()

	serverSession, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()

	client := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "v0.0.1"}, nil)
	clientSession, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()

	for tool, err := range clientSession.Tools(ctx, nil) {
		if err != nil {
			t.Fatalf("tool listing failed: %v", err)
		}
		// Check that no tool description mentions DELETE.
		desc := tool.Description
		if strings.Contains(desc, "[DELETE]") {
			t.Errorf("tool %q still contains DELETE operations after filtering", tool.Name)
		}
	}
}

func TestRegisterAllTools_IgnoredTool(t *testing.T) {
	cfg, err := config.Parse([]byte(`
server:
  ignored_tools:
    - bitbucket_pr
`))
	if err != nil {
		t.Fatal(err)
	}

	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0.0.1"}, nil)
	registerAllTools(server, cfg, nil)

	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()

	serverSession, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()

	client := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "v0.0.1"}, nil)
	clientSession, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()

	for tool, err := range clientSession.Tools(ctx, nil) {
		if err != nil {
			t.Fatalf("tool listing failed: %v", err)
		}
		if tool.Name == "bitbucket_pr" {
			t.Error("bitbucket_pr should be ignored but was registered")
		}
	}
}

func TestRegisterAllTools_DescriptionOverride(t *testing.T) {
	cfg, err := config.Parse([]byte(`
tool_overrides:
  bitbucket_pr:
    description: "Custom PR description"
`))
	if err != nil {
		t.Fatal(err)
	}

	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0.0.1"}, nil)
	registerAllTools(server, cfg, nil)

	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()

	serverSession, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()

	client := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "v0.0.1"}, nil)
	clientSession, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()

	for tool, err := range clientSession.Tools(ctx, nil) {
		if err != nil {
			t.Fatalf("tool listing failed: %v", err)
		}
		if tool.Name == "bitbucket_pr" {
			if tool.Description != "Custom PR description" {
				t.Errorf("expected overridden description, got %q", tool.Description)
			}
			return
		}
	}
	t.Error("bitbucket_pr tool not found")
}

func TestRegisterAllTools_SingleOverrideFileKeepsDefaultSafety(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "mcp_config.yaml")
	if err := os.WriteFile(cfgPath, []byte(`
tool_overrides:
  bitbucket_search:
    description: "Custom search description"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0.0.1"}, nil)
	registerAllTools(server, cfg, nil)
	tools := listedTools(t, connect(t, server))

	for _, hidden := range []string{"bitbucket_addon", "bitbucket_properties"} {
		if tools[hidden] != nil {
			t.Errorf("%s should stay hidden by the default config", hidden)
		}
	}
	for name, tool := range tools {
		if strings.Contains(tool.Description, "[DELETE]") {
			t.Errorf("tool %q exposes DELETE operations", name)
		}
	}
	if search := tools["bitbucket_search"]; search == nil || search.Description != "Custom search description" {
		t.Error("bitbucket_search should be listed with the user description")
	}
}

var toolNamePattern = regexp.MustCompile(`\bbitbucket_[a-z0-9_-]+`)

func TestPlaybooks_ReferenceOnlyListedTools(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0.0.1"}, nil)
	prompts.Register(server, registerAllTools(server, config.DefaultConfig(), nil))
	session := connect(t, server)
	tools := listedTools(t, session)

	ctx := context.Background()
	rendered := 0
	for prompt, err := range session.Prompts(ctx, nil) {
		if err != nil {
			t.Fatalf("listing prompts: %v", err)
		}
		result, err := session.GetPrompt(ctx, &mcp.GetPromptParams{
			Name:      prompt.Name,
			Arguments: map[string]string{"pull_request_id": "1"},
		})
		if err != nil {
			t.Fatalf("rendering %s: %v", prompt.Name, err)
		}
		rendered++
		var refs []string
		for _, msg := range result.Messages {
			text, ok := msg.Content.(*mcp.TextContent)
			if !ok {
				t.Fatalf("%s: expected TextContent, got %T", prompt.Name, msg.Content)
			}
			refs = append(refs, toolNamePattern.FindAllString(text.Text, -1)...)
		}
		if len(refs) == 0 {
			t.Errorf("%s references no tools", prompt.Name)
		}
		for _, ref := range refs {
			if tools[ref] == nil {
				t.Errorf("%s references %q, which is not in tools/list", prompt.Name, ref)
			}
		}
	}
	if rendered != 2 {
		t.Errorf("expected both playbooks to be listed, rendered %d", rendered)
	}
}

func TestPlaybooks_SkippedWhenToolHidden(t *testing.T) {
	cfg, err := config.Parse([]byte(`
server:
  ignored_tools: [bitbucket_repos]
`))
	if err != nil {
		t.Fatal(err)
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0.0.1"}, nil)
	prompts.Register(server, registerAllTools(server, cfg, nil))

	for prompt, err := range connect(t, server).Prompts(context.Background(), nil) {
		if err != nil {
			t.Fatalf("listing prompts: %v", err)
		}
		t.Errorf("prompt %s should not be listed while bitbucket_repos is hidden", prompt.Name)
	}
}
