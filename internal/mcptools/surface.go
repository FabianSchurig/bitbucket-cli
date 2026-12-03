package mcptools

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/config"
	"github.com/FabianSchurig/bitbucket-cli/internal/view"
	"github.com/FabianSchurig/bitbucket-cli/internal/workflow"
)

// Mode selects how catalog operations are shaped into tools.
type Mode string

const (
	// ModeGrouped exposes one tool per catalog group, named bitbucket_<group>,
	// with an "operation" enum selecting the API operation.
	ModeGrouped Mode = "grouped"
	// ModeTiered exposes one tool per catalog group and tier, named
	// bitbucket_<group>_<tier>, annotated for its tier and taking the request
	// body as one typed "body" object.
	ModeTiered Mode = "tiered"
	// ModeCatalog exposes a fixed set of tools that find, describe and
	// execute any operation by id, plus the primary tools of the policy.
	ModeCatalog Mode = "catalog"
)

// Tool is one tool of the Tool surface.
type Tool struct {
	// Def is the tool as advertised in tools/list.
	Def *mcp.Tool
	// Summary is the tool description without the generated operation list:
	// the configured override, or else the group summary.
	Summary string
	// Operations are the operations the tool executes, after policy.
	Operations []OperationDef
	// Tier is the tier of every operation of a tiered-mode tool; it is empty
	// in grouped mode.
	Tier catalog.Tier

	group ToolGroup
	// handler serves the tool; nil serves group.
	handler func(c *client.BBClient, results ResultOptions) mcp.ToolHandler
}

// ToolName returns the grouped-mode tool name of a catalog group.
func ToolName(group string) string {
	return "bitbucket_" + group
}

// TierToolName returns the tiered-mode tool name of a catalog group's tier.
func TierToolName(group string, tier catalog.Tier) string {
	return ToolName(group) + "_" + string(tier)
}

// ModeToolName returns the name of the tool that executes operations of
// group and tier in mode.
func ModeToolName(mode Mode, group string, tier catalog.Tier) string {
	switch mode {
	case ModeTiered:
		return TierToolName(group, tier)
	case ModeCatalog:
		return ExecuteToolName(tier)
	default:
		return ToolName(group)
	}
}

// Tools builds the tools that policy exposes in mode, sorted by name.
//
// Policy removes operations in this order of precedence: read_only (only the
// read tier is left), ignored_tools and exclude_tools, toolsets, then
// allowed_methods. Every rule only removes operations, so no later rule can
// bring back what an earlier one removed. Group-keyed settings
// (bitbucket_<group> in ignored_tools, exclude_tools and tool_overrides)
// apply to every tier of the group, and bitbucket_execute_<tier> removes the
// tier from every group. A tool left without operations is dropped.
// toolsets and exclude_tools must name groups and tools of cat, and in
// catalog mode primary_tools must name operations of cat.
func Tools(cat *catalog.Catalog, policy *config.Config, mode Mode) ([]Tool, error) {
	return tools(cat, policy, mode, nil)
}

// tools is Tools; exclude_tools may also name the workflows in workflows.
func tools(cat *catalog.Catalog, policy *config.Config, mode Mode, workflows []string) ([]Tool, error) {
	if mode != ModeGrouped && mode != ModeTiered && mode != ModeCatalog {
		return nil, fmt.Errorf("unknown tool mode %q (valid: %s, %s, %s)", mode, ModeGrouped, ModeTiered, ModeCatalog)
	}
	if cat == nil || policy == nil {
		return nil, fmt.Errorf("tool surface needs a catalog and a policy")
	}
	if err := checkPolicyNames(cat, policy, workflows); err != nil {
		return nil, err
	}
	if mode == ModeCatalog {
		return catalogTools(cat, policy)
	}
	var tools []Tool
	for _, g := range cat.Groups {
		ops, err := allowedOperations(g, policy)
		if err != nil {
			return nil, err
		}
		if len(ops) == 0 {
			continue
		}
		if mode == ModeGrouped {
			tools = append(tools, groupedTool(g, ops, policy))
			continue
		}
		for _, tier := range catalog.Tiers {
			if tierOps := operationsOfTier(ops, tier); len(tierOps) > 0 {
				tools = append(tools, tieredTool(g, tier, tierOps, policy))
			}
		}
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].Def.Name < tools[j].Def.Name })
	return tools, nil
}

