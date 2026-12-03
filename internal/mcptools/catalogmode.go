package mcptools

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/config"
	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
)

// Catalog-mode tool names.
const (
	DiscoverToolName = "bitbucket_discover"
	DescribeToolName = "bitbucket_describe"
)

// Catalog-mode tool arguments.
const (
	queryKey  = "query"
	groupKey  = "group"
	inputsKey = "inputs"
)

const (
	discoverResults = 5
	suggestions     = 3
	// discoverBodyFields bounds the body fields a discover hit lists.
	discoverBodyFields = 12
	// describeDescription bounds the API description describe returns.
	describeDescription = 2000
)

// ExecuteToolName returns the catalog-mode tool that executes operations of
// tier.
func ExecuteToolName(tier catalog.Tier) string {
	return "bitbucket_execute_" + string(tier)
}

// PrimaryToolName returns the catalog-mode name of the dedicated tool of a
// primary operation.
func PrimaryToolName(operationID string) string {
	return "bitbucket_" + operationID
}

// catalogIndex holds the operations that policy exposes in catalog mode.
// Every tool call looks its operation up here, so an operation policy
// removed cannot be executed, whatever id a client sends.
type catalogIndex struct {
	entries []*catalogEntry
	byID    map[string]*catalogEntry
	groups  []string
	search  *searchIndex
}

func newCatalogIndex(cat *catalog.Catalog, policy *config.Config) (*catalogIndex, error) {
	ix := &catalogIndex{byID: map[string]*catalogEntry{}}
	for _, g := range cat.Groups {
		ops, err := allowedOperations(g, policy)
		if err != nil {
			return nil, err
		}
		if len(ops) > 0 {
			ix.groups = append(ix.groups, g.ID)
		}
		for _, op := range ops {
			if e, ok := ix.byID[op.OperationID]; ok {
				e.groups = append(e.groups, g.ID)
				if e.op.Guidance == "" {
					e.op.Guidance = op.Guidance
				}
				continue
			}
			e := &catalogEntry{op: op, groups: []string{g.ID}}
			ix.byID[op.OperationID] = e
			ix.entries = append(ix.entries, e)
		}
	}
	ix.search = newSearchIndex(ix.entries)
	return ix, nil
}

func (ix *catalogIndex) operations(tier catalog.Tier) []OperationDef {
	var ops []OperationDef
	for _, e := range ix.entries {
		if tier == "" || e.op.Tier == tier {
			ops = append(ops, e.op)
		}
	}
	return ops
}

// catalogTools builds the catalog-mode surface: discover, describe, one
// execute tool per tier that has operations, and the primary tools.
func catalogTools(cat *catalog.Catalog, policy *config.Config) ([]Tool, error) {
	if err := checkPrimaryTools(cat, policy); err != nil {
		return nil, err
	}
	ix, err := newCatalogIndex(cat, policy)
	if err != nil {
		return nil, err
	}
	if len(ix.entries) == 0 {
		return nil, nil
	}
	tools := []Tool{ix.discoverTool(), ix.describeTool()}
	for _, tier := range catalog.Tiers {
		if ops := ix.operations(tier); len(ops) > 0 {
			tools = append(tools, ix.executeTool(tier, ops))
		}
	}
	for _, id := range policy.Server.PrimaryTools {
		if e, ok := ix.byID[id]; ok {
			tools = append(tools, primaryTool(e.op))
		}
	}
	seen := map[string]bool{}
	for _, t := range tools {
		if seen[t.Def.Name] {
			return nil, fmt.Errorf("server.primary_tools: tool %s is listed twice", t.Def.Name)
		}
		seen[t.Def.Name] = true
	}
	slices.SortFunc(tools, func(a, b Tool) int { return strings.Compare(a.Def.Name, b.Def.Name) })
	return tools, nil
}

func checkPrimaryTools(cat *catalog.Catalog, policy *config.Config) error {
	var ids []string
	for _, g := range cat.Groups {
		for _, op := range g.Operations {
			ids = append(ids, op.ID)
		}
	}
	for _, id := range policy.Server.PrimaryTools {
		if !slices.Contains(ids, id) {
			return fmt.Errorf("server.primary_tools: unknown operation %q (closest: %s)", id, strings.Join(closestIDs(id, ids, suggestions), ", "))
		}
	}
	return nil
}

