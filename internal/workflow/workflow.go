// Package workflow runs Workflows: composite agent tools declared as data.
//
// A Workflow names a target (a pull request or repository, inferred from the
// git checkout), optional typed inputs, a list of steps and an output. Steps
// call catalog operations by their stable operation id (kind op), inspect or
// push local git state (kind git), or transform the items of earlier steps
// (kinds such as comment_filter, diff_filter, diff_split and rank).
// Definitions come from the embedded workflows.yaml, a user file that
// replaces workflows by name and a repository file that may only disable or
// narrow them (see Load).
//
// The Engine validates every workflow when it is built (New) and fails
// closed: unknown keys, unknown operation ids, dangling step or variable
// references, read steps after write steps and operations the policy does not
// allow are errors there, never during Run. Run is stateless: a long read
// result carries a cursor that resumes it, and write/destructive workflows
// return a resolved plan and HMAC confirmation token before performing any
// side effect.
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
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/config"
	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
	"github.com/FabianSchurig/bitbucket-cli/internal/tokenbudget"
)

// Deps are what the engine needs from its host.
type Deps struct {
	Catalog *catalog.Catalog
	// Policy limits the HTTP methods and tiers steps may use
	// (server.allowed_methods, server.read_only,
	// server.allow_destructive_workflows); nil allows every method and tier.
	Policy *config.Config
	// Client sends every Bitbucket HTTP request; Run fails with an
	// authentication error when a workflow calls catalog operations and
	// Client is nil.
	Client *client.BBClient
	// Dir is the directory whose git checkout targets and git steps work on;
	// "" is the working directory.
	Dir string
	// ConfirmKey overrides BB_MCP_WORKFLOW_KEY for signing write-workflow
	// confirmation tokens.
	ConfirmKey []byte
	// ConfirmTTL overrides DefaultConfirmTTL (10 minutes) when positive.
	ConfirmTTL time.Duration
	// Now overrides time.Now for token expiry checks (for tests).
	Now func() time.Time
	// AnchorMapper maps review comment locations onto the local checkout.
	// When nil, each Run creates a GitAnchorMapper for Dir so diffs reflect
	// the latest local commits and working-tree edits.
	AnchorMapper AnchorMapper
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
	// Tier is the highest tier of Ops and steps (including non-API steps
	// such as git push).
	Tier catalog.Tier
	// Ops are the catalog operations the workflow may call, target
	// inference included, sorted by id.
	Ops    []catalog.Operation
	Tokens int
	Prompt string
	// Inputs are the workflow's declared arguments besides the target,
	// sorted by name.
	Inputs []InputSpec
	Steps  []StepSpec
	Output OutputDef
	Source string
}

// InputSpec is one declared input of a workflow.
type InputSpec struct {
	Name string
	// Type is InputString, InputInteger or InputBoolean.
	Type        string
	Description string
	Required    bool
}

// Exposes reports whether the workflow appears in exposure.
func (s Spec) Exposes(exposure string) bool {
	return slices.Contains(s.Expose, exposure)
}

// StepSpec is one step of the static plan.
type StepSpec struct {
	ID   string
	Kind string
	Tier catalog.Tier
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
	// Inputs are values of the workflow's declared inputs (Spec.Inputs).
	Inputs map[string]any
	// Cursor continues an earlier read-workflow result of the same workflow,
	// target and inputs.
	Cursor string
	// Confirm carries the signed confirmation token returned in Result.Plan
	// to execute a write or destructive workflow after reviewing its plan.
	Confirm string
}

