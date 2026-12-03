package mcptools

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
)

// Tool arguments that bound the result of paginated operations.
const (
	limitKey     = "limit"
	cursorKey    = "cursor"
	DefaultLimit = 30
	MaxLimit     = 100
)

// addPaginationProperties advertises limit and cursor when the group has a
// paginated operation.
func addPaginationProperties(properties map[string]any, operations []OperationDef) {
	if !hasPaginated(operations) {
		return
	}
	properties[limitKey] = map[string]any{
		"type":        "integer",
		"minimum":     1,
		"maximum":     MaxLimit,
		"default":     DefaultLimit,
		"description": fmt.Sprintf("List operations only: maximum number of items to return (default %d, max %d).", DefaultLimit, MaxLimit),
	}
	properties[cursorKey] = map[string]any{
		"type":        "string",
		"description": "List operations only: the cursor from a truncated result, to fetch the next items. Repeat the operation and its parameters.",
	}
}

func hasPaginated(operations []OperationDef) bool {
	for _, op := range operations {
		if op.Paginated {
			return true
		}
	}
	return false
}

// retrievalArgs reads limit and cursor for op. Operations that are not
// paginated are fetched in full and reject a cursor.
func retrievalArgs(args map[string]any, op OperationDef) (handlers.Budget, string, error) {
	cursor, _ := presentArg(args, cursorKey)
	if !op.Paginated {
		if cursor != nil {
			return handlers.Budget{}, "", fmt.Errorf("operation %s does not return a list and accepts no %s", op.OperationID, cursorKey)
		}
		return handlers.Unlimited, "", nil
	}
	limit := DefaultLimit
	if v, ok := presentArg(args, limitKey); ok {
		n, err := strconv.Atoi(fmt.Sprint(v))
		if err != nil || n < 1 || n > MaxLimit {
			return handlers.Budget{}, "", fmt.Errorf("invalid %s: expected an integer from 1 to %d, got %v", limitKey, MaxLimit, v)
		}
		limit = n
	}
	s, ok := cursor.(string)
	if cursor != nil && !ok {
		return handlers.Budget{}, "", fmt.Errorf("invalid %s: expected a string, got %T", cursorKey, cursor)
	}
	return handlers.Budget{MaxItems: limit}, s, nil
}

// isPartialResult reports whether a failed Retrieve still collected items
// that can be returned with a cursor to continue.
func isPartialResult(res handlers.Result) bool {
	return res.Truncated && len(res.Items()) > 0
}

// paginationFooter tells the model that res is incomplete and how to get
// the rest. fetchErr is the error that ended a partial result. With csv the
// footer is "# key: value" metadata lines (total, stopped, next).
func paginationFooter(op OperationDef, res handlers.Result, fetchErr error, format string) string {
	if !res.Truncated {
		return ""
	}
	if format == "csv" {
		var lines []string
		if res.Total != nil {
			lines = append(lines, fmt.Sprintf("# total: %d", *res.Total))
		}
		if fetchErr != nil {
			// An API error can carry a multi-line response body.
			lines = append(lines, "# stopped: "+strings.Join(strings.Fields(fetchErr.Error()), " "))
		}
		return strings.Join(append(lines, "# next: "+res.Next), "\n")
	}
	if fetchErr != nil {
		return fmt.Sprintf("# showing %s — stopped early: %v — pass %s=%s to continue", res.Shown(), fetchErr, cursorKey, res.Next)
	}
	footer := fmt.Sprintf("# showing %s — pass %s=%s for more", res.Shown(), cursorKey, res.Next)
	for _, p := range op.Params {
		if p.Name == "q" {
			return footer + ", or narrow with q=…"
		}
	}
	return footer
}
