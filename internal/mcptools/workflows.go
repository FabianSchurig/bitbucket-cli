package mcptools

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/config"
	"github.com/FabianSchurig/bitbucket-cli/internal/workflow"
)

// Workflow tool arguments.
const (
	wfWorkspace = "workspace"
	wfRepoSlug  = "repo_slug"
	wfPR        = "pull_request_id"
	wfBranch    = "branch"
)

// WorkflowTools returns the workflows of e that policy exposes as tools in
// mode, sorted by name. A workflow is a tool when it is exposed as one, its
// name is in neither ignored_tools nor exclude_tools, and policy exposes
// every operation it calls (in any mode), so read_only, toolsets, hidden
// groups and tiers and allowed_methods apply to it as they apply to its
// operations. A nil e has no workflows.
func WorkflowTools(e *workflow.Engine, cat *catalog.Catalog, policy *config.Config, mode Mode) ([]workflow.Spec, error) {
	if e == nil {
		return nil, nil
	}
	if _, err := tools(cat, policy, mode, workflowNames(e)); err != nil {
		return nil, err
	}
	exposed := map[string]bool{}
	for _, g := range cat.Groups {
		ops, err := allowedOperations(g, policy)
		if err != nil {
			return nil, err
		}
		for _, op := range ops {
			exposed[op.OperationID] = true
		}
	}
	var specs []workflow.Spec
	for _, s := range e.List() {
		if !s.Exposes(workflow.ExposeTool) || policy.IsToolIgnored(s.Name) || slices.Contains(policy.Server.ExcludeTools, s.Name) {
			continue
		}
		if strings.HasPrefix(s.Name, ToolName("")) {
			return nil, fmt.Errorf("workflow %s: names starting with %q are reserved for Bitbucket API tools", s.Name, ToolName(""))
		}
		if allExposed(s.Ops, exposed) {
			specs = append(specs, s)
		}
	}
	return specs, nil
}

func workflowNames(e *workflow.Engine) []string {
	if e == nil {
		return nil
	}
	var names []string
	for _, s := range e.List() {
		names = append(names, s.Name)
	}
	return names
}

func allExposed(ops []catalog.Operation, exposed map[string]bool) bool {
	for _, op := range ops {
		if !exposed[op.ID] {
			return false
		}
	}
	return true
}

func workflowTool(s workflow.Spec) *mcp.Tool {
	properties := map[string]any{
		cursorKey: map[string]any{
			"type":        "string",
			"description": "The cursor from a truncated result's '# showing …' line, to fetch the next items.",
		},
	}
	desc := s.Description
	if s.Target == workflow.TargetPR || s.Target == workflow.TargetRepo {
		properties[wfWorkspace] = map[string]any{"type": "string", "description": "Workspace (default: from the git remote)."}
		properties[wfRepoSlug] = map[string]any{"type": "string", "description": "Repository slug (default: from the git remote)."}
		properties[wfBranch] = map[string]any{"type": "string", "description": "Branch (default: the checked-out branch)."}
	}
	switch s.Target {
	case workflow.TargetPR:
		properties[wfPR] = map[string]any{"type": "integer", "description": "Pull request ID (default: the open pull request of branch)."}
		desc += "\n\nInfers workspace, repo_slug and the pull request (the open pull request of the checked-out branch) from the git checkout bb-mcp runs in; pass them to override. Several open pull requests for the branch are an error that lists them."
	case workflow.TargetRepo:
		desc += "\n\nInfers workspace and repo_slug from the git checkout bb-mcp runs in; pass them to override."
	}
	desc += fmt.Sprintf(" Returns at most about %d tokens; text written by users is quoted.", s.Tokens)
	return &mcp.Tool{
		Name:        s.Name,
		Description: desc,
		Annotations: tierAnnotations(s.Tier, workflowOperations(s.Ops)),
		InputSchema: mustMarshal(map[string]any{
			"type":       "object",
			"properties": properties,
		}),
	}
}

func workflowOperations(ops []catalog.Operation) []OperationDef {
	defs := make([]OperationDef, len(ops))
	for i, op := range ops {
		defs[i] = OperationDef{OperationID: op.ID, Method: op.Method, Tier: op.Tier}
	}
	return defs
}

func workflowHandler(e *workflow.Engine, name string) mcp.ToolHandler {
	return recoverToolPanics(func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, err := parseToolArgs(req)
		if err != nil {
			return errResult(fmt.Sprintf("invalid arguments: %v", err)), nil
		}
		in, err := workflowArgs(args)
		if err != nil {
			return errResult(err.Error()), nil
		}
		res, err := e.Run(ctx, name, in)
		if err != nil {
			return errResult(err.Error()), nil
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: res.Text}}}, nil
	})
}

func workflowArgs(args map[string]any) (workflow.Args, error) {
	var in workflow.Args
	str := func(key string) (string, error) {
		v, ok := presentArg(args, key)
		if !ok {
			return "", nil
		}
		s, isString := v.(string)
		if !isString {
			return "", fmt.Errorf("invalid %s: expected a string, got %T", key, v)
		}
		return s, nil
	}
	var err error
	if in.Workspace, err = str(wfWorkspace); err != nil {
		return in, err
	}
	if in.RepoSlug, err = str(wfRepoSlug); err != nil {
		return in, err
	}
	if in.Branch, err = str(wfBranch); err != nil {
		return in, err
	}
	if in.Cursor, err = str(cursorKey); err != nil {
		return in, err
	}
	if v, ok := presentArg(args, wfPR); ok {
		n, err := strconv.Atoi(fmt.Sprint(v))
		if err != nil || n < 1 {
			return in, fmt.Errorf("invalid %s: expected a positive integer, got %v", wfPR, v)
		}
		in.PullRequestID = n
	}
	return in, nil
}