func (ix *catalogIndex) discoverTool() Tool {
	desc := "Find Bitbucket API operations (pull requests, repositories, pipelines, branches, commits, …) by what you want to do, " +
		`e.g. "list pull request comments". Returns the 5 best operation ids with their inputs and the tool that runs each.`
	def := &mcp.Tool{
		Name:        DiscoverToolName,
		Description: desc,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
		InputSchema: mustMarshal(map[string]any{
			"type": "object",
			"properties": map[string]any{
				queryKey: map[string]any{"type": "string"},
				groupKey: map[string]any{"type": "string", "enum": ix.groups, "description": "Only search this area."},
			},
			"required": []string{queryKey},
		}),
	}
	return Tool{Def: def, Summary: desc, Operations: ix.operations(""), handler: func(*client.BBClient, ResultOptions) mcp.ToolHandler {
		return recoverToolPanics(ix.discover)
	}}
}

func (ix *catalogIndex) describeTool() Tool {
	desc := "Show an operation's inputs, request body schema, guidance and API description."
	def := &mcp.Tool{
		Name:        DescribeToolName,
		Description: desc,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
		InputSchema: mustMarshal(map[string]any{
			"type":       "object",
			"properties": map[string]any{"operation": map[string]any{"type": "string"}},
			"required":   []string{"operation"},
		}),
	}
	return Tool{Def: def, Summary: desc, Operations: ix.operations(""), handler: func(*client.BBClient, ResultOptions) mcp.ToolHandler {
		return recoverToolPanics(ix.describe)
	}}
}

func (ix *catalogIndex) executeTool(tier catalog.Tier, ops []OperationDef) Tool {
	desc := fmt.Sprintf("Run a %s operation by id (find ids with %s).", tier, DiscoverToolName)
	if tier == catalog.TierDestructive {
		desc += " " + destructiveNote
	}
	props := map[string]any{
		"operation": map[string]any{"type": "string"},
		inputsKey: map[string]any{
			"type":        "object",
			"description": `Parameters by name; the request body as "body" (an object).`,
		},
	}
	addShortResultProperties(props, ops)
	def := &mcp.Tool{
		Name:        ExecuteToolName(tier),
		Description: desc,
		Annotations: tierAnnotations(tier, ops),
		InputSchema: mustMarshal(map[string]any{
			"type":       "object",
			"properties": props,
			"required":   []string{"operation"},
		}),
	}
	return Tool{Def: def, Summary: desc, Operations: ops, Tier: tier, handler: func(c *client.BBClient, results ResultOptions) mcp.ToolHandler {
		return recoverToolPanics(ix.executeHandler(tier, c, results))
	}}
}

// primaryTool is a tiered tool of one operation, without the operation
// argument.
func primaryTool(op OperationDef) Tool {
	props := tieredToolProperties([]OperationDef{op})
	delete(props, "operation")
	desc := opDescription(op)
	if op.Tier == catalog.TierDestructive {
		desc += "\n\n" + destructiveNote
	}
	def := &mcp.Tool{
		Name:        PrimaryToolName(op.OperationID),
		Description: desc,
		Annotations: tierAnnotations(op.Tier, []OperationDef{op}),
		InputSchema: mustMarshal(map[string]any{"type": "object", "properties": props}),
	}
	return Tool{Def: def, Summary: desc, Operations: []OperationDef{op}, Tier: op.Tier, handler: func(c *client.BBClient, results ResultOptions) mcp.ToolHandler {
		return recoverToolPanics(func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			args, err := parseToolArgs(req)
			if err != nil {
				return errResult(fmt.Sprintf("invalid arguments: %v", err)), nil
			}
			valid := inputNames(op)
			for key := range args {
				if !slices.Contains(valid, key) && !slices.Contains(resultKeys, key) {
					return errResult(unknownInputError(op, key, valid).Error()), nil
				}
			}
			return runOperation(ctx, c, results, op, args), nil
		})
	}}
}

