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
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
	"github.com/FabianSchurig/bitbucket-cli/internal/operation"
	"github.com/FabianSchurig/bitbucket-cli/internal/view"
)

// uploadsKey is the tool argument holding inline file content for
// multipart operations.
const uploadsKey = "upload_files"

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
	Tier         catalog.Tier
	Params       []ParamDef
	BodyFields   []BodyFieldDef
	Body         []catalog.BodyField // nested body schema; BodyFields is its flattened form
	HasBody      bool
	BodyEnvelope string
	Paginated    bool
	Multipart    bool
	// View holds the preset fields of the response (x-bb-view).
	View view.Spec
	// Guidance is the curated description from tool_overrides.
	Guidance string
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
// Results are encoded as results says.
func RegisterToolGroup(server *mcp.Server, group ToolGroup, c *client.BBClient, results ResultOptions) {
	server.AddTool(toolDefinition(group), groupHandler(group, c, results))
}

func toolDefinition(group ToolGroup) *mcp.Tool {
	return &mcp.Tool{
		Name:        group.Name,
		Description: group.Description,
		InputSchema: mustMarshal(map[string]any{
			"type":       "object",
			"properties": buildToolProperties(group),
			"required":   []string{"operation"},
		}),
	}
}

func groupHandler(group ToolGroup, c *client.BBClient, results ResultOptions) mcp.ToolHandler {
	opMap := make(map[string]OperationDef, len(group.Operations))
	for _, op := range group.Operations {
		opMap[op.OperationID] = op
	}
	return recoverToolPanics(newToolHandler(opMap, c, results))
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
	addResultProperties(properties, group.Operations)
	return properties
}

// tieredToolProperties builds the input schema of a tiered-mode tool: short
// operation labels, typed parameters without descriptions and one typed body
// object instead of body_* fields. List operations page with limit and
// cursor only; page and pagelen are still accepted but not advertised.
func tieredToolProperties(ops []OperationDef) map[string]any {
	opIDs := make([]any, 0, len(ops))
	var labels []string
	for _, op := range ops {
		opIDs = append(opIDs, op.OperationID)
		if label := shortLabel(op); label != "" {
			labels = append(labels, "- "+op.OperationID+": "+label)
		}
	}
	operation := map[string]any{"type": "string", "enum": opIDs}
	if len(labels) > 0 {
		operation["description"] = strings.Join(labels, "\n")
	}
	properties := map[string]any{"operation": operation}
	for _, op := range ops {
		for _, p := range op.Params {
			if op.Paginated && (p.Name == "page" || p.Name == "pagelen") {
				continue
			}
			addTypedProperty(properties, p.Name, p.Type, "")
		}
	}
	if body := bodyObjectProperty(ops); body != nil {
		properties["body"] = body
	}
	addUploadsProperty(properties, ops)
	addShortResultProperties(properties, ops)
	return properties
}

// shortLabel is the summary of op when it says more than the operation id
// (most ids are the camel-cased summary). Tiered tools omit the method and
// path, which the tier implies, and the longer curated guidance, which keeps
// tools/list within the tiered token budget.
func shortLabel(op OperationDef) string {
	if op.Summary == "" || camelID(op.Summary) == op.OperationID {
		return ""
	}
	return op.Summary
}

// camelID derives an operation id from a summary the way
// scripts/enrich_spec.py does: "List pull requests" → "listPullRequests".
func camelID(summary string) string {
	var words []string
	for _, w := range strings.Fields(summary) {
		w = strings.Map(func(r rune) rune {
			if r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
				return r
			}
			return -1
		}, w)
		if w != "" {
			words = append(words, strings.ToLower(w))
		}
	}
	for i := 1; i < len(words); i++ {
		words[i] = strings.ToUpper(words[i][:1]) + words[i][1:]
	}
	return strings.Join(words, "")
}

