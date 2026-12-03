package mcptools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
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
	wfConfirm   = "confirm"
)

// WorkflowTools returns the workflows of e that policy exposes as tools in
// mode, sorted by name. A workflow is a tool when it is exposed as one, its
// name is in neither ignored_tools nor exclude_tools, policy allows its tier
// (read_only hides write/destructive; destructive requires
// server.allow_destructive_workflows: true), and policy exposes every
// operation it calls (in any mode). A nil e has no workflows.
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
		if policy.Server.ReadOnly && s.Tier != catalog.TierRead {
			continue
		}
		if s.Tier == catalog.TierDestructive && !policy.Server.AllowDestructiveWorkflows {
			continue
		}
		if hidesTier(policy, ExecuteToolName(s.Tier)) {
			continue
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
	properties := map[string]any{}
	if s.Tier == catalog.TierRead {
		properties[cursorKey] = map[string]any{
			"type":        "string",
			"description": "The cursor from a previous result's '# showing …' or '# more follows …' line, to continue.",
		}
	}
	desc := s.Description
	if s.Target == workflow.TargetPR || s.Target == workflow.TargetRepo {
		properties[wfWorkspace] = map[string]any{"type": "string", "description": "Workspace (default: from the git remote)."}
		properties[wfRepoSlug] = map[string]any{"type": "string", "description": "Repository slug (default: from the git remote)."}
		properties[wfBranch] = map[string]any{"type": "string", "description": "Branch (default: the checked-out branch)."}
	}
	var required []string
	for _, in := range s.Inputs {
		properties[in.Name] = map[string]any{
			"type":        in.Type,
			"description": in.Description,
		}
		if in.Required {
			required = append(required, in.Name)
		}
	}
	if s.Tier != catalog.TierRead {
		properties[wfConfirm] = map[string]any{
			"type":        "string",
			"description": "Confirmation token from a previous call's plan; pass it with the same arguments after the user approves the plan.",
		}
	}
	switch s.Target {
	case workflow.TargetPR:
		properties[wfPR] = map[string]any{"type": "integer", "description": "Pull request ID (default: the open pull request of branch)."}
		desc += "\n\nInfers workspace, repo_slug and the pull request (the open pull request of the checked-out branch) from the git checkout bb-mcp runs in; pass them to override. Several open pull requests for the branch are an error that lists them."
	case workflow.TargetRepo:
		desc += "\n\nInfers workspace and repo_slug from the git checkout bb-mcp runs in; pass them to override."
	}
	switch s.Tier {
	case catalog.TierRead:
		desc += fmt.Sprintf("\n\nTier: %s. Returns at most about %d tokens; text written by users is quoted.", s.Tier, s.Tokens)
	case catalog.TierWrite:
		desc += fmt.Sprintf("\n\nTier: %s — modifies git or Bitbucket state; requires confirmation (first call returns a plan without side effects). Returns at most about %d tokens; text written by users is quoted.", s.Tier, s.Tokens)
	case catalog.TierDestructive:
		desc += fmt.Sprintf("\n\nTier: %s — deletes data or cannot be undone; requires confirmation (first call returns a plan without side effects). Returns at most about %d tokens; text written by users is quoted.", s.Tier, s.Tokens)
	}
	schema := map[string]any{
		"type":                 "object",
		"properties":           properties,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return &mcp.Tool{
		Name:        s.Name,
		Description: desc,
		Annotations: workflowAnnotations(s),
		InputSchema: mustMarshal(schema),
	}
}

func workflowAnnotations(s workflow.Spec) *mcp.ToolAnnotations {
	a := tierAnnotations(s.Tier, workflowOperations(s.Ops))
	if s.Tier != catalog.TierRead {
		for _, st := range s.Steps {
			if st.Tier != catalog.TierRead && len(st.Ops) == 0 {
				a.IdempotentHint = false
			}
		}
	}
	return a
}

func workflowOperations(ops []catalog.Operation) []OperationDef {
	defs := make([]OperationDef, len(ops))
	for i, op := range ops {
		defs[i] = OperationDef{OperationID: op.ID, Method: op.Method, Tier: op.Tier}
	}
	return defs
}

func workflowHandler(e *workflow.Engine, spec workflow.Spec) mcp.ToolHandler {
	return recoverToolPanics(func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, err := parseToolArgs(req)
		if err != nil {
			return errResult(fmt.Sprintf("invalid arguments: %v", err)), nil
		}
		in, explicitConfirm, err := workflowArgs(args, spec)
		if err != nil {
			return errResult(err.Error()), nil
		}
		if req != nil && req.Params != nil && len(req.Params.InputResponses) > 0 {
			elicit, ok := req.Params.InputResponses[wfConfirm].(*mcp.ElicitResult)
			if !ok || elicit.Action != "accept" || !confirmAccepted(elicit.Content) {
				return &mcp.CallToolResult{
					Content: []mcp.Content{&mcp.TextContent{Text: "Cancelled: confirmation declined; no changes were made."}},
				}, nil
			}
			in.Confirm = req.Params.RequestState
		}
		res, err := e.Run(ctx, spec.Name, in)
		if err != nil {
			return errResult(err.Error()), nil
		}
		if res.Plan != nil {
			if !explicitConfirm && clientSupportsFormElicitation(req) {
				return &mcp.CallToolResult{
					InputRequests: mcp.InputRequestMap{
						wfConfirm: &mcp.ElicitParams{
							Mode:    "form",
							Message: res.Plan.Format(res.Target, false),
							RequestedSchema: map[string]any{
								"type": "object",
								"properties": map[string]any{
									wfConfirm: map[string]any{
										"type":        "boolean",
										"title":       "Confirm planned actions",
										"description": "Confirm that you want to execute the planned actions above.",
									},
								},
								"required": []string{wfConfirm},
							},
						},
					},
					RequestState: res.Plan.Token,
				}, nil
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: res.Text}}}, nil
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: res.Text}}}, nil
	})
}