// Result is the outcome of a run.
type Result struct {
	// Text is the rendered output within the workflow's token budget, or
	// the formatted write plan when Plan is non-nil. Text written by users
	// is quoted.
	Text string
	// Data holds the items shown in Text, shaped to the output fields.
	Data []any
	// Total is the number of output items before paging.
	Total int
	// Next continues the output of a read workflow; "" when complete or for
	// write/destructive workflows.
	Next string
	// Target is what the run worked on, including what was inferred.
	Target Target
	// Plan is non-nil when a write or destructive workflow requires
	// confirmation (or a supplied confirmation token was rejected). No write
	// steps ran when Plan is non-nil.
	Plan *Plan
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

// ErrMissingInput is wrapped by Run errors when a required workflow input is
// not supplied.
var ErrMissingInput = errors.New("missing required input")

// ErrInvalidInput is wrapped by Run errors when a workflow input is unknown
// or has the wrong type.
var ErrInvalidInput = errors.New("invalid input")

// errDisallowed marks a workflow or step the policy does not allow.
var errDisallowed = errors.New("not allowed by server policy")

type workflow struct {
	spec       Spec
	disabled   bool
	inputs     map[string]InputDef
	steps      []*compiledStep
	firstWrite int // index of first non-read step, or -1 for read-only workflows
	output     OutputDef
}

type compiledStep struct {
	spec StepSpec
	from []int
	tier catalog.Tier
	// where holds statically compiled predicates.
	where []predicate
	// runWhere is the where clause when it references ${…}; it is compiled
	// again for each run.
	runWhere map[string]map[string]any
	step     *Step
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

// compileWith compiles d, checking its operations and tier against policy
// (nil allows every method and tier).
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
	inputs, err := compileInputs(d.Inputs)
	if err != nil {
		return nil, err
	}

	resolveVar := func(ref string) (any, bool) {
		name, ok := strings.CutPrefix(ref, "vars.")
		if !ok {
			return nil, false
		}
		v, ok := d.Vars[name]
		return v, ok
	}
	index := map[string]int{}
	stepTiers := map[string]catalog.Tier{}
	checkRefs := func(v any) error {
		for _, ref := range refs(v) {
			scope, name, _ := strings.Cut(ref, ".")
			step, path, _ := strings.Cut(name, ".")
			_, earlier := index[step]
			switch {
			case scope == "vars" && d.Vars[name] != nil:
			case scope == "vars":
				return fmt.Errorf("${%s}: no such variable in vars", ref)
			case scope == "target" && slices.Contains(fields, name):
			case scope == "target":
				return fmt.Errorf("${%s}: the %q target provides only %s", ref, d.Target, strings.Join(fields, ", "))
			case scope == "input" && d.Inputs[name] != (InputDef{}):
			case scope == "input":
				return fmt.Errorf("${%s}: no such input in inputs", ref)
			case scope == "steps" && earlier && path != "":
				if t := stepTiers[step]; t != catalog.TierRead {
					return fmt.Errorf("${%s}: step %s is a %s step; steps may only reference earlier read steps", ref, step, t)
				}
			case scope == "steps":
				return fmt.Errorf("${%s}: expected ${steps.<earlier step id>.<dot path>}", ref)
			default:
				return fmt.Errorf("${%s}: unknown reference (valid: ${vars.<name>}, ${target.<field>}, ${input.<name>}, ${steps.<id>.<path>})", ref)
			}
		}
		return nil
	}

	w := &workflow{output: d.Output, disabled: d.Disabled, inputs: d.Inputs, firstWrite: -1}
	ops := map[string]catalog.Operation{}
	if d.Target == TargetPR {
		ops[e.listPRs.ID] = e.listPRs
	}
	tier := catalog.TierRead
	firstWriteID := ""
	paged := ""
	for i, sd := range d.Steps {
		cs, err := e.compileStep(sd, d.Target, policy, index, stepTiers, resolveVar, checkRefs)
		if err != nil {
			if sd.ID == "" {
				return nil, fmt.Errorf("step %d: %w", i+1, err)
			}
			return nil, fmt.Errorf("step %s: %w", sd.ID, err)
		}
		if cs.step.Pages {
			if paged != "" {
				return nil, fmt.Errorf("step %s: only one step may return its items in parts, and %s does", sd.ID, paged)
			}
			paged = sd.ID
		}
		if cs.tier != catalog.TierRead {
			if cs.step.Plan == nil {
				return nil, fmt.Errorf("step %s: %s step kind %q does not support planning", sd.ID, cs.tier, sd.Kind)
			}
			if w.firstWrite < 0 {
				w.firstWrite = i
				firstWriteID = sd.ID
			}
		} else if w.firstWrite >= 0 {
			return nil, fmt.Errorf("step %s: read step cannot follow write step %s (all read steps must run before any write step)", sd.ID, firstWriteID)
		}
		tier = higherTier(tier, cs.tier)
		for _, op := range cs.step.Ops {
			ops[op.ID] = op
		}
		index[sd.ID] = i
		stepTiers[sd.ID] = cs.tier
		w.steps = append(w.steps, cs)
	}
	if w.firstWrite >= 0 && paged != "" {
		return nil, fmt.Errorf("step %s: write workflows cannot include a paging step", paged)
	}
	if err := checkOutput(d.Output, index); err != nil {
		return nil, err
	}

	allOps := make([]catalog.Operation, 0, len(ops))
	for _, op := range ops {
		allOps = append(allOps, op)
		tier = higherTier(tier, op.Tier)
	}
	sort.Slice(allOps, func(i, j int) bool { return allOps[i].ID < allOps[j].ID })

	if policy != nil {
		if policy.Server.ReadOnly && tier != catalog.TierRead {
			return nil, fmt.Errorf("%s workflow is %w (server.read_only is true)", tier, errDisallowed)
		}
		if tier == catalog.TierDestructive && !policy.Server.AllowDestructiveWorkflows {
			return nil, fmt.Errorf("destructive workflow requires server.allow_destructive_workflows: true (%w)", errDisallowed)
		}
	}

	specs := make([]StepSpec, len(w.steps))
	for i, s := range w.steps {
		specs[i] = s.spec
	}
	w.spec = Spec{
		Name: d.Name, Description: strings.TrimSpace(d.Description), Target: d.Target,
		Expose: d.exposure(), Tier: tier, Ops: allOps, Tokens: d.tokens(), Prompt: d.Prompt,
		Inputs: inputs, Steps: specs, Output: d.Output, Source: d.Source,
	}
	return w, nil
}

// reservedInputs are the arguments and bb-cli flags every host has besides
// the declared workflow inputs.
var reservedInputs = append(slices.Clone(targetFields[TargetPR]), "cursor", "confirm", "trace", "yes", "help")

func compileInputs(defs map[string]InputDef) ([]InputSpec, error) {
	specs := make([]InputSpec, 0, len(defs))
	for name, in := range defs {
		if err := checkName(name); err != nil {
			return nil, fmt.Errorf("inputs: %w", err)
		}
		if slices.Contains(reservedInputs, name) {
			return nil, fmt.Errorf("inputs: %s is reserved (%s)", name, strings.Join(reservedInputs, ", "))
		}
		if in.Type != InputString && in.Type != InputInteger && in.Type != InputBoolean {
			return nil, fmt.Errorf("inputs.%s: type must be %s, %s or %s, got %q", name, InputString, InputInteger, InputBoolean, in.Type)
		}
		if strings.TrimSpace(in.Description) == "" {
			return nil, fmt.Errorf("inputs.%s: description is required", name)
		}
		specs = append(specs, InputSpec{
			Name:        name,
			Type:        in.Type,
			Description: strings.TrimSpace(in.Description),
			Required:    in.Required,
		})
	}
	sort.Slice(specs, func(i, j int) bool { return specs[i].Name < specs[j].Name })
	return specs, nil
}

// checkInputs validates given against defs, converts values to their declared
// types, preserves explicit empty strings for optional string inputs and
// rejects missing required inputs.
func checkInputs(defs map[string]InputDef, given map[string]any) (map[string]any, error) {
	out := map[string]any{}
	names := make([]string, 0, len(given))
	for name := range given {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		def, ok := defs[name]
		if !ok {
			valid := make([]string, 0, len(defs))
			for n := range defs {
				valid = append(valid, n)
			}
			sort.Strings(valid)
			if len(valid) == 0 {
				return nil, fmt.Errorf("%w: unknown input %q: the workflow takes no inputs", ErrInvalidInput, name)
			}
			return nil, fmt.Errorf("%w: unknown input %q (valid: %s)", ErrInvalidInput, name, strings.Join(valid, ", "))
		}
		v := given[name]
		if v == nil {
			continue
		}
		switch def.Type {
		case InputString:
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: input %s: expected a string, got %s", ErrInvalidInput, name, describe(v))
			}
			if def.Required && s == "" {
				continue
			}
			out[name] = s
		case InputInteger:
			if s, isString := v.(string); isString && s == "" {
				continue
			}
			n, err := strconv.Atoi(fmt.Sprint(v))
			if err != nil || !isScalar(v) {
				return nil, fmt.Errorf("%w: input %s: expected an integer, got %s", ErrInvalidInput, name, describe(v))
			}
			out[name] = n
		case InputBoolean:
			switch b := v.(type) {
			case bool:
				out[name] = b
			case string:
				if b == "" {
					continue
				}
				parsed, err := strconv.ParseBool(b)
				if err != nil {
					return nil, fmt.Errorf("%w: input %s: expected a boolean, got %s", ErrInvalidInput, name, describe(v))
				}
				out[name] = parsed
			default:
				return nil, fmt.Errorf("%w: input %s: expected a boolean, got %s", ErrInvalidInput, name, describe(v))
			}
		}
	}
	reqNames := make([]string, 0, len(defs))
	for name, def := range defs {
		if def.Required {
			reqNames = append(reqNames, name)
		}
	}
	sort.Strings(reqNames)
	for _, name := range reqNames {
		if _, ok := out[name]; !ok {
			return nil, fmt.Errorf("%w: %s", ErrMissingInput, name)
		}
	}
	return out, nil
}

