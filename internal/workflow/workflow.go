// Package workflow runs Workflows: composite agent tools declared as data.
//
// A Workflow names a target (a pull request or repository, inferred from the
// git checkout), a list of steps and an output. Steps call catalog operations
// by their stable operation id (kind op) or transform the items of earlier
// steps (kinds such as comment_filter and rank). Definitions come from the
// embedded workflows.yaml, a user file that replaces workflows by name and a
// repository file that may only disable or narrow them (see Load).
//
// The Engine validates every workflow when it is built (New) and fails
// closed: unknown keys, unknown operation ids, dangling step or variable
// references and operations the policy does not allow are errors there,
// never during Run. Run is stateless: a long result carries a cursor that
// resumes it.
//
// New step kinds are added with registerKind (see Kind); the engine core does
// not change.
package workflow

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"text/template"
	"time"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/config"
	"github.com/FabianSchurig/bitbucket-cli/internal/tokenbudget"
)

// Deps are what the engine needs from its host.
type Deps struct {
	Catalog *catalog.Catalog
	// Policy limits the HTTP methods steps may use (server.allowed_methods);
	// nil allows every method.
	Policy *config.Config
	// Client sends every request; Run fails with an authentication error
	// when it is nil.
	Client *client.BBClient
	// Dir is the directory whose git checkout targets are inferred from;
	// "" is the working directory.
	Dir string
}

// Engine runs validated workflows.
type Engine struct {
	deps      Deps
	listPRs   catalog.Operation
	workflows map[string]*workflow
	names     []string
}

// Spec describes a workflow: everything a host needs to expose it, and the
// static plan.
type Spec struct {
	Name        string
	Description string
	// Target is TargetPR, TargetRepo or TargetNone.
	Target string
	// Expose lists where the workflow appears: ExposeTool, ExposePrompt,
	// ExposeCLI.
	Expose []string
	// Tier is the highest tier of Ops.
	Tier catalog.Tier
	// Ops are the catalog operations the workflow may call, target
	// inference included, sorted by id.
	Ops    []catalog.Operation
	Tokens int
	Prompt string
	Steps  []StepSpec
	Output OutputDef
	Source string
}

// Exposes reports whether the workflow appears in exposure.
func (s Spec) Exposes(exposure string) bool {
	return slices.Contains(s.Expose, exposure)
}

// StepSpec is one step of the static plan.
type StepSpec struct {
	ID   string
	Kind string
	From []string
	// Ops are the catalog operations the step calls.
	Ops []catalog.Operation
	// Where lists the item filters, e.g. `state eq "UNRESOLVED"`.
	Where   []string
	Explain string
}

// Args are the inputs of one run. Target fields left empty are inferred.
type Args struct {
	Workspace     string
	RepoSlug      string
	PullRequestID int
	Branch        string
	// Cursor continues an earlier result of the same workflow and target.
	Cursor string
}

// Result is the outcome of a run.
type Result struct {
	// Text is the rendered output within the workflow's token budget.
	// Text written by users is quoted.
	Text string
	// Data holds the items shown in Text, shaped to the output fields.
	Data []any
	// Total is the number of output items before paging.
	Total int
	// Next continues the output; "" when it is complete.
	Next string
	// Target is what the run worked on, including what was inferred.
	Target Target
	// Trace has one entry per request-sending phase and step, then the
	// output.
	Trace []StepTrace
}

// StepTrace measures one step of a run.
type StepTrace struct {
	Step string
	Kind string
	Op   string
	// Requests and Bytes count the HTTP responses received and their body
	// sizes; Tokens estimates what those bodies would cost a model.
	Requests int
	Bytes    int
	Tokens   int
	Items    int
	Duration time.Duration
}

// ErrUnknownWorkflow is wrapped by Run errors for a name List does not have.
var ErrUnknownWorkflow = errors.New("unknown workflow")

// errDisallowed marks a step the policy does not allow.
var errDisallowed = errors.New("not allowed by server.allowed_methods")

type workflow struct {
	spec     Spec
	disabled bool
	steps    []*compiledStep
	output   OutputDef
}