// Exposure lists, per catalog group, the tiers that policy leaves
// operations in.
type Exposure map[string][]catalog.Tier

// Has reports whether policy leaves an operation of group with tier.
func (e Exposure) Has(group string, tier catalog.Tier) bool {
	return slices.Contains(e[group], tier)
}

// Exposed returns what policy exposes of cat in every mode. Catalog-mode
// tool names do not tell it: bitbucket_execute_read is listed as long as
// any group has a read operation. The names policy uses are checked by
// Tools and Register, which may know workflow names.
func Exposed(cat *catalog.Catalog, policy *config.Config) (Exposure, error) {
	e := Exposure{}
	for _, g := range cat.Groups {
		ops, err := allowedOperations(g, policy)
		if err != nil {
			return nil, err
		}
		for _, tier := range catalog.Tiers {
			if len(operationsOfTier(ops, tier)) > 0 {
				e[g.ID] = append(e[g.ID], tier)
			}
		}
	}
	return e, nil
}

func checkPolicyNames(cat *catalog.Catalog, policy *config.Config, workflows []string) error {
	groups := map[string]bool{}
	tools := map[string]bool{}
	for _, name := range workflows {
		tools[name] = true
	}
	for _, tier := range catalog.Tiers {
		tools[ExecuteToolName(tier)] = true
	}
	for _, g := range cat.Groups {
		groups[g.ID] = true
		tools[ToolName(g.ID)] = true
		for _, tier := range catalog.Tiers {
			tools[TierToolName(g.ID, tier)] = true
		}
	}
	for _, ts := range policy.Server.Toolsets {
		if !groups[ts] {
			return fmt.Errorf("server.toolsets: unknown toolset %q (valid: the group ids in docs/tools-reference.md, e.g. pr, repos)", ts)
		}
	}
	for _, name := range policy.Server.ExcludeTools {
		if !tools[name] {
			return fmt.Errorf("server.exclude_tools: unknown tool %q (valid: bitbucket_<group>, bitbucket_<group>_read|write|destructive, bitbucket_execute_read|write|destructive or a workflow name)", name)
		}
	}
	return nil
}

// allowedOperations returns the operations of g that policy exposes.
func allowedOperations(g catalog.Group, policy *config.Config) ([]OperationDef, error) {
	name := ToolName(g.ID)
	if policy.IsToolIgnored(name) || slices.Contains(policy.Server.ExcludeTools, name) {
		return nil, nil
	}
	if policy.Server.Toolsets != nil && !slices.Contains(policy.Server.Toolsets, g.ID) {
		return nil, nil
	}
	override := policy.ToolOverrides[name]
	var ops []OperationDef
	for _, op := range g.Operations {
		if !op.Tier.Valid() {
			return nil, fmt.Errorf("operation %s: invalid tier %q", op.ID, op.Tier)
		}
		if policy.Server.ReadOnly && op.Tier != catalog.TierRead {
			continue
		}
		if hidesTier(policy, TierToolName(g.ID, op.Tier)) || hidesTier(policy, ExecuteToolName(op.Tier)) {
			continue
		}
		if !policy.IsMethodAllowed(op.Method) {
			continue
		}
		def := operationDef(op)
		def.Guidance = strings.TrimSpace(override.Operations[op.ID].Description)
		ops = append(ops, def)
	}
	return ops, nil
}

func hidesTier(policy *config.Config, tool string) bool {
	return policy.IsToolIgnored(tool) || slices.Contains(policy.Server.ExcludeTools, tool)
}

