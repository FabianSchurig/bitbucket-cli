package mcptools

import (
	"fmt"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/config"
	"github.com/FabianSchurig/bitbucket-cli/internal/view"
)

// Mode selects how catalog operations are shaped into tools.
type Mode string

// ModeGrouped exposes one tool per catalog group, named bitbucket_<group>,
// with an "operation" enum selecting the API operation.
const ModeGrouped Mode = "grouped"

// Tool is one tool of the Tool surface.
type Tool struct {
	// Def is the tool as advertised in tools/list.
	Def *mcp.Tool
	// Summary is the tool description without the generated operation list:
	// the configured override, or else the group summary.
	Summary string
	// Operations are the operations the tool executes, after policy.
	Operations []OperationDef

	group ToolGroup
}

// ToolName returns the grouped-mode tool name of a catalog group.
func ToolName(group string) string {
	return "bitbucket_" + group
}

// Tools builds the tools that policy exposes in mode, sorted by name.
// Policy decides, in order: ignored tools, allowed HTTP methods, then
// description overrides. A tool left without operations is dropped.
func Tools(cat *catalog.Catalog, policy *config.Config, mode Mode) ([]Tool, error) {
	if mode != ModeGrouped {
		return nil, fmt.Errorf("unknown tool mode %q (valid: %s)", mode, ModeGrouped)
	}
	if cat == nil || policy == nil {
		return nil, fmt.Errorf("tool surface needs a catalog and a policy")
	}
	var tools []Tool
	for _, g := range cat.Groups {
		group, summary, ok := groupedTool(g, policy)
		if !ok {
			continue
		}
		tools = append(tools, Tool{
			Def:        toolDefinition(group),
			Summary:    summary,
			Operations: group.Operations,
			group:      group,
		})
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].Def.Name < tools[j].Def.Name })
	return tools, nil
}

// groupedTool applies policy to g. ok is false when the tool is ignored or
// no operation is left.
func groupedTool(g catalog.Group, policy *config.Config) (group ToolGroup, summary string, ok bool) {
	name := ToolName(g.ID)
	if policy.IsToolIgnored(name) {
		return ToolGroup{}, "", false
	}
	override := policy.ToolOverrides[name]
	var ops []OperationDef
	for _, op := range g.Operations {
		if !policy.IsMethodAllowed(op.Method) {
			continue
		}
		def := operationDef(op)
		def.Guidance = strings.TrimSpace(override.Operations[op.ID].Description)
		ops = append(ops, def)
	}
	if len(ops) == 0 {
		return ToolGroup{}, "", false
	}
	group = ToolGroup{Name: name, Description: operationList(firstLine(g.Summary), ops), Operations: ops}
	summary = g.Summary
	if override.Description != "" {
		group.Description = override.Description
		summary = override.Description
	}
	return group, summary, true
}

// Register adds the tools that policy exposes in mode to server and returns
// their names in registration order. Every call is sent through c; a nil c
// still registers the tools, and calls then fail with an authentication error.
// Results are encoded as results says.
func Register(server *mcp.Server, cat *catalog.Catalog, policy *config.Config, mode Mode, c *client.BBClient, results ResultOptions) ([]string, error) {
	if err := results.check(); err != nil {
		return nil, err
	}
	tools, err := Tools(cat, policy, mode)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		server.AddTool(t.Def, groupHandler(t.group, c, results))
		names = append(names, t.Def.Name)
	}
	return names, nil
}

func operationDef(op catalog.Operation) OperationDef {
	params := make([]ParamDef, 0, len(op.Params))
	for _, p := range op.Params {
		params = append(params, ParamDef{Name: p.Name, In: p.In, Type: p.Type, Required: p.Required})
	}
	flat := op.FlatBodyFields()
	fields := make([]BodyFieldDef, 0, len(flat))
	for _, f := range flat {
		fields = append(fields, BodyFieldDef{Path: f.Path, Type: f.Type, Desc: f.Description})
	}
	var spec view.Spec
	if op.View != nil {
		spec = view.Spec(*op.View)
	}
	return OperationDef{
		OperationID:  op.ID,
		Method:       op.Method,
		Path:         op.Path,
		Summary:      op.Summary,
		Description:  op.Description,
		Params:       params,
		BodyFields:   fields,
		HasBody:      op.HasBody,
		BodyEnvelope: op.BodyEnvelope,
		Paginated:    op.Paginated,
		Multipart:    op.Multipart,
		View:         spec,
	}
}

func operationList(heading string, ops []OperationDef) string {
	var sb strings.Builder
	sb.WriteString(heading)
	sb.WriteString("\n\nAvailable operations:\n")
	for _, op := range ops {
		desc := op.Summary
		if desc == "" {
			desc = op.OperationID
		}
		fmt.Fprintf(&sb, "- %s: %s [%s]\n", op.OperationID, desc, op.Method)
	}
	return sb.String()
}

func firstLine(s string) string {
	if i := strings.Index(s, "\n"); i >= 0 {
		return s[:i]
	}
	return s
}