type compiledStep struct {
	spec  StepSpec
	from  []int
	where []predicate
	// targetWhere is the where clause when it references ${target.…}; it
	// is compiled again for each run's target.
	targetWhere map[string]map[string]any
	step        *Step
}

// New validates and compiles defs. Every invalid workflow is an error,
// except embedded workflows that the policy does not allow, which are kept
// but exposed nowhere. A workflow exposed nowhere is listed, so hosts know
// its name, but does not run.
func New(defs Defs, deps Deps) (*Engine, error) {
	if deps.Catalog == nil {
		return nil, errors.New("workflow engine needs a catalog")
	}
	e := &Engine{deps: deps, workflows: map[string]*workflow{}}
	names := make([]string, 0, len(defs))
	for name := range defs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		d := defs[name]
		w, err := e.compile(d)
		if errors.Is(err, errDisallowed) && d.Source == SourceEmbedded {
			d.Disabled = true
			w, err = e.compileWith(d, nil)
		}
		if err != nil {
			return nil, fmt.Errorf("workflow %s (%s): %w", name, d.Source, err)
		}
		e.workflows[name] = w
		e.names = append(e.names, name)
	}
	return e, nil
}

func (e *Engine) compile(d Def) (*workflow, error) {
	return e.compileWith(d, e.deps.Policy)
}

// compileWith compiles d, checking its operations against policy (nil
// allows every method).
func (e *Engine) compileWith(d Def, policy *config.Config) (*workflow, error) {
	if err := checkName(d.Name); err != nil {
		return nil, err
	}
	if strings.TrimSpace(d.Description) == "" {
		return nil, errors.New("description is required")
	}
	fields, ok := targetFields[d.Target]
	if !ok {
		return nil, fmt.Errorf("unknown target %q (valid: %s, %s, or none)", d.Target, TargetPR, TargetRepo)
	}
	if d.Target == TargetPR {
		op, err := (&StepConfig{catalog: e.deps.Catalog}).Operation(listPullRequestsOp)
		if err != nil {
			return nil, fmt.Errorf("target pr: %w", err)
		}
		e.listPRs = op
	}
	for _, x := range d.Expose {
		if !slices.Contains(exposures, x) {
			return nil, fmt.Errorf("expose: unknown value %q (valid: %s)", x, strings.Join(exposures, ", "))
		}
	}
	if slices.Contains(d.Expose, ExposePrompt) && strings.TrimSpace(d.Prompt) == "" {
		return nil, errors.New("expose prompt needs a prompt")
	}
	if _, err := template.New(d.Name).Funcs(template.FuncMap{"tool": func(string) string { return "" }}).Parse(d.Prompt); err != nil {
		return nil, fmt.Errorf("prompt: %w", err)
	}
	if d.Budget.Tokens < 0 {
		return nil, fmt.Errorf("budget.tokens must be positive, got %d", d.Budget.Tokens)
	}
	if len(d.Steps) == 0 {
		return nil, errors.New("no steps")
	}

	resolveVar := func(ref string) (any, bool) {
		name, ok := strings.CutPrefix(ref, "vars.")
		if !ok {
			return nil, false
		}
		v, ok := d.Vars[name]
		return v, ok
	}
	checkRefs := func(v any) error {
		for _, ref := range refs(v) {
			scope, name, _ := strings.Cut(ref, ".")
			switch {
			case scope == "vars" && d.Vars[name] != nil:
			case scope == "vars":
				return fmt.Errorf("${%s}: no such variable in vars", ref)
			case scope == "target" && slices.Contains(fields, name):
			case scope == "target":
				return fmt.Errorf("${%s}: the %q target provides only %s", ref, d.Target, strings.Join(fields, ", "))
			default:
				return fmt.Errorf("${%s}: unknown reference (valid: ${vars.<name>}, ${target.<field>})", ref)
			}
		}
		return nil
	}

	w := &workflow{output: d.Output, disabled: d.Disabled}
	index := map[string]int{}
	ops := map[string]catalog.Operation{}
	if d.Target == TargetPR {
		ops[e.listPRs.ID] = e.listPRs
	}
	for i, sd := range d.Steps {
		cs, err := e.compileStep(sd, d.Target, policy, index, resolveVar, checkRefs)
		if err != nil {
			if sd.ID == "" {
				return nil, fmt.Errorf("step %d: %w", i+1, err)
			}
			return nil, fmt.Errorf("step %s: %w", sd.ID, err)
		}
		for _, op := range cs.step.Ops {
			ops[op.ID] = op
		}
		index[sd.ID] = i
		w.steps = append(w.steps, cs)
	}
	if err := checkOutput(d.Output, index); err != nil {
		return nil, err
	}

	specs := make([]StepSpec, len(w.steps))
	for i, s := range w.steps {
		specs[i] = s.spec
	}
	tier := catalog.TierRead
	allOps := make([]catalog.Operation, 0, len(ops))
	for _, op := range ops {
		allOps = append(allOps, op)
		if slices.Index(catalog.Tiers, op.Tier) > slices.Index(catalog.Tiers, tier) {
			tier = op.Tier
		}
	}
	sort.Slice(allOps, func(i, j int) bool { return allOps[i].ID < allOps[j].ID })
	w.spec = Spec{
		Name: d.Name, Description: strings.TrimSpace(d.Description), Target: d.Target,
		Expose: d.exposure(), Tier: tier, Ops: allOps, Tokens: d.tokens(), Prompt: d.Prompt,
		Steps: specs, Output: d.Output, Source: d.Source,
	}
	return w, nil
}