// bodyObjectProperty merges the body schemas of ops into one schema. A
// property that operations declare with different types is left untyped.
// Enum values become a "One of" hint rather than a constraint, because the
// merged schema also describes operations that do not declare the property.
// When an operation's body is not an object of known fields (e.g. a JSON
// array), the body is left untyped too.
func bodyObjectProperty(ops []OperationDef) map[string]any {
	hasBody, objectOnly := false, true
	props := map[string]any{}
	for _, op := range ops {
		if !op.HasBody {
			continue
		}
		hasBody = true
		if len(op.Body) == 0 {
			objectOnly = false
		}
		mergeBodyFields(props, op.Body)
	}
	if !hasBody {
		return nil
	}
	enumsToHints(props)
	p := map[string]any{"description": "JSON request body of the operation."}
	if objectOnly {
		p["type"] = "object"
	}
	if len(props) > 0 {
		p["properties"] = props
	}
	return p
}

func enumsToHints(props map[string]any) {
	for _, v := range props {
		s := v.(map[string]any)
		if enum := asStrings(s["enum"]); len(enum) > 0 {
			s["description"] = "One of: " + strings.Join(enum, ", ")
		}
		delete(s, "enum")
		if nested, ok := s["properties"].(map[string]any); ok {
			enumsToHints(nested)
		}
		if items, ok := s["items"].(map[string]any); ok {
			if nested, ok := items["properties"].(map[string]any); ok {
				enumsToHints(nested)
			}
		}
	}
}

func mergeBodyFields(props map[string]any, fields []catalog.BodyField) {
	for _, f := range fields {
		s := bodyFieldSchema(f)
		existing, ok := props[f.Name].(map[string]any)
		if !ok {
			props[f.Name] = s
			continue
		}
		mergeSchema(existing, s)
	}
}

func bodyFieldSchema(f catalog.BodyField) map[string]any {
	s := map[string]any{}
	switch f.Type {
	case "object":
		s["type"] = "object"
		if len(f.Fields) > 0 {
			nested := map[string]any{}
			mergeBodyFields(nested, f.Fields)
			s["properties"] = nested
		}
	case "array":
		s["type"] = "array"
		if len(f.Fields) > 0 {
			nested := map[string]any{}
			mergeBodyFields(nested, f.Fields)
			s["items"] = map[string]any{"type": "object", "properties": nested}
		}
	default:
		s["type"] = jsonSchemaType(f.Type)
		if len(f.Enum) > 0 && s["type"] == "string" {
			s["enum"] = f.Enum
		}
	}
	return s
}

func mergeSchema(dst, src map[string]any) {
	if dst["type"] != src["type"] {
		delete(dst, "type")
		delete(dst, "properties")
		delete(dst, "items")
		delete(dst, "enum")
		return
	}
	if dstEnum, srcEnum := asStrings(dst["enum"]), asStrings(src["enum"]); len(dstEnum) == 0 || len(srcEnum) == 0 {
		delete(dst, "enum")
	} else {
		for _, v := range srcEnum {
			if !slices.Contains(dstEnum, v) {
				dstEnum = append(dstEnum, v)
			}
		}
		dst["enum"] = dstEnum
	}
	if srcProps, ok := src["properties"].(map[string]any); ok {
		mergeProperties(dst, srcProps)
	}
	if srcItems, ok := src["items"].(map[string]any); ok {
		dstItems, ok := dst["items"].(map[string]any)
		if !ok {
			dst["items"] = srcItems
			return
		}
		if srcProps, ok := srcItems["properties"].(map[string]any); ok {
			mergeProperties(dstItems, srcProps)
		}
	}
}

func asStrings(v any) []string {
	s, _ := v.([]string)
	return s
}