func clientSupportsFormElicitation(req *mcp.CallToolRequest) bool {
	if req == nil {
		return false
	}
	caps := req.ClientCapabilities()
	if caps == nil || caps.Elicitation == nil {
		return false
	}
	return caps.Elicitation.Form != nil || caps.Elicitation.URL == nil
}

func confirmAccepted(content map[string]any) bool {
	if len(content) == 0 {
		return false
	}
	v, ok := content[wfConfirm]
	if !ok {
		return false
	}
	b, ok := v.(bool)
	return ok && b
}

func workflowArgs(args map[string]any, s workflow.Spec) (workflow.Args, bool, error) {
	allowed := map[string]bool{}
	if s.Tier == catalog.TierRead {
		allowed[cursorKey] = true
	} else {
		allowed[wfConfirm] = true
	}
	if s.Target == workflow.TargetPR || s.Target == workflow.TargetRepo {
		allowed[wfWorkspace] = true
		allowed[wfRepoSlug] = true
		allowed[wfBranch] = true
	}
	if s.Target == workflow.TargetPR {
		allowed[wfPR] = true
	}
	for _, spec := range s.Inputs {
		allowed[spec.Name] = true
	}

	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if allowed[k] {
			continue
		}
		if v, ok := args[k]; !ok || v == nil {
			continue
		}
		valid := make([]string, 0, len(allowed))
		for a := range allowed {
			valid = append(valid, a)
		}
		sort.Strings(valid)
		return workflow.Args{}, false, fmt.Errorf("unknown argument %q (valid: %s)", k, strings.Join(valid, ", "))
	}

	var in workflow.Args
	str := func(key string) (string, error) {
		v, ok := presentArg(args, key)
		if !ok {
			return "", nil
		}
		sv, isString := v.(string)
		if !isString {
			return "", fmt.Errorf("invalid %s: expected a string, got %T", key, v)
		}
		return sv, nil
	}
	var err error
	if in.Workspace, err = str(wfWorkspace); err != nil {
		return in, false, err
	}
	if in.RepoSlug, err = str(wfRepoSlug); err != nil {
		return in, false, err
	}
	if in.Branch, err = str(wfBranch); err != nil {
		return in, false, err
	}
	if s.Tier == catalog.TierRead {
		if in.Cursor, err = str(cursorKey); err != nil {
			return in, false, err
		}
	}
	explicitConfirm := false
	if s.Tier != catalog.TierRead {
		if _, ok := presentArg(args, wfConfirm); ok {
			explicitConfirm = true
			if in.Confirm, err = str(wfConfirm); err != nil {
				return in, false, err
			}
		}
	}
	if v, ok := presentArg(args, wfPR); ok {
		n, err := parseIntArg(v)
		if err != nil || n < 1 {
			return in, false, fmt.Errorf("invalid %s: expected a positive integer, got %v", wfPR, v)
		}
		in.PullRequestID = n
	}
	for _, spec := range s.Inputs {
		v, ok := args[spec.Name]
		if !ok || v == nil {
			continue
		}
		if in.Inputs == nil {
			in.Inputs = map[string]any{}
		}
		switch spec.Type {
		case workflow.InputString:
			sv, isString := v.(string)
			if !isString {
				return in, false, fmt.Errorf("invalid %s: expected a string, got %T", spec.Name, v)
			}
			in.Inputs[spec.Name] = sv
		case workflow.InputInteger:
			if sv, isString := v.(string); isString && sv == "" {
				continue
			}
			n, err := parseIntArg(v)
			if err != nil {
				return in, false, fmt.Errorf("invalid %s: expected an integer, got %v", spec.Name, v)
			}
			in.Inputs[spec.Name] = n
		case workflow.InputBoolean:
			switch b := v.(type) {
			case bool:
				in.Inputs[spec.Name] = b
			case string:
				if b == "" {
					continue
				}
				parsed, err := strconv.ParseBool(b)
				if err != nil {
					return in, false, fmt.Errorf("invalid %s: expected a boolean, got %v", spec.Name, v)
				}
				in.Inputs[spec.Name] = parsed
			default:
				return in, false, fmt.Errorf("invalid %s: expected a boolean, got %T", spec.Name, v)
			}
		default:
			return in, false, fmt.Errorf("invalid %s: unsupported input type %q", spec.Name, spec.Type)
		}
	}
	return in, explicitConfirm, nil
}

func parseIntArg(v any) (int, error) {
	switch v.(type) {
	case string, int, int64, float64, json.Number:
		return strconv.Atoi(fmt.Sprint(v))
	default:
		return 0, fmt.Errorf("not an integer")
	}
}