func (e *Engine) compileStep(sd StepDef, target string, policy *config.Config, index map[string]int,
	resolveVar func(string) (any, bool), checkRefs func(any) error) (*compiledStep, error) {
	if err := checkName(sd.ID); err != nil {
		return nil, fmt.Errorf("id: %w", err)
	}
	if _, dup := index[sd.ID]; dup {
		return nil, errors.New("duplicate step id")
	}
	kind, ok := kinds[sd.Kind]
	if !ok {
		if sd.Kind == "" {
			return nil, fmt.Errorf("no kind and no op (kinds: %s)", strings.Join(kindNames(), ", "))
		}
		return nil, fmt.Errorf("unknown kind %q (valid: %s)", sd.Kind, strings.Join(kindNames(), ", "))
	}
	cs := &compiledStep{spec: StepSpec{ID: sd.ID, Kind: sd.Kind, From: sd.From}}
	for _, from := range sd.From {
		i, ok := index[from]
		if !ok {
			return nil, fmt.Errorf("from: %q is not an earlier step", from)
		}
		cs.from = append(cs.from, i)
	}

	cfg, err := interpolate(sd.Config, resolveVar)
	if err != nil {
		return nil, err
	}
	if err := checkRefs(cfg); err != nil {
		return nil, err
	}
	where := map[string]map[string]any{}
	for field, ops := range sd.Where {
		v, err := interpolate(map[string]any(ops), resolveVar)
		if err != nil {
			return nil, err
		}
		if err := checkRefs(v); err != nil {
			return nil, err
		}
		where[field] = v.(map[string]any)
	}
	if cs.where, err = compileWhere(where); err != nil {
		return nil, err
	}
	if len(refs(toAny(where))) > 0 {
		cs.targetWhere = where
	}
	for _, p := range cs.where {
		cs.spec.Where = append(cs.spec.Where, p.String())
	}

	sc := &StepConfig{ID: sd.ID, From: sd.From, Target: target, catalog: e.deps.Catalog, config: cfg.(map[string]any)}
	if cs.step, err = kind.Compile(sc); err != nil {
		return nil, err
	}
	for _, op := range cs.step.Ops {
		if policy != nil && !policy.IsMethodAllowed(op.Method) {
			return nil, fmt.Errorf("operation %s uses %s, which is %w", op.ID, op.Method, errDisallowed)
		}
	}
	cs.spec.Ops = cs.step.Ops
	cs.spec.Explain = cs.step.Explain
	return cs, nil
}

func checkOutput(o OutputDef, index map[string]int) error {
	if len(o.From) == 0 {
		return errors.New("output.from: name at least one step")
	}
	for _, from := range o.From {
		if _, ok := index[from]; !ok {
			return fmt.Errorf("output.from: %q is not a step", from)
		}
	}
	if len(o.Fields) == 0 {
		return errors.New("output.fields: name at least one field")
	}
	for _, q := range o.Quote {
		if !slices.Contains(o.Fields, q) {
			return fmt.Errorf("output.quote: %q is not one of output.fields", q)
		}
	}
	return nil
}

