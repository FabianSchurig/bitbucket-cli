// bb-mcp is a Model Context Protocol (MCP) server for Bitbucket Cloud.
//
// It exposes all Bitbucket API operations as MCP tools, grouped by resource
// type (pull requests, repositories, pipelines, etc.). Each tool uses a
// CRUD-combined design with an "operation" parameter.
//
// An optional mcp_config.yaml file in the working directory is merged over the
// embedded default configuration and controls which tools and HTTP methods are
// exposed at runtime.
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
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/config"
	"github.com/FabianSchurig/bitbucket-cli/internal/mcptools"
	"github.com/FabianSchurig/bitbucket-cli/internal/prompts"
)

// Set via ldflags at build time (see goreleaser.yaml).
var (
	version = "dev"
)

func main() {
	transport := flag.String("transport", "stdio", "MCP transport: stdio or sse")
	addr := flag.String("addr", ":8080", "Address to listen on (SSE transport only)")
	configFile := flag.String("config", config.DefaultConfigFile, "Path to MCP configuration file")
	outputFmt := flag.String("output", "markdown", "Response format for tool results: markdown, table, json, id")
	flag.Parse()

	mcptools.Format = *outputFmt

	cfg, err := config.Load(*configFile)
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

	// Register filtered Bitbucket tool groups.
	registered := registerAllTools(server, cfg, c)

	// Register MCP prompts (playbooks) whose tools are available.
	prompts.Register(server, registered)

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

// registerAllTools registers the tool groups permitted by cfg and returns the
// names of the registered tools.
func registerAllTools(server *mcp.Server, cfg *config.Config, c *client.BBClient) []string {
	var registered []string
	for _, group := range mcptools.AllToolGroups {
		// Filter 1: Skip entirely if the tool name is ignored.
		if cfg.IsToolIgnored(group.Name) {
			continue
		}

		// Filter 2: Remove operations whose HTTP method is not allowed.
		filtered := mcptools.FilterOperations(group, cfg.IsMethodAllowed)
		if len(filtered.Operations) == 0 {
			continue
		}

		// Override: Replace description if configured.
		if override, ok := cfg.ToolOverrides[filtered.Name]; ok {
			if override.Description != "" {
				filtered.Description = override.Description
			}
			// Apply per-operation description overrides.
			for i, op := range filtered.Operations {
				if opOverride, ok := override.Operations[op.OperationID]; ok && opOverride.Description != "" {
					filtered.Operations[i].Description = opOverride.Description
				}
			}
		}

		mcptools.RegisterToolGroup(server, filtered, c)
		registered = append(registered, filtered.Name)
	}
	return registered
}
