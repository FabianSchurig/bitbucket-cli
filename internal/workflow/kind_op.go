package workflow

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
	"github.com/FabianSchurig/bitbucket-cli/internal/operation"
)

const kindOp = "op"

// defaultMaxItems bounds how many items an op step reads from a list.
const defaultMaxItems = 500

func init() {
	registerKind(kindOp, Kind{Compile: compileOp})
}

type opConfig struct {
	Op string `json:"op"`
	// Params are the operation's parameters; parameters the target
	// provides (workspace, repo_slug, pull_request_id) are filled in.
	Params   map[string]any `json:"params"`
	MaxItems int            `json:"max_items"`
}

// compileOp: an op step calls one read operation of the catalog and
// returns its items (a single object becomes one item).
func compileOp(s *StepConfig) (*Step, error) {
	var cfg opConfig
	if err := s.Decode(&cfg); err != nil {
		return nil, err
	}
	if cfg.Op == "" {
		return nil, errors.New("op: missing operation id")
	}
	op, err := s.Operation(cfg.Op)
	if err != nil {
		return nil, err
	}
	if op.Method != "GET" {
		return nil, fmt.Errorf("operation %s is %s; op steps only read (GET)", op.ID, op.Method)
	}
	if cfg.MaxItems < 0 {
		return nil, fmt.Errorf("max_items must be positive, got %d", cfg.MaxItems)
	}
	if cfg.MaxItems == 0 {
		cfg.MaxItems = defaultMaxItems
	}
	if err := checkParams(op, cfg.Params, s.Target); err != nil {
		return nil, err
	}
	def := operationDef(op)
	return &Step{
		Ops:     []catalog.Operation{op},
		Explain: explainParams(cfg.Params),
		Run: func(ctx context.Context, in *Input) (Output, error) {
			args, err := opArgs(op, cfg.Params, in)
			if err != nil {
				return Output{}, err
			}
			return callOp(ctx, in.Client, def, args, handlers.Budget{MaxItems: cfg.MaxItems})
		},
	}, nil
}

// checkParams rejects parameters op does not declare and required
// parameters that are neither set nor provided by the target.
func checkParams(op catalog.Operation, params map[string]any, target string) error {
	declared := map[string]catalog.Param{}
	var names []string
	for _, p := range op.Params {
		declared[p.Name] = p
		names = append(names, p.Name)
	}
	sort.Strings(names)
	keys := make([]string, 0, len(params))
	for name := range params {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	for _, name := range keys {
		p, ok := declared[name]
		if !ok {
			return fmt.Errorf("operation %s has no parameter %q (valid: %s)", op.ID, name, strings.Join(names, ", "))
		}
		if len(refs(params[name])) > 0 {
			continue
		}
		if err := checkParamValue(p, params[name]); err != nil {
			return fmt.Errorf("params.%s: %w", name, err)
		}
	}
	for _, p := range op.Params {
		if _, set := params[p.Name]; set || !p.Required {
			continue
		}
		if !slices.Contains(targetFields[target], p.Name) {
			return fmt.Errorf("operation %s needs parameter %s, which neither params nor the %q target provide", op.ID, p.Name, target)
		}
	}
	return nil
}

// checkParamValue checks a value that does not depend on the target
// against the parameter's declared type.
func checkParamValue(p catalog.Param, v any) error {
	if v == nil || !isScalar(v) {
		return fmt.Errorf("expected a %s, got %s", p.Type, describe(v))
	}
	s := fmt.Sprint(v)
	switch p.Type {
	case "integer":
		if _, err := strconv.ParseInt(s, 10, 64); err != nil {
			return fmt.Errorf("expected an integer, got %s", describe(v))
		}
	case "boolean":
		if _, err := strconv.ParseBool(s); err != nil {
			return fmt.Errorf("expected a boolean, got %s", describe(v))
		}
	}
	if p.In == "path" && s == "" {
		return errors.New("a path parameter must not be empty")
	}
	return nil
}

// opArgs fills op's parameters from params, then from the target.
func opArgs(op catalog.Operation, params map[string]any, in *Input) (operation.Args, error) {
	args := operation.Args{Values: map[string]operation.Arg{}}
	for _, p := range op.Params {
		if v, ok := params[p.Name]; ok {
			resolved, err := in.Resolve(v)
			if err != nil {
				return args, err
			}
			args.Values[p.Name] = operation.Value(resolved)
		} else if v, ok := in.Target.field(p.Name); ok {
			args.Values[p.Name] = operation.Value(v)
		}
	}
	return args, nil
}

// callOp sends one operation within budget and returns its items.
func callOp(ctx context.Context, c *client.BBClient, def operation.Def, args operation.Args, budget handlers.Budget) (Output, error) {
	req, err := operation.Build(def, args, operation.Options{})
	if err != nil {
		return Output{}, err
	}
	return retrieve(ctx, c, def.ID, req, budget)
}

func retrieve(ctx context.Context, c *client.BBClient, opID string, req handlers.Request, budget handlers.Budget) (Output, error) {
	if c == nil {
		return Output{}, client.ErrNoCredentials
	}
	res, err := handlers.Retrieve(ctx, c, req, budget, "")
	if err != nil {
		return Output{}, fmt.Errorf("%s: %w", opID, err)
	}
	var out Output
	switch v := res.Value.(type) {
	case nil:
	case []any:
		out.Items = v
	default:
		out.Items = []any{v}
	}
	if res.Truncated {
		out.Notes = append(out.Notes, fmt.Sprintf("%s: read only the first %s items", opID, res.Shown()))
	}
	return out, nil
}

func operationDef(op catalog.Operation) operation.Def {
	params := make([]operation.Param, 0, len(op.Params))
	for _, p := range op.Params {
		params = append(params, operation.Param{Name: p.Name, In: p.In, Type: p.Type, Required: p.Required})
	}
	return operation.Def{
		ID:        op.ID,
		Method:    op.Method,
		Path:      op.Path,
		Params:    params,
		Paginated: op.Paginated,
	}
}

func explainParams(params map[string]any) string {
	if len(params) == 0 {
		return ""
	}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%s", k, describe(params[k]))
	}
	return "params " + strings.Join(parts, ", ")
}
