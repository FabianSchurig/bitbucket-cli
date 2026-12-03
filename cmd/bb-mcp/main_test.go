package main

import (
	"context"
	"flag"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/config"
	"github.com/FabianSchurig/bitbucket-cli/internal/mcptools"
	"github.com/FabianSchurig/bitbucket-cli/internal/workflow"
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

// registerAll registers the tools, workflow tools and prompts bb-mcp serves
// for cfg, with the embedded workflows.
func registerAll(t *testing.T, server *mcp.Server, cfg *config.Config) {
	t.Helper()
	engine, err := workflow.New(workflow.Embedded(), workflow.Deps{Catalog: catalog.Default(), Policy: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if err := register(server, cfg, nil, mcptools.ResultOptions{}, engine); err != nil {
		t.Fatalf("register: %v", err)
	}
}

var (
	toolNamePattern         = regexp.MustCompile(`\bbitbucket_[a-z0-9_-]+`)
	workflowToolNamePattern = regexp.MustCompile("`(apply_pr_feedback|pr_review_context|get_pr_diff_chunk|triage_pr_comments)`")
)

func TestPlaybooks_ReferenceOnlyListedTools(t *testing.T) {
	for _, mode := range []string{"grouped", "tiered", "catalog"} {
		t.Run(mode, func(t *testing.T) {
			cfg, err := config.Parse([]byte("server: {mode: " + mode + "}"))
			if err != nil {
				t.Fatal(err)
			}
			checkPlaybookReferences(t, cfg)
		})
	}
}

func checkPlaybookReferences(t *testing.T, cfg *config.Config) {
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0.0.1"}, nil)
	registerAll(t, server, cfg)
	session := connect(t, server)
	tools := listedTools(t, session)

	ctx := context.Background()
	var rendered []string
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
		rendered = append(rendered, prompt.Name)
		var refs []string
		for _, msg := range result.Messages {
			text, ok := msg.Content.(*mcp.TextContent)
			if !ok {
				t.Fatalf("%s: expected TextContent, got %T", prompt.Name, msg.Content)
			}
			refs = append(refs, toolNamePattern.FindAllString(text.Text, -1)...)
			for _, m := range workflowToolNamePattern.FindAllStringSubmatch(text.Text, -1) {
				refs = append(refs, m[1])
			}
			if prompt.Name == "pr_review_context" && strings.Contains(text.Text, "getThePatchForAPullRequest") {
				t.Errorf("%s still references getThePatchForAPullRequest", prompt.Name)
			}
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
	for _, wf := range []string{"apply_pr_feedback", "get_pr_diff_chunk", "pr_review_context", "triage_pr_comments"} {
		if tools[wf] == nil {
			t.Errorf("%s is not in tools/list", wf)
		}
	}
	slices.Sort(rendered)
	if !slices.Equal(rendered, []string{"apply_pr_feedback", "pr_review_context", "triage_pr_comments"}) {
		t.Errorf("rendered prompts = %v, want [apply_pr_feedback pr_review_context triage_pr_comments]", rendered)
	}
}

func TestPrompts_SkippedWhenToolHidden(t *testing.T) {
	for name, tt := range map[string]struct {
		yaml string
		want string
	}{
		// None of the workflow prompts use repos.
		"grouped, repos ignored": {"server: {ignored_tools: [bitbucket_repos]}", "apply_pr_feedback,pr_review_context,triage_pr_comments"},
		// pr_review_context and get_pr_diff_chunk use commits (compare endpoints); triage_pr_comments and apply_pr_feedback do not.
		"grouped, commits ignored": {"server: {ignored_tools: [bitbucket_commits]}", "apply_pr_feedback,triage_pr_comments"},
		// Posting and resolving comments need bitbucket_pr_write.
		"tiered, read-only":        {"server: {mode: tiered, read_only: true}", ""},
		"catalog, pr hidden":       {"server: {mode: catalog, toolsets: [refs]}", ""},
		"catalog, read-only":       {"server: {mode: catalog, read_only: true}", ""},
		"triage tool excluded":     {"server: {exclude_tools: [triage_pr_comments]}", "apply_pr_feedback,pr_review_context"},
		"apply feedback excluded":  {"server: {exclude_tools: [apply_pr_feedback]}", "pr_review_context,triage_pr_comments"},
		"diff chunk tool excluded": {"server: {exclude_tools: [get_pr_diff_chunk]}", "apply_pr_feedback,triage_pr_comments"},
		"pull requests ignored":    {"server: {ignored_tools: [bitbucket_pr]}", ""},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := config.Parse([]byte(tt.yaml))
			if err != nil {
				t.Fatal(err)
			}
			server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0.0.1"}, nil)
			registerAll(t, server, cfg)

			var got []string
			for prompt, err := range connect(t, server).Prompts(context.Background(), nil) {
				if err != nil {
					t.Fatalf("listing prompts: %v", err)
				}
				got = append(got, prompt.Name)
			}
			slices.Sort(got)
			if strings.Join(got, ",") != tt.want {
				t.Errorf("prompts = %v, want %q", got, tt.want)
			}
		})
	}
}

func TestFlagOverrides_OnlyGivenFlags(t *testing.T) {
	fs := flag.NewFlagSet("bb-mcp", flag.ContinueOnError)
	mode := fs.String("mode", "", "")
	readOnly := fs.Bool("read-only", false, "")
	toolsets := fs.String("toolsets", "", "")
	exclude := fs.String("exclude-tools", "", "")
	if err := fs.Parse([]string{"--read-only", "--toolsets", " pr, repos ,"}); err != nil {
		t.Fatal(err)
	}
	o := flagOverrides(fs, *mode, *readOnly, *toolsets, *exclude)
	if o.Mode != nil || o.ExcludeTools != nil {
		t.Errorf("flags that were not given must not override: %+v", o)
	}
	if o.ReadOnly == nil || !*o.ReadOnly {
		t.Error("--read-only should override read_only")
	}
	if o.Toolsets == nil || strings.Join(*o.Toolsets, ",") != "pr,repos" {
		t.Errorf("--toolsets: got %v, want [pr repos]", o.Toolsets)
	}
}
