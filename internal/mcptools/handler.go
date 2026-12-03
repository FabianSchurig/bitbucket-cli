// Package mcptools provides the MCP server tool handler for Bitbucket API operations.
//
// Each command group (pr, hooks, repos, etc.) is registered as a single MCP tool
// with an "operation" parameter that selects which API operation to execute.
// This CRUD-combined design minimizes the number of tools while exposing all
// Bitbucket API operations, matching patterns used by Terraform providers.
package mcptools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
	"github.com/FabianSchurig/bitbucket-cli/internal/operation"
	"github.com/FabianSchurig/bitbucket-cli/internal/output"
)

// uploadsKey is the tool argument holding inline file content for
// multipart operations.
const uploadsKey = "upload_files"

// Format controls the response format for MCP tool results.
// Defaults to "markdown" for LLM-friendly output.
// Valid values: markdown, table, json, id.
var Format = "markdown"

// ─── Operation metadata (shared with generators) ─────────────────────────────

// ParamDef describes a single API parameter.
type ParamDef struct {
	Name     string // API parameter name (e.g., "workspace")
	In       string // "path" or "query"
	Type     string // "string", "integer", "boolean"
	Required bool
}

// BodyFieldDef describes a flattened request body field.
type BodyFieldDef struct {
	Path string // dot-separated path (e.g., "source.branch.name")
	Type string // "string", "integer", "boolean"
	Desc string // human-readable description
}

// OperationDef holds metadata for a single Bitbucket API operation.
type OperationDef struct {
	OperationID  string
	Method       string
	Path         string
	Summary      string
	Description  string
	Params       []ParamDef
	BodyFields   []BodyFieldDef
	HasBody      bool
	BodyEnvelope string
	Paginated    bool
	Multipart    bool
}

func (op OperationDef) definition() operation.Def {
	params := make([]operation.Param, 0, len(op.Params))
	for _, p := range op.Params {
		params = append(params, operation.Param{Name: p.Name, In: p.In, Type: p.Type, Required: p.Required})
	}
	fields := make([]operation.BodyField, 0, len(op.BodyFields))
	for _, bf := range op.BodyFields {
		fields = append(fields, operation.BodyField{Path: bf.Path, Type: bf.Type})
	}
	return operation.Def{
		ID:           op.OperationID,
		Method:       op.Method,
		Path:         op.Path,
		Params:       params,
		BodyFields:   fields,
		HasBody:      op.HasBody,
		BodyEnvelope: op.BodyEnvelope,
		Paginated:    op.Paginated,
		Multipart:    op.Multipart,
	}
}

// ToolGroup holds a set of related operations registered as a single MCP tool.
type ToolGroup struct {
	Name        string
	Description string
	Operations  []OperationDef
}

// ─── Tool registration ───────────────────────────────────────────────────────

// RegisterToolGroup registers a ToolGroup as a single MCP tool on the server.
// The tool accepts an "operation" parameter to select which API operation to
// execute, plus all parameters from all operations (validated at runtime).
//
// Every call is sent through c, which the server shares across all tool
// groups so that connections and rate-limit state are reused. A nil c
// registers the tool anyway; calls then fail with an authentication error.
func RegisterToolGroup(server *mcp.Server, group ToolGroup, c *client.BBClient) {
	properties := buildToolProperties(group)

	tool := mcp.Tool{
		Name:        group.Name,
		Description: group.Description,
		InputSchema: mustMarshal(map[string]any{
			"type":       "object",
			"properties": properties,
			"required":   []string{"operation"},
		}),
	}

	// Build operation lookup for the handler.
	opMap := make(map[string]OperationDef, len(group.Operations))
	for _, op := range group.Operations {
		opMap[op.OperationID] = op
	}

	server.AddTool(&tool, recoverToolPanics(newToolHandler(opMap, c)))
}

// recoverToolPanics turns a panic in h into an error result. The SDK does not
// recover handler panics, so without this one bad call terminates the server.
func recoverToolPanics(h mcp.ToolHandler) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (res *mcp.CallToolResult, err error) {
		defer func() {
			if r := recover(); r != nil {
				opID := requestedOperation(req)
				log.Printf("panic in operation %s: %v\n%s", opID, r, debug.Stack())
				res, err = errResult(fmt.Sprintf("internal error in operation %s: %v", opID, r)), nil
			}
		}()
		return h(ctx, req)
	}
}

