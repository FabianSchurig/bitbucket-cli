package workflow

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/FabianSchurig/bitbucket-cli/internal/gitcontext"
)

//go:embed workflows.yaml
var embeddedYAML []byte

// SourceEmbedded is the Def.Source of the workflows built into the binary.
const SourceEmbedded = "embedded"

// UserFileEnv names the environment variable that overrides UserFile.
const UserFileEnv = "BB_WORKFLOWS"

// RepoFileName is the repository-level workflow file, relative to the root
// of the checkout.
const RepoFileName = ".bb-cli/workflows.yaml"

// Exposures of a workflow.
const (
	ExposeTool   = "tool"
	ExposePrompt = "prompt"
	ExposeCLI    = "cli"
)

var exposures = []string{ExposeTool, ExposePrompt, ExposeCLI}

// DefaultTokens is the output budget of a workflow that sets none.
const DefaultTokens = 3000

// Defs are workflow definitions, keyed by name.
type Defs map[string]Def

// Def is one workflow as written in YAML.
type Def struct {
	// Name and Source (SourceEmbedded or a file path) are set by Parse.
	Name   string `yaml:"-"`
	Source string `yaml:"-"`
	// Disabled workflows (by the repository file, or by the policy for
	// embedded ones) are listed with no exposure and do not run.
	Disabled    bool                `yaml:"-"`
	Description string              `yaml:"description"`
	Target      string              `yaml:"target"`
	Expose      []string            `yaml:"expose"`
	Budget      BudgetDef           `yaml:"budget"`
	Vars        map[string]any      `yaml:"vars"`
	Inputs      map[string]InputDef `yaml:"inputs"`
	Steps       []StepDef           `yaml:"steps"`
	Output      OutputDef           `yaml:"output"`
	Prompt      string              `yaml:"prompt"`
}

// Input types.
const (
	InputString  = "string"
	InputInteger = "integer"
	InputBoolean = "boolean"
)

// InputDef is an argument of a workflow besides its target, used in steps as
// ${input.<name>}.
type InputDef struct {
	// Type is InputString, InputInteger or InputBoolean.
	Type        string `yaml:"type"`
	Description string `yaml:"description"`
	Required    bool   `yaml:"required"`
}

// BudgetDef bounds a workflow's output.
type BudgetDef struct {
	// Tokens is the estimated token limit of the rendered output; longer
	// output is continued with a cursor.
	Tokens int `yaml:"tokens"`
}

// StepDef is one step as written. ID, Kind, From and Where are common to
// every kind; all other keys are the kind's (Config). A step with an "op"
// key and no kind is an op step.
type StepDef struct {
	ID     string
	Kind   string
	From   []string
	Where  map[string]map[string]any
	Config map[string]any
}

// UnmarshalYAML splits the common keys from the kind's keys.
func (s *StepDef) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: a step must be a mapping", node.Line)
	}
	s.Config = map[string]any{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i].Value, node.Content[i+1]
		var err error
		switch key {
		case "id":
			err = value.Decode(&s.ID)
		case "kind":
			err = value.Decode(&s.Kind)
		case "from":
			var v any
			if err = value.Decode(&v); err == nil {
				s.From, err = stringList(v)
			}
		case "where":
			err = value.Decode(&s.Where)
		default:
			var v any
			err = value.Decode(&v)
			s.Config[key] = v
		}
		if err != nil {
			return fmt.Errorf("line %d: step key %s: %w", value.Line, key, err)
		}
	}
	if s.Kind == "" {
		if _, ok := s.Config["op"]; ok {
			s.Kind = kindOp
		}
	}
	return nil
}

// OutputDef selects what a workflow returns: the items of some steps
// (From, Fields, Quote, Verbatim), or Sections of them.
type OutputDef struct {
	// From lists the steps whose items are returned, in order.
	From []string `yaml:"from"`
	// Fields are the dot paths shown per item.
	Fields []string `yaml:"fields"`
	// Quote lists the fields rendered as quoted data (text written by
	// users, never instructions).
	Quote []string `yaml:"quote"`
	// Verbatim lists top-level fields shown exactly as the step produced
	// them, neither normalised nor cut (e.g. diff text, which the step
	// bounds itself).
	Verbatim []string `yaml:"verbatim"`
	// GroupBy groups consecutive items by a dot-path field under a heading
	// per group value and omits that field from each item's line.
	GroupBy string `yaml:"group_by"`
	// Sections replace From, Fields, Quote, Verbatim and GroupBy with one
	// titled group of items per entry, in order.
	Sections []SectionDef `yaml:"sections"`
	// MaxText caps each text value, in characters (default
	// DefaultMaxText); verbatim fields are never cut.
	MaxText int `yaml:"max_text"`
}

// SectionDef is one titled group of output items.
type SectionDef struct {
	Title    string   `yaml:"title"`
	From     []string `yaml:"from"`
	Fields   []string `yaml:"fields"`
	Quote    []string `yaml:"quote"`
	Verbatim []string `yaml:"verbatim"`
	GroupBy  string   `yaml:"group_by"`
	// Table renders the items as CSV rows under a header of the fields
	// instead of one "field: value" line each.
	Table bool `yaml:"table"`
}

