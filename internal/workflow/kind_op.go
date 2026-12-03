package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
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
	Params map[string]any `json:"params"`
	// Body is the JSON request body for write/destructive operations.
	Body     map[string]any `json:"body"`
	MaxItems int            `json:"max_items"`
}

// compileOp: an op step calls one operation of the catalog and returns its
// items (a single object becomes one item). Non-read operations also plan
// their HTTP request for confirmation before running.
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
	if cfg.MaxItems < 0 {
		return nil, fmt.Errorf("max_items must be positive, got %d", cfg.MaxItems)
	}
	if cfg.MaxItems == 0 {
		cfg.MaxItems = defaultMaxItems
	}
	if err := checkParams(op, cfg.Params, s.Target); err != nil {
		return nil, err
	}
	if err := checkBody(op, cfg.Body); err != nil {
		return nil, err
	}
	def := operationDef(op)
	step := &Step{
		Ops:     []catalog.Operation{op},
		Tier:    op.Tier,
		Explain: explainOp(cfg.Params, cfg.Body),
		Run: func(ctx context.Context, in *Input) (Output, error) {
			req, err := buildOpRequest(op, def, cfg, in)
			if err != nil {
				return Output{}, err
			}
			return retrieve(ctx, in.Client, def.ID, req, handlers.Budget{MaxItems: cfg.MaxItems})
		},
	}
	if op.Tier != catalog.TierRead {
		step.Plan = func(_ context.Context, in *Input) ([]PlannedAction, error) {
			req, err := buildOpRequest(op, def, cfg, in)
			if err != nil {
				return nil, err
			}
			body := req.Body
			if body == "" && req.Multipart && len(req.QueryParams) > 0 {
				b, err := json.Marshal(req.QueryParams)
				if err != nil {
					return nil, err
				}
				body = string(b)
			}
			return []PlannedAction{{
				Step:   s.ID,
				Kind:   kindOp,
				Op:     op.ID,
				Method: req.Method,
				Path:   handlers.ResolveURL(req),
				Body:   body,
			}}, nil
		}
	}
	return step, nil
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

func checkBody(op catalog.Operation, body map[string]any) error {
	if len(body) == 0 {
		return nil
	}
	if !op.HasBody {
		return fmt.Errorf("operation %s does not accept a request body", op.ID)
	}
	if len(op.Body) == 0 {
		return nil
	}
	return checkBodyFields(op.ID, "body", op.Body, body, true)
}

// checkBodyFields validates obj against schema. When allowRefs is true
// (compile time), template values containing ${…} skip leaf type checks
// because their runtime types are validated during planning/execution.
func checkBodyFields(opID, prefix string, schema []catalog.BodyField, obj map[string]any, allowRefs bool) error {
	declared := make(map[string]catalog.BodyField, len(schema))
	names := make([]string, 0, len(schema))
	for _, f := range schema {
		declared[f.Name] = f
		names = append(names, f.Name)
	}
	sort.Strings(names)

	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		f, ok := declared[k]
		if !ok {
			return fmt.Errorf("operation %s has no %s field %q (valid: %s)", opID, prefix, k, strings.Join(names, ", "))
		}
		v := obj[k]
		if allowRefs && len(refs(v)) > 0 {
			if f.Type == "object" && len(f.Fields) > 0 {
				if sub, ok := v.(map[string]any); ok {
					if err := checkBodyFields(opID, prefix+"."+k, f.Fields, sub, true); err != nil {
						return err
					}
				}
			}
			continue
		}
		switch f.Type {
		case "object":
			sub, ok := v.(map[string]any)
			if !ok {
				return fmt.Errorf("%s.%s: expected an object, got %s", prefix, k, describe(v))
			}
			if len(f.Fields) > 0 {
				if err := checkBodyFields(opID, prefix+"."+k, f.Fields, sub, allowRefs); err != nil {
					return err
				}
			}
		case "array":
			items, ok := v.([]any)
			if !ok {
				return fmt.Errorf("%s.%s: expected an array, got %s", prefix, k, describe(v))
			}
			if len(f.Fields) > 0 {
				for idx, elem := range items {
					sub, ok := elem.(map[string]any)
					if !ok {
						return fmt.Errorf("%s.%s[%d]: expected an object, got %s", prefix, k, idx, describe(elem))
					}
					if err := checkBodyFields(opID, fmt.Sprintf("%s.%s[%d]", prefix, k, idx), f.Fields, sub, allowRefs); err != nil {
						return err
					}
				}
			}
		default:
			if err := checkBodyScalar(f.Type, v); err != nil {
				return fmt.Errorf("%s.%s: %w", prefix, k, err)
			}
			if len(f.Enum) > 0 && !slices.Contains(f.Enum, fmt.Sprint(v)) {
				return fmt.Errorf("%s.%s: expected one of %s, got %s", prefix, k, strings.Join(f.Enum, ", "), describe(v))
			}
		}
	}
	return nil
}