func higherTier(a, b catalog.Tier) catalog.Tier {
	if slices.Index(catalog.Tiers, b) > slices.Index(catalog.Tiers, a) {
		return b
	}
	if a == "" {
		return catalog.TierRead
	}
	return a
}

func (e *Engine) compileStep(sd StepDef, target string, policy *config.Config, index map[string]int,
	stepTiers map[string]catalog.Tier, resolveVar func(string) (any, bool), checkRefs func(any) error) (*compiledStep, error) {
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
		if t := stepTiers[from]; t != catalog.TierRead {
			return nil, fmt.Errorf("from: %q is a %s step; steps may only read from earlier read steps", from, t)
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
		cs.runWhere = where
	}
	for _, p := range cs.where {
		cs.spec.Where = append(cs.spec.Where, p.String())
	}

	sc := &StepConfig{ID: sd.ID, From: sd.From, Target: target, catalog: e.deps.Catalog, config: cfg.(map[string]any)}
	if cs.step, err = kind.Compile(sc); err != nil {
		return nil, err
	}
	cs.tier = higherTier(catalog.TierRead, cs.step.Tier)
	for _, op := range cs.step.Ops {
		cs.tier = higherTier(cs.tier, op.Tier)
		if policy != nil && !policy.IsMethodAllowed(op.Method) {
			return nil, fmt.Errorf("operation %s uses %s, which is not allowed by server.allowed_methods (%w)", op.ID, op.Method, errDisallowed)
		}
	}
	cs.spec.Tier = cs.tier
	cs.spec.Ops = cs.step.Ops
	cs.spec.Explain = cs.step.Explain
	return cs, nil
}