func checkName(name string) error {
	if name == "" {
		return errors.New("name is empty")
	}
	if strings.TrimLeft(name, "abcdefghijklmnopqrstuvwxyz0123456789_") != "" {
		return fmt.Errorf("invalid name %q: use lower-case letters, digits and _", name)
	}
	return nil
}

// List returns the specs of all workflows, sorted by name.
func (e *Engine) List() []Spec {
	specs := make([]Spec, len(e.names))
	for i, name := range e.names {
		specs[i] = e.workflows[name].spec
	}
	return specs
}

// Run runs the workflow name.
func (e *Engine) Run(ctx context.Context, name string, args Args) (Result, error) {
	w, ok := e.workflows[name]
	if !ok {
		return Result{}, fmt.Errorf("%w %q (valid: %s)", ErrUnknownWorkflow, name, strings.Join(e.names, ", "))
	}
	if w.disabled {
		return Result{}, fmt.Errorf("workflow %s is disabled", name)
	}
	if err := requireClient(e.deps.Client); err != nil {
		return Result{}, err
	}
	var res Result
	target, err := e.resolveTarget(ctx, w.spec.Target, args, &res.Trace)
	res.Target = target
	if err != nil {
		return res, err
	}
	offset, err := decodeCursor(args.Cursor, name, target)
	if err != nil {
		return res, err
	}

	outputs := make([][]any, len(w.steps))
	var notes []string
	for i, s := range w.steps {
		in := &Input{Target: target, Client: e.deps.Client}
		for _, from := range s.from {
			in.From = append(in.From, outputs[from])
		}
		var out Output
		var opID string
		if len(s.step.Ops) > 0 {
			opID = s.step.Ops[0].ID
		}
		tr, err := traced(ctx, s.spec.ID, s.spec.Kind, opID, func(ctx context.Context) (int, error) {
			where, err := s.whereFor(target)
			if err != nil {
				return 0, err
			}
			if out, err = s.step.Run(ctx, in); err != nil {
				return 0, err
			}
			out.Items = filter(out.Items, where)
			return len(out.Items), nil
		})
		res.Trace = append(res.Trace, tr)
		if err != nil {
			return res, fmt.Errorf("step %s: %w", s.spec.ID, err)
		}
		outputs[i] = out.Items
		notes = append(notes, out.Notes...)
	}
	if err := e.render(w, outputs, notes, offset, &res); err != nil {
		return res, err
	}
	return res, nil
}

// whereFor returns the step's predicates with ${target.…} resolved.
func (s *compiledStep) whereFor(t Target) ([]predicate, error) {
	if s.targetWhere == nil {
		return s.where, nil
	}
	resolved, err := resolveTarget(toAny(s.targetWhere), t)
	if err != nil {
		return nil, fmt.Errorf("where: %w", err)
	}
	where := map[string]map[string]any{}
	for field, ops := range resolved.(map[string]any) {
		where[field] = ops.(map[string]any)
	}
	return compileWhere(where)
}

func toAny(where map[string]map[string]any) map[string]any {
	out := make(map[string]any, len(where))
	for field, ops := range where {
		out[field] = ops
	}
	return out
}

func filter(items []any, where []predicate) []any {
	if len(where) == 0 {
		return items
	}
	out := make([]any, 0, len(items))
	for _, item := range items {
		if matchAll(where, item) {
			out = append(out, item)
		}
	}
	return out
}

// traced runs f, measuring its responses and duration. f returns the
// number of items it produced.
func traced(ctx context.Context, step, kind, op string, f func(context.Context) (int, error)) (StepTrace, error) {
	tr := StepTrace{Step: step, Kind: kind, Op: op}
	ctx = client.ObserveResponses(ctx, func(n int) {
		tr.Requests++
		tr.Bytes += n
	})
	start := time.Now()
	items, err := f(ctx)
	tr.Items = items
	tr.Duration = time.Since(start)
	tr.Tokens = tokenbudget.TokensForBytes(tr.Bytes)
	return tr, err
}
