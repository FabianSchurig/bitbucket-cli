package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/client"
)

// Kind is a step kind: what a step with "kind: <name>" does.
//
// Kinds are the extension point of the Workflow module. A new kind is one
// file that calls registerKind from an init function; the engine validates
// the common step keys (id, from, where), checks the operations a step
// declares against the policy, derives the workflow's tier, filters items
// with where, traces requests and renders the output for every kind alike.
type Kind struct {
	// Compile checks a step at load time and returns how to run it. It
	// must reject anything it cannot run, so that invalid workflows fail
	// when the engine is built, never during Run.
	Compile func(s *StepConfig) (*Step, error)
}

var kinds = map[string]Kind{}

func registerKind(name string, k Kind) {
	if _, dup := kinds[name]; dup {
		panic("workflow: step kind registered twice: " + name)
	}
	kinds[name] = k
}

func kindNames() []string {
	names := make([]string, 0, len(kinds))
	for n := range kinds {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// StepConfig is a step as written, handed to its kind's Compile.
type StepConfig struct {
	ID string
	// From lists the steps whose items the step reads; the engine has
	// checked that each is an earlier step.
	From []string
	// Target is the workflow's target type ("pr", "repo" or "").
	Target string

	catalog *catalog.Catalog
	config  map[string]any
}

// Decode stores the kind's keys in v, a pointer to a struct whose json tags
// name the keys. ${vars.…} references are already replaced; ${target.…}
// references stay strings for Input.Resolve. A key v does not declare is an
// error that lists the valid keys.
func (s *StepConfig) Decode(v any) error {
	valid := jsonKeys(reflect.TypeOf(v).Elem())
	keys := make([]string, 0, len(s.config))
	for k := range s.config {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !slices.Contains(valid, k) {
			return fmt.Errorf("unknown key %q (valid: %s)", k, strings.Join(append([]string{"id", "kind", "from", "where"}, valid...), ", "))
		}
	}
	data, err := json.Marshal(s.config)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("invalid step: %w", err)
	}
	return nil
}

// Operation returns the catalog operation with the stable id (see
// schema/operation-ids.json).
func (s *StepConfig) Operation(id string) (catalog.Operation, error) {
	for _, g := range s.catalog.Groups {
		for _, op := range g.Operations {
			if op.ID == id {
				return op, nil
			}
		}
	}
	return catalog.Operation{}, fmt.Errorf("unknown operation id %q (not in the operation catalog, see schema/operation-ids.json)", id)
}

// Step is a compiled step.
type Step struct {
	Run func(ctx context.Context, in *Input) (Output, error)
	// Ops are the catalog operations the step may call. The engine checks
	// their methods against the policy and derives the tier from them.
	Ops []catalog.Operation
	// Explain describes the step in the static plan, after its kind and op.
	Explain string
}

// Input is what a step reads when it runs.
type Input struct {
	Target Target
	// From holds the items of StepConfig.From, in order.
	From   [][]any
	Client *client.BBClient
}

// Resolve replaces ${target.…} references in v. A reference to a target
// field that is not known (e.g. no branch is checked out) is an error.
func (in *Input) Resolve(v any) (any, error) {
	return resolveTarget(v, in.Target)
}

func resolveTarget(v any, t Target) (any, error) {
	out, err := interpolate(v, func(ref string) (any, bool) {
		name, ok := strings.CutPrefix(ref, "target.")
		if !ok {
			return nil, false
		}
		return t.field(name)
	})
	if err != nil {
		return nil, err
	}
	for _, ref := range refs(out) {
		if strings.HasPrefix(ref, "target.") {
			return nil, fmt.Errorf("${%s} is not known for %s; pass it explicitly", ref, t)
		}
	}
	return out, nil
}

// Output is what a step produced.
type Output struct {
	Items []any
	// Notes are shown with the result, e.g. that a list was cut short.
	Notes []string
}

func jsonKeys(t reflect.Type) []string {
	var keys []string
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" {
			keys = append(keys, name)
		}
	}
	return keys
}