func (ix *catalogIndex) discover(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args, err := parseToolArgs(req)
	if err != nil {
		return errResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	query, _ := args[queryKey].(string)
	if strings.TrimSpace(query) == "" {
		return errResult("missing required parameter: " + queryKey), nil
	}
	group, _ := args[groupKey].(string)
	if group != "" && !slices.Contains(ix.groups, group) {
		return errResult(fmt.Sprintf("unknown %s %q (valid: %s)", groupKey, group, strings.Join(ix.groups, ", "))), nil
	}
	hits := ix.search.search(query, group, discoverResults)
	if len(hits) == 0 {
		return textResult(fmt.Sprintf("No operation matches %q. Try other words, e.g. the resource and the action (\"list pipeline steps\").", query)), nil
	}
	var sb strings.Builder
	for i, e := range hits {
		writeDiscoverHit(&sb, i+1, e.op)
	}
	fmt.Fprintf(&sb, "* = required. Pass parameters in inputs, the request body as inputs.body; %s shows the body schema.", DescribeToolName)
	return textResult(sb.String()), nil
}

func writeDiscoverHit(sb *strings.Builder, n int, op OperationDef) {
	fmt.Fprintf(sb, "%d. %s → %s", n, op.OperationID, ExecuteToolName(op.Tier))
	if label := shortLabel(op); label != "" {
		fmt.Fprintf(sb, " — %s", label)
	}
	var inputs []string
	for _, p := range op.Params {
		if op.Paginated && (p.Name == "page" || p.Name == "pagelen") {
			continue
		}
		inputs = append(inputs, inputLabel(p.Name, p.Type, p.Required))
	}
	if op.HasBody {
		inputs = append(inputs, "body"+bodySummary(op.Body))
	}
	if op.Multipart {
		inputs = append(inputs, uploadsKey)
	}
	if len(inputs) > 0 {
		fmt.Fprintf(sb, "\n   inputs: %s", strings.Join(inputs, ", "))
	}
	sb.WriteString("\n")
}

func inputLabel(name, typ string, required bool) string {
	if required {
		name += "*"
	}
	if typ != "" && typ != "string" {
		name += ":" + typ
	}
	return name
}

// bodySummary lists the top-level body fields, required ones first.
func bodySummary(fields []catalog.BodyField) string {
	if len(fields) == 0 {
		return ""
	}
	sorted := slices.Clone(fields)
	slices.SortStableFunc(sorted, func(a, b catalog.BodyField) int {
		switch {
		case a.Required == b.Required:
			return 0
		case a.Required:
			return -1
		default:
			return 1
		}
	})
	var names []string
	for _, f := range sorted[:min(len(sorted), discoverBodyFields)] {
		typ := f.Type
		if typ == "object" || typ == "array" {
			typ = ""
		}
		names = append(names, inputLabel(f.Name, typ, f.Required))
	}
	if len(sorted) > discoverBodyFields {
		names = append(names, "…")
	}
	return "{" + strings.Join(names, ", ") + "}"
}

func (ix *catalogIndex) describe(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args, err := parseToolArgs(req)
	if err != nil {
		return errResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	e, res := ix.lookup(args)
	if res != nil {
		return res, nil
	}
	op := e.op
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s → %s\n%s %s\n", op.OperationID, ExecuteToolName(op.Tier), op.Method, op.Path)
	if op.Summary != "" {
		sb.WriteString(op.Summary + "\n")
	}
	if op.Guidance != "" {
		sb.WriteString("\n" + op.Guidance + "\n")
	}
	if d := strings.TrimSpace(op.Description); d != "" && d != op.Summary {
		if r := []rune(d); len(r) > describeDescription {
			d = string(r[:describeDescription]) + "…"
		}
		sb.WriteString("\n" + d + "\n")
	}
	sb.WriteString("\ninputs (* = required):\n")
	for _, p := range op.Params {
		fmt.Fprintf(&sb, "- %s (%s, %s)\n", inputLabel(p.Name, "", p.Required), p.Type, p.In)
	}
	if op.HasBody {
		if len(op.Body) == 0 {
			sb.WriteString("- body: JSON request body\n")
		} else {
			sb.WriteString("- body (object):\n")
			writeBodyFields(&sb, op.Body, "  ")
		}
	}
	if op.Multipart {
		fmt.Fprintf(&sb, "- %s (object): repository path → file text content\n", uploadsKey)
	}
	if op.Paginated {
		fmt.Fprintf(&sb, "\nReturns a list: pass %s (1-%d, default %d) next to inputs, and the %s from a truncated result to continue.\n", limitKey, MaxLimit, DefaultLimit, cursorKey)
	}
	if len(op.View.Concise) > 0 {
		fmt.Fprintf(&sb, "\nview concise: %s\n", strings.Join(op.View.Concise, ", "))
	}
	return textResult(sb.String()), nil
}

func writeBodyFields(sb *strings.Builder, fields []catalog.BodyField, indent string) {
	for _, f := range fields {
		typ := f.Type
		if typ == "array" && len(f.Fields) > 0 {
			typ = "array of objects"
		}
		fmt.Fprintf(sb, "%s- %s (%s", indent, inputLabel(f.Name, "", f.Required), typ)
		if len(f.Enum) > 0 {
			fmt.Fprintf(sb, ", one of: %s", strings.Join(f.Enum, ", "))
		}
		sb.WriteString(")")
		if d := strings.TrimSpace(f.Description); d != "" {
			sb.WriteString(": " + strings.Join(strings.Fields(d), " "))
		}
		sb.WriteString("\n")
		writeBodyFields(sb, f.Fields, indent+"  ")
	}
}

// lookup finds the operation named by the operation argument among the
// operations policy exposes.
func (ix *catalogIndex) lookup(args map[string]any) (*catalogEntry, *mcp.CallToolResult) {
	id, _ := args["operation"].(string)
	if id == "" {
		return nil, errResult("missing required parameter: operation")
	}
	e, ok := ix.byID[id]
	if !ok {
		msg := fmt.Sprintf("unknown operation: %s", id)
		if s := ix.search.suggest(id, suggestions); len(s) > 0 {
			msg += fmt.Sprintf(" (closest: %s)", strings.Join(s, ", "))
		}
		return nil, errResult(msg + "; find operations with " + DiscoverToolName)
	}
	return e, nil
}

func (ix *catalogIndex) executeHandler(tier catalog.Tier, c *client.BBClient, results ResultOptions) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, err := parseToolArgs(req)
		if err != nil {
			return errResult(fmt.Sprintf("invalid arguments: %v", err)), nil
		}
		e, res := ix.lookup(args)
		if res != nil {
			return res, nil
		}
		if e.op.Tier != tier {
			return errResult(fmt.Sprintf("operation %s is a %s operation; call %s instead of %s",
				e.op.OperationID, e.op.Tier, ExecuteToolName(e.op.Tier), ExecuteToolName(tier))), nil
		}
		callArgs, err := executeArgs(args, e.op)
		if err != nil {
			return errResult(err.Error()), nil
		}
		return runOperation(ctx, c, results, e.op, callArgs), nil
	}
}