func checkOutput(o OutputDef, index map[string]int) error {
	if o.MaxText < 0 || o.MaxText > maxMaxText {
		return fmt.Errorf("output.max_text must be from 1 to %d, got %d", maxMaxText, o.MaxText)
	}
	if len(o.Sections) == 0 {
		return checkSection("output", o.AllSections()[0], index)
	}
	if len(o.From)+len(o.Fields)+len(o.Quote)+len(o.Verbatim) > 0 || o.GroupBy != "" {
		return errors.New("output: set either sections or from, fields, quote and verbatim")
	}
	for i, s := range o.Sections {
		where := fmt.Sprintf("output.sections[%d]", i)
		if strings.TrimSpace(s.Title) == "" {
			return fmt.Errorf("%s.title is required", where)
		}
		if err := checkSection(where, s, index); err != nil {
			return err
		}
	}
	return nil
}

func checkSection(where string, s SectionDef, index map[string]int) error {
	if len(s.From) == 0 {
		return fmt.Errorf("%s.from: name at least one step", where)
	}
	for _, from := range s.From {
		if _, ok := index[from]; !ok {
			return fmt.Errorf("%s.from: %q is not a step", where, from)
		}
	}
	if len(s.Fields) == 0 {
		return fmt.Errorf("%s.fields: name at least one field", where)
	}
	for key, list := range map[string][]string{"quote": s.Quote, "verbatim": s.Verbatim} {
		for _, f := range list {
			if !slices.Contains(s.Fields, f) {
				return fmt.Errorf("%s.%s: %q is not one of the fields", where, key, f)
			}
			if s.Table {
				return fmt.Errorf("%s.%s: a table cannot %s fields", where, key, key)
			}
		}
	}
	for _, f := range s.Verbatim {
		if strings.Contains(f, ".") {
			return fmt.Errorf("%s.verbatim: %q must be a top-level field", where, f)
		}
	}
	if s.GroupBy != "" {
		if !slices.Contains(s.Fields, s.GroupBy) {
			return fmt.Errorf("%s.group_by: %q is not one of the fields", where, s.GroupBy)
		}
		if s.Table {
			return fmt.Errorf("%s.group_by: a table cannot group items", where)
		}
		if slices.Contains(s.Quote, s.GroupBy) || slices.Contains(s.Verbatim, s.GroupBy) {
			return fmt.Errorf("%s.group_by: %q cannot also be quoted or verbatim", where, s.GroupBy)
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

// Run runs the workflow name. For write and destructive workflows, all read
// steps run first and the write steps are planned; without a valid, unexpired
// confirmation token whose plan hash matches the freshly resolved plan, Run
// returns Result.Plan without executing any write step.
func (e *Engine) Run(ctx context.Context, name string, args Args) (Result, error) {
	w, ok := e.workflows[name]
	if !ok {
		return Result{}, fmt.Errorf("%w %q (valid: %s)", ErrUnknownWorkflow, name, strings.Join(e.names, ", "))
	}
	if w.disabled {
		return Result{}, fmt.Errorf("workflow %s is disabled", name)
	}
	if len(w.spec.Ops) > 0 {
		if err := requireClient(e.deps.Client); err != nil {
			return Result{}, err
		}
	}
	inputs, err := checkInputs(w.inputs, args.Inputs)
	if err != nil {
		return Result{}, err
	}
	var res Result
	target, err := e.resolveTarget(ctx, w.spec.Target, args, &res.Trace)
	res.Target = target
	if err != nil {
		return res, err
	}
	if w.firstWrite >= 0 && args.Cursor != "" {
		return res, fmt.Errorf("%w: write workflows cannot be resumed with a cursor", handlers.ErrInvalidCursor)
	}
	pos, err := decodeCursor(args.Cursor, name, target, inputs)
	if err != nil {
		return res, err
	}
	if pos.Step != "" && !w.pages() {
		return res, fmt.Errorf("%w: carries a part, but no step of %s returns parts", handlers.ErrInvalidCursor, name)
	}

	outputs := make([][]any, len(w.steps))
	byID := map[string][]any{}
	var notes []string
	var part, next string
	anchors := e.deps.AnchorMapper
	if anchors == nil {
		anchors = NewGitAnchorMapper(e.deps.Dir)
	}

	stepInput := func(s *compiledStep, planned []PlannedAction) *Input {
		in := &Input{
			Target:  target,
			Client:  e.deps.Client,
			Dir:     e.deps.Dir,
			Anchors: anchors,
			Inputs:  inputs,
			Planned: planned,
			steps:   byID,
		}
		for _, from := range s.from {
			in.From = append(in.From, outputs[from])
		}
		if s.step.Pages {
			in.Cursor = pos.Step
		}
		return in
	}

	runStep := func(i int, s *compiledStep, planned []PlannedAction) error {
		in := stepInput(s, planned)
		var out Output
		var opID string
		if len(s.step.Ops) > 0 {
			opID = s.step.Ops[0].ID
		}
		tr, err := traced(ctx, s.spec.ID, s.spec.Kind, opID, func(ctx context.Context) (int, error) {
			where, err := s.whereFor(in)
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
			return fmt.Errorf("step %s: %w", s.spec.ID, err)
		}
		outputs[i] = out.Items
		byID[s.spec.ID] = out.Items
		notes = append(notes, out.Notes...)
		if s.step.Pages {
			part, next = out.Part, out.Next
		}
		return nil
	}

	readEnd := len(w.steps)
	if w.firstWrite >= 0 {
		readEnd = w.firstWrite
	}
	for i := 0; i < readEnd; i++ {
		if err := runStep(i, w.steps[i], nil); err != nil {
			return res, err
		}
	}

	if w.firstWrite >= 0 {
		stepPlanned := make([][]PlannedAction, len(w.steps))
		var actions []PlannedAction
		for i := w.firstWrite; i < len(w.steps); i++ {
			s := w.steps[i]
			planned, err := s.step.Plan(ctx, stepInput(s, nil))
			if err != nil {
				return res, fmt.Errorf("step %s: %w", s.spec.ID, err)
			}
			stepPlanned[i] = planned
			actions = append(actions, planned...)
		}
		planHash := hashActions(actions)
		canonArgs := canonicalizeArgs(target, inputs)

		if args.Confirm == "" {
			tok, exp := e.issueConfirmToken(name, canonArgs, planHash)
			res.Plan = &Plan{
				Workflow:  name,
				Tier:      w.spec.Tier,
				Actions:   actions,
				Hash:      planHash,
				Token:     tok,
				ExpiresAt: exp,
			}
			res.Text = res.Plan.Format(target, true)
			return res, nil
		}
		if rejected := e.verifyConfirmToken(args.Confirm, name, canonArgs, planHash); rejected != "" {
			tok, exp := e.issueConfirmToken(name, canonArgs, planHash)
			res.Plan = &Plan{
				Workflow:  name,
				Tier:      w.spec.Tier,
				Actions:   actions,
				Hash:      planHash,
				Token:     tok,
				ExpiresAt: exp,
				Rejected:  rejected,
			}
			res.Text = res.Plan.Format(target, true)
			return res, nil
		}

		for i := w.firstWrite; i < len(w.steps); i++ {
			if err := runStep(i, w.steps[i], stepPlanned[i]); err != nil {
				return res, err
			}
		}
	}

	pg := page{
		cursor:   cursor{Workflow: name, Target: target.key(), Inputs: inputsKey(inputs), Step: part},
		offset:   pos.Offset,
		next:     next,
		noCursor: w.firstWrite >= 0,
	}
	if err := e.render(w, outputs, notes, pg, &res); err != nil {
		return res, err
	}
	return res, nil
}

func (w *workflow) pages() bool {
	for _, s := range w.steps {
		if s.step.Pages {
			return true
		}
	}
	return false
}

// whereFor returns the step's predicates with ${…} references resolved.
func (s *compiledStep) whereFor(in *Input) ([]predicate, error) {
	if s.runWhere == nil {
		return s.where, nil
	}
	resolved, err := in.Resolve(toAny(s.runWhere))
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
