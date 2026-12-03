// bb-mcp is a Model Context Protocol (MCP) server for Bitbucket Cloud.
//
// It exposes all Bitbucket API operations as MCP tools, grouped by resource
// type (pull requests, repositories, pipelines, etc.). Each tool uses a
// CRUD-combined design with an "operation" parameter.
//
// An optional mcp_config.yaml file in the working directory is merged over the
// embedded default configuration and controls which tools and HTTP methods are
// exposed at runtime. Workflows (docs/workflows.md) are added as tools and
// prompts; an invalid user workflow stops the server at startup.
//
// Install:
//
//	go install github.com/FabianSchurig/bitbucket-cli/cmd/bb-mcp@latest
//
// Authentication:
//
//	API token (recommended):
//	  export BITBUCKET_USERNAME=myuser
//	  export BITBUCKET_TOKEN=<token>
//
//	Repository/workspace access token:
//	  export BITBUCKET_TOKEN=<token>
//
//	Bitbucket internal API (e.g. project-branch-restrictions):
//	  export BITBUCKET_CSRF_TOKEN=<csrftoken cookie>
//	  export BITBUCKET_CLOUD_SESSION_TOKEN=<cloud.session.token cookie>
//	  Internal endpoints (https://bitbucket.org/!api/internal/...) reject
//	  HTTP Basic Auth — both cookies above are required.
//
// Run:
//
//	bb-mcp                  # stdio transport (default, for MCP clients)
//	bb-mcp --transport sse  # SSE transport (for HTTP-based MCP clients)
//	bb-mcp --mode tiered --read-only --toolsets pr,repos
//	bb-mcp --mode catalog   # discover/describe/execute tools, ~1.6k tokens
//
// --mode, --read-only, --toolsets and --exclude-tools replace the matching
// server.* values of the configuration when they are given.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/config"
	"github.com/FabianSchurig/bitbucket-cli/internal/mcptools"
	"github.com/FabianSchurig/bitbucket-cli/internal/prompts"
	"github.com/FabianSchurig/bitbucket-cli/internal/view"
	"github.com/FabianSchurig/bitbucket-cli/internal/workflow"
)

// Set via ldflags at build time (see goreleaser.yaml).
var (
	version = "dev"
)

func main() {
	transport := flag.String("transport", "stdio", "MCP transport: stdio or sse")
	addr := flag.String("addr", ":8080", "Address to listen on (SSE transport only)")
	configFile := flag.String("config", config.DefaultConfigFile, "Path to MCP configuration file")
	outputFmt := flag.String("output", mcptools.DefaultFormat, "Response format for tool results: "+strings.Join(view.Encodings, ", "))
	mode := flag.String("mode", "", "Tool mode: grouped, tiered or catalog (default from config: grouped)")
	readOnly := flag.Bool("read-only", false, "Expose only read operations")
	toolsets := flag.String("toolsets", "", "Comma-separated groups to expose, e.g. pr,repos")
	excludeTools := flag.String("exclude-tools", "", "Comma-separated tool names to hide, e.g. bitbucket_pr_destructive")
	flag.Parse()

	cfg, err := config.Load(*configFile, flagOverrides(flag.CommandLine, *mode, *readOnly, *toolsets, *excludeTools))
	if err != nil {
		log.Fatalf("loading config: %v", err)
	}

	server := mcp.NewServer(
		&mcp.Implementation{
			Name:    "bitbucket-mcp",
			Version: version,
		},
		nil,
	)

	// One client for the server's lifetime: tool calls share its connections
	// and rate-limit cooldown. Without credentials the tools are still listed
	// and each call reports the authentication error.
	c, err := client.NewClient()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v\n", err)
	}

	defs, err := workflow.Load(workflow.DefaultSources(""))
	if err != nil {
		log.Fatalf("loading workflows: %v (check with bb-cli wf validate)", err)
	}
	engine, err := workflow.New(defs, workflow.Deps{Catalog: catalog.Default(), Policy: cfg, Client: c})
	if err != nil {
		log.Fatalf("loading workflows: %v (check with bb-cli wf validate)", err)
	}
	if err := register(server, cfg, c, mcptools.ResultOptions{Format: *outputFmt}, engine); err != nil {
		log.Fatalf("registering tools: %v", err)
	}

	ctx := context.Background()
	switch *transport {
	case "stdio":
		if err := server.Run(ctx, &mcp.StdioTransport{}); err != nil {
			log.Fatalf("MCP server error: %v", err)
		}
	case "sse":
		protectedHandler := newSSEHandler(server)
		fmt.Fprintf(os.Stderr, "MCP SSE server listening on %s\n", *addr)
		if err := http.ListenAndServe(*addr, protectedHandler); err != nil {
			log.Fatalf("HTTP server error: %v", err)
		}
	default:
		log.Fatalf("unknown transport: %s (valid: stdio, sse)", *transport)
	}
}

// register adds the tools of the Tool surface and the workflow tools of
// engine in the configured mode, then the prompts whose tools are listed.
func register(server *mcp.Server, cfg *config.Config, c *client.BBClient, results mcptools.ResultOptions, engine *workflow.Engine) error {
	mode := mcptools.Mode(cfg.Server.Mode)
	registered, err := mcptools.Register(server, catalog.Default(), cfg, mode, c, results, engine)
	if err != nil {
		return err
	}
	exposure, err := mcptools.Exposed(catalog.Default(), cfg)
	if err != nil {
		return err
	}
	prompts.Register(server, registered, mode, exposure)
	return prompts.RegisterWorkflows(server, engine.List(), registered, mode, exposure)
}

// flagOverrides returns the tool selection flags that were given on the
// command line, so that flags left out keep the configured values.
func flagOverrides(fs *flag.FlagSet, mode string, readOnly bool, toolsets, excludeTools string) config.Overrides {
	var o config.Overrides
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "mode":
			o.Mode = &mode
		case "read-only":
			o.ReadOnly = &readOnly
		case "toolsets":
			list := splitList(toolsets)
			o.Toolsets = &list
		case "exclude-tools":
			list := splitList(excludeTools)
			o.ExcludeTools = &list
		}
	})
	return o
}

func splitList(s string) []string {
	list := []string{}
	for _, item := range strings.Split(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			list = append(list, item)
		}
	}
	return list
}

// newSSEHandler creates the HTTP handler for the SSE transport with
// cross-origin protection enabled.
func newSSEHandler(server *mcp.Server) http.Handler {
	handler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return server
	}, nil)
	// Wrap with cross-origin protection to guard against CSRF/DNS rebinding
	// attacks. This is required since go-sdk v1.6.0 no longer enables origin
	// verification by default when CrossOriginProtection is nil.
	protection := http.NewCrossOriginProtection()
	return protection.Handler(handler)
}
