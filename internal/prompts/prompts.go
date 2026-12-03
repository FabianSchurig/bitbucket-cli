// Package prompts provides MCP prompt handlers (playbooks) for the Bitbucket
// MCP server. Playbooks are embedded markdown files that give LLMs step-by-step
// instructions for common workflows.
//
// Playbooks reference MCP tools through the "tool" template function, which
// resolves a key declared in the playbook's Tools map to the tool that holds
// that group and tier in the server's tool mode, so rendered prompts never
// name a tool that does not exist.
package prompts

import (
	"bytes"
	"context"
	"embed"
	"fmt"
	"slices"
	"text/template"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/mcptools"
)

//go:embed playbooks/*.md
var playbooks embed.FS

// playbook defines a single MCP prompt backed by an embedded markdown file.
type playbook struct {
	Name        string
	Description string
	File        string             // path within the embedded FS
	Tools       map[string]toolRef // template key → tool
}

// toolRef names the operations a playbook calls through one template key.
type toolRef struct {
	Group string
	Tier  catalog.Tier
}

var prTools = map[string]toolRef{
	"pr":       {"pr", catalog.TierRead},
	"pr_write": {"pr", catalog.TierWrite},
	"repos":    {"repos", catalog.TierRead},
}

var allPlaybooks = []playbook{
	{
		Name:        "bitbucket_pr_reviewer",
		Description: "A step-by-step guide to reviewing a pull request on Bitbucket (integrates with /review skill).",
		File:        "playbooks/pr_reviewer.md",
		Tools:       prTools,
	},
	{
		Name:        "bitbucket_comments_griller",
		Description: "Retrieve all unresolved comments on a Pull Request and run a /grill-with-docs session to resolve them.",
		File:        "playbooks/comments_griller.md",
		Tools:       prTools,
	},
}

var promptArgs = []*mcp.PromptArgument{
	{
		Name:        "pull_request_id",
		Description: "The ID of the pull request on Bitbucket.",
		Required:    true,
	},
	{
		Name:        "workspace",
		Description: "The Bitbucket workspace name. If omitted, it will be derived from git remote or local context.",
		Required:    false,
	},
	{
		Name:        "repo_slug",
		Description: "The repository slug. If omitted, it will be derived from git remote or local context.",
		Required:    false,
	},
}

// Register adds the playbook prompts to the MCP server. A playbook is skipped
// unless every tool it references in mode is in registeredTools and exposure
// has operations of every group and tier it uses.
func Register(server *mcp.Server, registeredTools []string, mode mcptools.Mode, exposure mcptools.Exposure) {
	for _, pb := range allPlaybooks {
		if !pb.toolsAvailable(registeredTools, mode, exposure) {
			continue
		}
		server.AddPrompt(&mcp.Prompt{
			Name:        pb.Name,
			Description: pb.Description,
			Arguments:   promptArgs,
		}, promptHandler(pb, mode))
	}
}

func (pb playbook) toolsAvailable(registeredTools []string, mode mcptools.Mode, exposure mcptools.Exposure) bool {
	for _, ref := range pb.Tools {
		if !exposure.Has(ref.Group, ref.Tier) || !slices.Contains(registeredTools, mcptools.ModeToolName(mode, ref.Group, ref.Tier)) {
			return false
		}
	}
	return true
}

func (pb playbook) toolName(mode mcptools.Mode) func(key string) (string, error) {
	return func(key string) (string, error) {
		ref, ok := pb.Tools[key]
		if !ok {
			return "", fmt.Errorf("playbook %s references undeclared tool %q", pb.Name, key)
		}
		return mcptools.ModeToolName(mode, ref.Group, ref.Tier), nil
	}
}

func promptHandler(pb playbook, mode mcptools.Mode) mcp.PromptHandler {
	return func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		data, err := playbooks.ReadFile(pb.File)
		if err != nil {
			return nil, err
		}

		tmpl, err := template.New(pb.Name).
			Funcs(template.FuncMap{"tool": pb.toolName(mode)}).
			Parse(string(data))
		if err != nil {
			return nil, err
		}

		var args map[string]string
		if req.Params != nil {
			args = req.Params.Arguments
		}

		var buf bytes.Buffer
		err = tmpl.Execute(&buf, args)
		if err != nil {
			return nil, err
		}

		return &mcp.GetPromptResult{
			Description: pb.Description,
			Messages: []*mcp.PromptMessage{
				{
					Role:    "user",
					Content: &mcp.TextContent{Text: buf.String()},
				},
			},
		}, nil
	}
}