func requestedOperation(req *mcp.CallToolRequest) string {
	var args struct {
		Operation string `json:"operation"`
	}
	if req != nil && req.Params != nil {
		_ = json.Unmarshal(req.Params.Arguments, &args)
	}
	if args.Operation == "" {
		return "(unknown)"
	}
	return args.Operation
}

func buildToolProperties(group ToolGroup) map[string]any {
	properties := map[string]any{
		"operation": operationProperty(group.Operations),
		"body": map[string]any{
			"type":        "string",
			"description": "Raw JSON request body, only for operations that take a request body. If provided, body field parameters are ignored.",
		},
	}
	addParamProperties(properties, group.Operations)
	addBodyFieldProperties(properties, group.Operations)
	addUploadsProperty(properties, group.Operations)
	return properties
}

func addUploadsProperty(properties map[string]any, operations []OperationDef) {
	var opIDs []string
	for _, op := range operations {
		if op.Multipart {
			opIDs = append(opIDs, op.OperationID)
		}
	}
	if len(opIDs) == 0 {
		return
	}
	properties[uploadsKey] = map[string]any{
		"type":                 "object",
		"additionalProperties": map[string]any{"type": "string"},
		"description": fmt.Sprintf("Files to upload (operations: %s), as an object mapping each repository path to the file's text content, "+
			"e.g. {\"docs/README.md\": \"# Title\\n\"}.", strings.Join(opIDs, ", ")),
	}
}

func operationProperty(operations []OperationDef) map[string]any {
	opIDs := make([]any, 0, len(operations))
	opDescs := make([]string, 0, len(operations))
	for _, op := range operations {
		opIDs = append(opIDs, op.OperationID)
		opDescs = append(opDescs, fmt.Sprintf("- %s: %s [%s %s]", op.OperationID, opDescription(op), op.Method, op.Path))
	}
	return map[string]any{
		"type":        "string",
		"enum":        opIDs,
		"description": "The API operation to execute.\n\n" + strings.Join(opDescs, "\n"),
	}
}

func opDescription(op OperationDef) string {
	if op.Summary != "" {
		return op.Summary
	}
	return op.OperationID
}

func addParamProperties(properties map[string]any, operations []OperationDef) {
	for _, op := range operations {
		for _, p := range op.Params {
			addTypedProperty(properties, p.Name, p.Type, fmt.Sprintf("%s parameter", p.In))
		}
	}
}

func addBodyFieldProperties(properties map[string]any, operations []OperationDef) {
	for _, op := range operations {
		for _, bf := range op.BodyFields {
			addTypedProperty(properties, bodyFieldKey(bf.Path), bf.Type, fmt.Sprintf("Body field: %s", bodyFieldDescription(bf)))
		}
	}
}

// addTypedProperty keeps the first description for a property shared by
// several operations. When the operations declare different types, the
// property is advertised as "string", which every declaration accepts at
// runtime (params are sent as strings, body fields are coerced).
func addTypedProperty(properties map[string]any, key, oaType, desc string) {
	typ := jsonSchemaType(oaType)
	if existing, ok := properties[key].(map[string]any); ok {
		if existing["type"] != typ {
			existing["type"] = "string"
		}
		return
	}
	properties[key] = map[string]any{
		"type":        typ,
		"description": desc,
	}
}

// newToolHandler returns an MCP tool handler that dispatches to the Bitbucket API
// based on the "operation" parameter.
func newToolHandler(opMap map[string]OperationDef, c *client.BBClient) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, err := parseToolArgs(req)
		if err != nil {
			return errResult(fmt.Sprintf("invalid arguments: %v", err)), nil
		}

		op, toolResult := resolveOperation(args, opMap)
		if toolResult != nil {
			return toolResult, nil
		}

		request, err := buildRequest(args, op)
		if err != nil {
			return errResult(err.Error()), nil
		}

		if c == nil {
			return errResult(fmt.Sprintf("authentication error: %v", client.ErrNoCredentials)), nil
		}

		result, err := handlers.DispatchRaw(ctx, c, request)
		if err != nil {
			return errResult(fmt.Sprintf("API error: %v", err)), nil
		}

		return formatToolResult(result)
	}
}

func parseToolArgs(req *mcp.CallToolRequest) (map[string]any, error) {
	var args map[string]any
	if len(req.Params.Arguments) > 0 {
		if err := handlers.UnmarshalUseNumber(req.Params.Arguments, &args); err != nil {
			return nil, err
		}
	}
	if args == nil {
		args = map[string]any{}
	}
	return args, nil
}

