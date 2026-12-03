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
	// Plan resolves the side effects of a write or destructive step without
	// performing them. Every step whose tier is not catalog.TierRead must
	// provide Plan.
	Plan func(ctx context.Context, in *Input) ([]PlannedAction, error)
	// Ops are the catalog operations the step may call. The engine checks
	// their methods against the policy and derives the tier from them.
	Ops []catalog.Operation
	// Tier is the step's risk tier; empty defaults to the highest tier of
	// Ops (or catalog.TierRead when Ops is empty).
	Tier catalog.Tier
	// Explain describes the step in the static plan, after its kind and op.
	Explain string
	// Pages marks a step that returns its items part by part: it reads
	// Input.Cursor and sets Output.Part and Output.Next. A workflow has at
	// most one.
	Pages bool
}

// Input is what a step reads when it runs or plans.
type Input struct {
	Target Target
	// From holds the items of StepConfig.From, in order.
	From   [][]any
	Client *client.BBClient
	// Dir is the working directory of the git checkout ("" for cwd).
	Dir string
	// Anchors maps remote comment anchors onto the local checkout.
	Anchors AnchorMapper
	// Inputs are the workflow inputs passed to the run, checked against
	// their declared types; inputs not passed are absent.
	Inputs map[string]any
	// Cursor is the part to return: an Output.Part or Output.Next of an
	// earlier run, "" for the first part. Only a step with Pages receives
	// it; it comes from the caller, so the step validates it.
	Cursor string
	// Planned holds the verified PlannedActions returned by this step's
	// Plan during confirmation; write steps use them to execute the exact
	// actions that were confirmed.
	Planned []PlannedAction

	// steps holds the items of every earlier step by id, for ${steps.…}.
	steps map[string][]any
}

// Resolve replaces ${target.…}, ${input.…} and ${steps.<id>.<path>}
// references in v. Missing references in the original template are errors,
// while reference-like text introduced by substituted inputs or step outputs
// is preserved verbatim. An input that was not passed is nil (empty inside a
// longer string).
func (in *Input) Resolve(v any) (any, error) {
	return interpolateErr(v, in.ref)
}

func (in *Input) ref(ref string) (any, bool, error) {
	scope, name, _ := strings.Cut(ref, ".")
	switch scope {
	case "target":
		v, ok := in.Target.field(name)
		if !ok {
			return nil, false, fmt.Errorf("${%s} is not known for %s; pass it explicitly", ref, in.Target)
		}
		return v, true, nil
	case "input":
		return in.Inputs[name], true, nil
	case "steps":
		id, path, _ := strings.Cut(name, ".")
		items := in.steps[id]
		if len(items) == 0 {
			return nil, false, fmt.Errorf("${%s} is not known: step %s returned no such value", ref, id)
		}
		v, ok := lookup(items[0], path)
		if !ok {
			return nil, false, fmt.Errorf("${%s} is not known: step %s returned no such value", ref, id)
		}
		return v, true, nil
	}
	return nil, false, nil
}

// Output is what a step produced.
type Output struct {
	Items []any
	// Notes are shown with the result, e.g. that a list was cut short.
	Notes []string
	// Part identifies the part a step with Pages returned. A cursor into
	// its items carries it, so the run that resumes them receives it as
	// Input.Cursor and can check it still describes the same data.
	Part string
	// Next is the part after this one, "" when this was the last.
	Next string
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
