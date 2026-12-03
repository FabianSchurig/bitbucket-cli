package mcptools

import (
	"fmt"
	"strings"

	"github.com/FabianSchurig/bitbucket-cli/internal/view"
)

// Tool arguments that shape the result of an operation.
const (
	viewKey   = "view"
	fieldsKey = "fields"
)

// ResultOptions are the server-wide defaults for tool results, passed at
// registration.
type ResultOptions struct {
	// Format encodes results: csv (the default), markdown, table, json or
	// id; see view.Encodings.
	Format string

	// prDiffChunkTool is set by Register when the get_pr_diff_chunk
	// workflow tool is exposed, so truncated PR diff/patch hints only point
	// at it when the caller can actually call it.
	prDiffChunkTool bool
}

const prDiffChunkWorkflow = "get_pr_diff_chunk"

// DefaultFormat is the result format when ResultOptions.Format is empty.
const DefaultFormat = "csv"

func (o ResultOptions) format() string {
	if o.Format == "" {
		return DefaultFormat
	}
	return o.Format
}

func (o ResultOptions) check() error {
	return view.CheckEncoding(o.format())
}

// addResultProperties advertises the arguments that bound and shape results:
// limit and cursor for groups with a list operation, view and fields for
// every group. It and addShortResultProperties are the one place tool modes
// add them.
func addResultProperties(properties map[string]any, operations []OperationDef) {
	addPaginationProperties(properties, operations)
	properties[viewKey] = map[string]any{
		"type":        "string",
		"enum":        []string{string(view.Concise), string(view.Detailed), string(view.Full)},
		"default":     string(view.Concise),
		"description": "concise: key fields, long text cut; detailed; full: raw response.",
	}
	properties[fieldsKey] = map[string]any{
		"type":        "array",
		"items":       map[string]any{"type": "string"},
		"description": `Dot paths to return instead of the view, e.g. ["id","author.display_name"].`,
	}
}

// addShortResultProperties is addResultProperties for tiered tools: the same
// arguments as bare schemas. Results explain themselves instead: a truncated
// list or text names the cursor, fields and view to pass, and invalid values
// are rejected with the valid ones.
func addShortResultProperties(properties map[string]any, operations []OperationDef) {
	if hasPaginated(operations) {
		properties[limitKey] = map[string]any{"type": "integer", "default": DefaultLimit}
		properties[cursorKey] = map[string]any{"type": "string"}
	}
	properties[viewKey] = map[string]any{
		"type": "string",
		"enum": []string{string(view.Concise), string(view.Detailed), string(view.Full)},
	}
	properties[fieldsKey] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
}

// viewArgs reads view and fields.
func viewArgs(args map[string]any) (view.Options, error) {
	opts := view.Options{Preset: view.Concise}
	if v, ok := presentArg(args, viewKey); ok {
		s, _ := v.(string)
		p, err := view.ParsePreset(s)
		if err != nil {
			return view.Options{}, err
		}
		opts.Preset = p
	}
	if v, ok := presentArg(args, fieldsKey); ok {
		fields, err := fieldList(v)
		if err != nil {
			return view.Options{}, err
		}
		opts.Fields = fields
	}
	return opts, nil
}

// fieldList accepts a JSON array of strings or a comma-separated string.
func fieldList(v any) ([]string, error) {
	var raw []string
	switch t := v.(type) {
	case string:
		raw = strings.Split(t, ",")
	case []any:
		for _, e := range t {
			s, ok := e.(string)
			if !ok {
				return nil, fmt.Errorf("invalid %s: expected strings, got %T", fieldsKey, e)
			}
			raw = append(raw, s)
		}
	default:
		return nil, fmt.Errorf("invalid %s: expected an array of dot paths, got %T", fieldsKey, v)
	}
	var fields []string
	for _, f := range raw {
		if f = strings.TrimSpace(f); f != "" {
			fields = append(fields, f)
		}
	}
	return fields, nil
}

// elisionNote tells the model which text values were truncated and how to
// get them in full.
func elisionNote(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	return fmt.Sprintf("# truncated: %s — pass %s=[%q] or %s=full for the full text",
		strings.Join(paths, ", "), fieldsKey, paths[0], viewKey)
}

// textCutNote tells the model how much of a text response (diff, patch,
// log) it got and how to get more of it. Pull request diffs and patches point
// at get_pr_diff_chunk when that workflow tool is available; otherwise the
// hint falls back to view=full.
func textCutNote(op OperationDef, cut *view.TextCut, results ResultOptions) string {
	if cut == nil {
		return ""
	}
	if results.prDiffChunkTool && (op.OperationID == "getThePatchForAPullRequest" || op.OperationID == "listChangesInAPullRequest") {
		return fmt.Sprintf("# truncated: showing lines 1-%d of %d (%d of %d bytes) — use %s per file",
			cut.Lines, cut.TotalLines, cut.Bytes, cut.TotalBytes, prDiffChunkWorkflow)
	}
	return fmt.Sprintf("# truncated: showing lines 1-%d of %d (%d of %d bytes) — pass %s=full for the whole text",
		cut.Lines, cut.TotalLines, cut.Bytes, cut.TotalBytes, viewKey)
}