// resultKeys are the execute arguments that sit next to inputs.
var resultKeys = []string{limitKey, cursorKey, viewKey, fieldsKey}

// executeArgs flattens inputs and the result arguments into the argument
// map runOperation takes, rejecting names op does not accept so that a typo
// is not silently dropped.
func executeArgs(args map[string]any, op OperationDef) (map[string]any, error) {
	for key := range args {
		if key != "operation" && key != inputsKey && !slices.Contains(resultKeys, key) {
			return nil, fmt.Errorf("unexpected argument %q: pass operation parameters inside %s", key, inputsKey)
		}
	}
	inputs, err := inputsArg(args[inputsKey])
	if err != nil {
		return nil, err
	}
	valid := inputNames(op)
	out := make(map[string]any, len(inputs)+len(resultKeys))
	for key, v := range inputs {
		if !slices.Contains(valid, key) {
			if slices.Contains(resultKeys, key) {
				return nil, fmt.Errorf("pass %s next to %s, not inside it", key, inputsKey)
			}
			return nil, unknownInputError(op, key, valid)
		}
		out[key] = v
	}
	for _, key := range resultKeys {
		if v, ok := args[key]; ok {
			out[key] = v
		}
	}
	return out, nil
}

func unknownInputError(op OperationDef, key string, valid []string) error {
	return fmt.Errorf("operation %s has no input %q (valid: %s)", op.OperationID, key, strings.Join(valid, ", "))
}

// inputsArg accepts inputs as an object or as a JSON object in a string,
// which some clients send for untyped object arguments.
func inputsArg(v any) (map[string]any, error) {
	switch t := v.(type) {
	case nil:
		return nil, nil
	case map[string]any:
		return t, nil
	case string:
		if strings.TrimSpace(t) == "" {
			return nil, nil
		}
		var m map[string]any
		if err := handlers.UnmarshalUseNumber([]byte(t), &m); err != nil {
			return nil, fmt.Errorf("invalid %s: expected an object: %w", inputsKey, err)
		}
		return m, nil
	default:
		return nil, fmt.Errorf("invalid %s: expected an object, got %T", inputsKey, v)
	}
}

func inputNames(op OperationDef) []string {
	var names []string
	for _, p := range op.Params {
		names = append(names, p.Name)
	}
	if op.HasBody {
		names = append(names, "body")
	}
	if op.Multipart {
		names = append(names, uploadsKey)
	}
	return names
}

func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}