func operationsOfTier(ops []OperationDef, tier catalog.Tier) []OperationDef {
	var out []OperationDef
	for _, op := range ops {
		if op.Tier == tier {
			out = append(out, op)
		}
	}
	return out
}

func groupedTool(g catalog.Group, ops []OperationDef, policy *config.Config) Tool {
	group := ToolGroup{Name: ToolName(g.ID), Description: operationList(firstLine(g.Summary), ops), Operations: ops}
	summary := g.Summary
	if override := policy.ToolOverrides[group.Name]; override.Description != "" {
		group.Description = override.Description
		summary = override.Description
	}
	return Tool{Def: toolDefinition(group), Summary: summary, Operations: ops, group: group}
}

// destructiveNote is appended to destructive tool descriptions; the tool
// name already says what the read and write tools do.
const destructiveNote = "Deletes data or cannot be undone (e.g. merge, decline); confirm with the user first."

func tieredTool(g catalog.Group, tier catalog.Tier, ops []OperationDef, policy *config.Config) Tool {
	summary := firstLine(g.Summary)
	if override := policy.ToolOverrides[ToolName(g.ID)]; override.Description != "" {
		summary = strings.TrimSpace(override.Description)
	}
	desc := summary
	if tier == catalog.TierDestructive {
		desc += "\n\n" + destructiveNote
	}
	group := ToolGroup{Name: TierToolName(g.ID, tier), Description: desc, Operations: ops}
	def := &mcp.Tool{
		Name:        group.Name,
		Description: group.Description,
		Annotations: tierAnnotations(tier, ops),
		InputSchema: mustMarshal(map[string]any{
			"type":       "object",
			"properties": tieredToolProperties(ops),
			"required":   []string{"operation"},
		}),
	}
	return Tool{Def: def, Summary: summary, Operations: ops, Tier: tier, group: group}
}

// tierAnnotations reports idempotentHint only when every operation is
// idempotent: reads, and PUT or DELETE requests.
func tierAnnotations(tier catalog.Tier, ops []OperationDef) *mcp.ToolAnnotations {
	idempotent := true
	for _, op := range ops {
		if op.Tier != catalog.TierRead && op.Method != "PUT" && op.Method != "DELETE" {
			idempotent = false
		}
	}
	a := &mcp.ToolAnnotations{IdempotentHint: idempotent}
	switch tier {
	case catalog.TierRead:
		a.ReadOnlyHint = true
	case catalog.TierWrite:
		a.DestructiveHint = new(false)
	case catalog.TierDestructive:
		a.DestructiveHint = new(true)
	}
	return a
}

// Register adds the tools that policy exposes in mode to server, then the
// workflow tools of wf (see WorkflowTools; nil for none), and returns their
// names in registration order. Every call is sent through c; a nil c still
// registers the tools, and calls then fail with an authentication error.
// Results are encoded as results says; workflows render their own output.
func Register(server *mcp.Server, cat *catalog.Catalog, policy *config.Config, mode Mode, c *client.BBClient, results ResultOptions, wf *workflow.Engine) ([]string, error) {
	if err := results.check(); err != nil {
		return nil, err
	}
	tools, err := tools(cat, policy, mode, workflowNames(wf))
	if err != nil {
		return nil, err
	}
	specs, err := WorkflowTools(wf, cat, policy, mode)
	if err != nil {
		return nil, err
	}
	for _, s := range specs {
		if s.Name == prDiffChunkWorkflow {
			results.prDiffChunkTool = true
			break
		}
	}
	names := make([]string, 0, len(tools)+len(specs))
	for _, t := range tools {
		if t.handler != nil {
			server.AddTool(t.Def, t.handler(c, results))
		} else {
			server.AddTool(t.Def, groupHandler(t.group, c, results))
		}
		names = append(names, t.Def.Name)
	}
	for _, s := range specs {
		server.AddTool(workflowTool(s), workflowHandler(wf, s))
		names = append(names, s.Name)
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
		Tier:         op.Tier,
		Params:       params,
		BodyFields:   fields,
		Body:         op.Body,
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