func mergeProperties(dst map[string]any, srcProps map[string]any) {
	dstProps, ok := dst["properties"].(map[string]any)
	if !ok {
		dst["properties"] = srcProps
		return
	}
	for name, s := range srcProps {
		existing, ok := dstProps[name].(map[string]any)
		if !ok {
			dstProps[name] = s
			continue
		}
		mergeSchema(existing, s.(map[string]any))
	}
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
	if op.Guidance != "" {
		return op.Guidance
	}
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
// several operations; an empty desc adds none. When the operations declare
// different types, the property is advertised as "string", which every
// declaration accepts at runtime (params are sent as strings, body fields are
// coerced).
func addTypedProperty(properties map[string]any, key, oaType, desc string) {
	typ := jsonSchemaType(oaType)
	if existing, ok := properties[key].(map[string]any); ok {
		if existing["type"] != typ {
			existing["type"] = "string"
		}
		return
	}
	prop := map[string]any{"type": typ}
	if desc != "" {
		prop["description"] = desc
	}
	properties[key] = prop
}

// newToolHandler returns an MCP tool handler that dispatches to the Bitbucket API
// based on the "operation" parameter.
func newToolHandler(opMap map[string]OperationDef, c *client.BBClient, results ResultOptions) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, err := parseToolArgs(req)
		if err != nil {
			return errResult(fmt.Sprintf("invalid arguments: %v", err)), nil
		}

		op, toolResult := resolveOperation(args, opMap)
		if toolResult != nil {
			return toolResult, nil
		}
		return runOperation(ctx, c, results, op, args), nil
	}
}

// runOperation sends op with the tool arguments args and shapes the result.
func runOperation(ctx context.Context, c *client.BBClient, results ResultOptions, op OperationDef, args map[string]any) *mcp.CallToolResult {
	request, err := buildRequest(args, op)
	if err != nil {
		return errResult(err.Error())
	}

	budget, cursor, err := retrievalArgs(args, op)
	if err != nil {
		return errResult(err.Error())
	}

	viewOpts, err := viewArgs(args)
	if err != nil {
		return errResult(err.Error())
	}

	if c == nil {
		return errResult(fmt.Sprintf("authentication error: %v", client.ErrNoCredentials))
	}

	res, err := handlers.Retrieve(ctx, c, request, budget, cursor)
	if err != nil && !isPartialResult(res) {
		return errResult(fmt.Sprintf("API error: %v", err))
	}

	if res.Value == nil {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "OK"}}}
	}
	shaped, shapeErr := view.Shape(res.Value, op.View, viewOpts)
	if shapeErr != nil {
		return errResult(shapeErr.Error())
	}
	format := results.format()
	out, _ := formatToolResult(shaped, format, elisionNote(shaped.Elided()), textCutNote(op, shaped.Cut(), results), paginationFooter(op, res, err, format))
	return out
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
		raw, err := rawBody(v)
		if err != nil {
			return handlers.Request{}, err
		}
		in.RawBody = operation.Value(raw)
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

// rawBody returns a body argument as JSON text: tiered tools take the body
// as an object, grouped tools as a JSON string.
func rawBody(v any) (any, error) {
	switch v.(type) {
	case map[string]any, []any:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("invalid body: %w", err)
		}
		return string(b), nil
	default:
		return v, nil
	}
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

// formatToolResult encodes result in format; non-empty notes are appended
// as one separate text block so that json output stays parseable.
func formatToolResult(result *view.Response, format string, notes ...string) (*mcp.CallToolResult, error) {
	var buf strings.Builder
	if err := result.Encode(&buf, format); err != nil {
		return errResult(fmt.Sprintf("failed to format response: %v", err)), nil
	}

	content := []mcp.Content{&mcp.TextContent{Text: buf.String()}}
	var footer []string
	for _, n := range notes {
		if n != "" {
			footer = append(footer, n)
		}
	}
	if len(footer) > 0 {
		content = append(content, &mcp.TextContent{Text: strings.Join(footer, "\n")})
	}
	return &mcp.CallToolResult{Content: content}, nil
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