func resolveOperation(args map[string]any, opMap map[string]OperationDef) (OperationDef, *mcp.CallToolResult) {
	opID, _ := args["operation"].(string)
	if opID == "" {
		return OperationDef{}, errResult("missing required parameter: operation")
	}
	op, ok := opMap[opID]
	if !ok {
		return OperationDef{}, errResult(fmt.Sprintf("unknown operation: %s", opID))
	}
	return op, nil
}

// buildRequest maps the tool arguments onto op. JSON null and "" count as not
// set, because clients fill unused properties of the shared tool schema with
// them.
func buildRequest(args map[string]any, op OperationDef) (handlers.Request, error) {
	in := operation.Args{Values: map[string]operation.Arg{}}
	for key := range args {
		if v, ok := presentArg(args, key); ok {
			in.Values[key] = operation.Value(v)
		}
	}
	if v, ok := presentArg(args, "body"); ok {
		in.RawBody = operation.Value(v)
	}
	if v, ok := presentArg(args, uploadsKey); ok {
		files, err := uploadFiles(v)
		if err != nil {
			return handlers.Request{}, fmt.Errorf("invalid %s: %w", uploadsKey, err)
		}
		in.Files = files
	}
	return operation.Build(op.definition(), in, operation.Options{
		BodyFieldKey: bodyFieldKey,
		InferRepo:    handlers.InferRepoContext,
	})
}

func presentArg(args map[string]any, key string) (any, bool) {
	v, ok := args[key]
	if !ok || v == nil || v == "" {
		return nil, false
	}
	return v, true
}

// uploadFiles converts {repository path: content} into upload files, sorted
// by path so the request is deterministic.
func uploadFiles(v any) ([]handlers.UploadFile, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected an object mapping repository paths to file content, got %T", v)
	}
	files := make([]handlers.UploadFile, 0, len(m))
	seen := make(map[string]string, len(m))
	for key, content := range m {
		s, ok := content.(string)
		if !ok {
			return nil, fmt.Errorf("content of %q must be a string, got %T", key, content)
		}
		repoPath := strings.TrimPrefix(key, "/")
		if repoPath == "" {
			return nil, errors.New("repository path must not be empty")
		}
		if prev, dup := seen[repoPath]; dup {
			return nil, fmt.Errorf("%q and %q name the same repository path", prev, key)
		}
		seen[repoPath] = key
		files = append(files, handlers.UploadFile{RepoPath: repoPath, Content: []byte(s)})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].RepoPath < files[j].RepoPath })
	return files, nil
}

func bodyFieldKey(path string) string {
	return "body_" + strings.ReplaceAll(path, ".", "_")
}

func bodyFieldDescription(bf BodyFieldDef) string {
	desc := bf.Desc
	if desc == "" {
		desc = bf.Path
	}
	return fmt.Sprintf("%s (use parameter name: body_%s)", desc, strings.ReplaceAll(bf.Path, ".", "_"))
}

func formatToolResult(result any) (*mcp.CallToolResult, error) {
	if result == nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "OK"}},
		}, nil
	}

	var buf strings.Builder
	if err := output.RenderToFormat(&buf, result, Format); err != nil {
		return errResult(fmt.Sprintf("failed to format response: %v", err)), nil
	}

	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: buf.String()}},
	}, nil
}

// ─── Filtering ────────────────────────────────────────────────────────────────

// FilterOperations returns a copy of the ToolGroup with only operations whose
// HTTP method passes the filter function. The description is rebuilt to reflect
// the surviving operations.
func FilterOperations(group ToolGroup, allow func(method string) bool) ToolGroup {
	var kept []OperationDef
	for _, op := range group.Operations {
		if allow(op.Method) {
			kept = append(kept, op)
		}
	}
	filtered := ToolGroup{
		Name:       group.Name,
		Operations: kept,
	}
	// Rebuild description to reflect surviving operations.
	if len(kept) > 0 {
		filtered.Description = rebuildDescription(group.Description, kept)
	}
	return filtered
}

// rebuildDescription preserves the first line of the original description and
// rebuilds the operation list from the surviving operations.
func rebuildDescription(original string, ops []OperationDef) string {
	firstLine := original
	if idx := strings.Index(original, "\n"); idx >= 0 {
		firstLine = original[:idx]
	}
	var sb strings.Builder
	sb.WriteString(firstLine)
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

// ─── Helpers ──────────────────────────────────────────────────────────────────

func jsonSchemaType(oaType string) string {
	switch oaType {
	case "integer":
		return "integer"
	case "boolean":
		return "boolean"
	default:
		return "string"
	}
}

func errResult(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: msg}},
		IsError: true,
	}
}

func mustMarshal(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