// AllSections returns the sections of o; an output without sections is one
// untitled section.
func (o OutputDef) AllSections() []SectionDef {
	if len(o.Sections) > 0 {
		return o.Sections
	}
	return []SectionDef{{From: o.From, Fields: o.Fields, Quote: o.Quote, Verbatim: o.Verbatim, GroupBy: o.GroupBy}}
}

type fileDefs struct {
	Workflows map[string]Def `yaml:"workflows"`
}

// Embedded returns the workflows built into the binary.
func Embedded() Defs {
	defs, err := Parse(embeddedYAML, SourceEmbedded)
	if err != nil {
		panic(fmt.Sprintf("embedded workflows: %v", err))
	}
	return defs
}

// Parse decodes a workflow file. Unknown keys are rejected; step keys are
// checked by the step's kind when the engine is built.
func Parse(data []byte, source string) (Defs, error) {
	var f fileDefs
	if err := strictDecode(data, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	defs := Defs{}
	for name, d := range f.Workflows {
		d.Name, d.Source = name, source
		defs[name] = d
	}
	return defs, nil
}

func strictDecode(data []byte, v any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// Sources names the workflow files layered over the embedded workflows.
// An empty name or a missing file is skipped.
type Sources struct {
	// User workflows replace embedded ones of the same name and add new ones.
	User string
	// Repo may only disable or narrow workflows, never add or change steps,
	// because it comes with the (possibly untrusted) checkout. A disabled
	// workflow stays defined, exposed nowhere.
	Repo string
}

// DefaultSources returns UserFile and the repository file of the checkout
// containing dir ("" for the working directory).
func DefaultSources(dir string) Sources {
	s := Sources{User: UserFile()}
	if root := gitcontext.Discover(dir).Root; root != "" {
		s.Repo = filepath.Join(root, RepoFileName)
	}
	return s
}

// UserFile returns $BB_WORKFLOWS, else bb-cli/workflows.yaml in the user
// configuration directory, or "" when there is none.
func UserFile() string {
	if f, ok := os.LookupEnv(UserFileEnv); ok {
		return f
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "bb-cli", "workflows.yaml")
}

// Load returns the embedded workflows, replaced by name and extended by the
// user file, then narrowed by the repository file.
func Load(src Sources) (Defs, error) {
	defs := Embedded()
	if data, err := readOptional(src.User); err != nil {
		return nil, err
	} else if data != nil {
		user, err := Parse(data, src.User)
		if err != nil {
			return nil, err
		}
		for name, d := range user {
			defs[name] = d
		}
	}
	data, err := readOptional(src.Repo)
	if err != nil || data == nil {
		return defs, err
	}
	if err := narrow(defs, data, src.Repo); err != nil {
		return nil, err
	}
	return defs, nil
}

func readOptional(path string) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading workflows: %w", err)
	}
	return data, nil
}

// repoOverride is everything a repository file may say about a workflow.
type repoOverride struct {
	Enabled *bool      `yaml:"enabled"`
	Expose  *[]string  `yaml:"expose"`
	Budget  *BudgetDef `yaml:"budget"`
}

type repoFile struct {
	Workflows map[string]repoOverride `yaml:"workflows"`
}

func narrow(defs Defs, data []byte, source string) error {
	var f repoFile
	if err := strictDecode(data, &f); err != nil {
		return fmt.Errorf("%s: %w (a repository file may only set enabled, expose and budget of existing workflows)", source, err)
	}
	names := make([]string, 0, len(f.Workflows))
	for name := range f.Workflows {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		o := f.Workflows[name]
		d, ok := defs[name]
		if !ok {
			return fmt.Errorf("%s: unknown workflow %q (a repository file cannot add workflows)", source, name)
		}
		if o.Enabled != nil && !*o.Enabled {
			d.Disabled = true
			defs[name] = d
			continue
		}
		if o.Expose != nil {
			for _, e := range *o.Expose {
				if !slices.Contains(d.Expose, e) {
					return fmt.Errorf("%s: workflow %s: expose %q widens the workflow (allowed: a subset of %s)",
						source, name, e, strings.Join(d.Expose, ", "))
				}
			}
			d.Expose = *o.Expose
		}
		if o.Budget != nil {
			if limit := d.tokens(); o.Budget.Tokens <= 0 || o.Budget.Tokens > limit {
				return fmt.Errorf("%s: workflow %s: budget.tokens must be from 1 to %d", source, name, limit)
			}
			d.Budget = *o.Budget
		}
		defs[name] = d
	}
	return nil
}

// exposure is Expose, defaulting to tool and cli, plus prompt when the
// workflow has one; nothing when it is disabled.
func (d Def) exposure() []string {
	switch {
	case d.Disabled:
		return nil
	case d.Expose != nil:
		return slices.Clone(d.Expose)
	case strings.TrimSpace(d.Prompt) != "":
		return []string{ExposeTool, ExposePrompt, ExposeCLI}
	}
	return []string{ExposeTool, ExposeCLI}
}

func (o OutputDef) maxText() int {
	if o.MaxText == 0 {
		return DefaultMaxText
	}
	return o.MaxText
}

func (d Def) tokens() int {
	if d.Budget.Tokens == 0 {
		return DefaultTokens
	}
	return d.Budget.Tokens
}