// checkBodyScalar requires JSON-typed values so RawBody never serializes
// string-encoded booleans or integers into a typed JSON field.
func checkBodyScalar(typ string, v any) error {
	switch typ {
	case "boolean":
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("expected a boolean, got %s", describe(v))
		}
	case "integer":
		switch n := v.(type) {
		case int, int64:
		case float64:
			if math.Trunc(n) != n || math.IsInf(n, 0) || math.IsNaN(n) {
				return fmt.Errorf("expected an integer, got %s", describe(v))
			}
		case json.Number:
			if _, err := n.Int64(); err != nil {
				return fmt.Errorf("expected an integer, got %s", describe(v))
			}
		default:
			return fmt.Errorf("expected an integer, got %s", describe(v))
		}
	case "string":
		if _, ok := v.(string); !ok {
			return fmt.Errorf("expected a string, got %s", describe(v))
		}
	default:
		if v == nil || !isScalar(v) {
			return fmt.Errorf("expected a %s, got %s", typ, describe(v))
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

func buildOpRequest(op catalog.Operation, def operation.Def, cfg opConfig, in *Input) (handlers.Request, error) {
	args, err := opArgs(op, cfg.Params, in)
	if err != nil {
		return handlers.Request{}, err
	}
	if len(cfg.Body) > 0 {
		rawBody, err := resolveBody(op, cfg.Body, in)
		if err != nil {
			return handlers.Request{}, err
		}
		if rawBody != "" {
			args.RawBody = operation.Value(rawBody)
		}
	}
	return operation.Build(def, args, operation.Options{})
}

func resolveBody(op catalog.Operation, body map[string]any, in *Input) (string, error) {
	resolved, err := in.Resolve(toAnyMap(body))
	if err != nil {
		return "", err
	}
	pruned, ok := pruneBody(resolved)
	if !ok {
		return "", nil
	}
	m, ok := pruned.(map[string]any)
	if !ok || len(m) == 0 {
		return "", nil
	}
	if len(op.Body) > 0 {
		if err := checkBodyFields(op.ID, "body", op.Body, m, false); err != nil {
			return "", err
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func toAnyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// pruneBody drops nil values (unset optional inputs or absent optional step
// fields) and objects left empty after pruning. Explicit empty strings ""
// are preserved so callers can clear fields on update operations.
func pruneBody(v any) (any, bool) {
	switch t := v.(type) {
	case nil:
		return nil, false
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			if p, ok := pruneBody(e); ok {
				out[k] = p
			}
		}
		if len(out) == 0 {
			return nil, false
		}
		return out, true
	case []any:
		out := make([]any, 0, len(t))
		for _, e := range t {
			if p, ok := pruneBody(e); ok {
				out = append(out, p)
			}
		}
		return out, true
	default:
		return v, true
	}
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
			if resolved == nil {
				continue
			}
			args.Values[p.Name] = operation.Value(resolved)
		} else if v, ok := in.Target.field(p.Name); ok {
			args.Values[p.Name] = operation.Value(v)
		}
	}
	return args, nil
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
		ID:           op.ID,
		Method:       op.Method,
		Path:         op.Path,
		Params:       params,
		HasBody:      op.HasBody,
		BodyEnvelope: op.BodyEnvelope,
		Paginated:    op.Paginated,
		Multipart:    op.Multipart,
	}
}

func explainOp(params, body map[string]any) string {
	var parts []string
	if len(params) > 0 {
		keys := make([]string, 0, len(params))
		for k := range params {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		p := make([]string, len(keys))
		for i, k := range keys {
			p[i] = fmt.Sprintf("%s=%s", k, describe(params[k]))
		}
		parts = append(parts, "params "+strings.Join(p, ", "))
	}
	if len(body) > 0 {
		keys := make([]string, 0, len(body))
		for k := range body {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts = append(parts, "body {"+strings.Join(keys, ", ")+"}")
	}
	return strings.Join(parts, "; ")
}
