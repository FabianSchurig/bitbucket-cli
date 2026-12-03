package commands

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
	"github.com/FabianSchurig/bitbucket-cli/internal/tokenbudget"
	"github.com/FabianSchurig/bitbucket-cli/internal/workflow"
)

// NewWorkflowCommand returns `bb-cli wf`: one subcommand per workflow exposed
// to the CLI, plus validate and explain. Workflows are loaded from the
// embedded definitions, the user file and the repository file of the
// working directory; when those are invalid, the embedded workflows are
// listed and every workflow command reports the error.
func NewWorkflowCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "wf",
		Aliases: []string{"workflow"},
		Short:   "Run workflows: composite commands declared as data",
		Long: `Run workflows: composite commands declared as data (see docs/workflows.md).

A workflow infers its target from the git checkout — workspace and repository
from the origin remote, the pull request from the open pull request of the
current branch — runs its steps and prints a compact result. Flags override
what is inferred.`,
		RunE:              helpOrUnknownSubcommand,
		ValidArgsFunction: CompleteSubcommandAliases,
	}
	defs, loadErr := workflow.Load(workflow.DefaultSources(""))
	var specs []workflow.Spec
	if loadErr == nil {
		var e *workflow.Engine
		if e, loadErr = workflow.New(defs, workflow.Deps{Catalog: catalog.Default()}); loadErr == nil {
			specs = e.List()
		}
	}
	if loadErr != nil {
		defs = workflow.Embedded()
		e, err := workflow.New(defs, workflow.Deps{Catalog: catalog.Default()})
		if err != nil {
			panic(fmt.Sprintf("embedded workflows: %v", err))
		}
		specs = e.List()
	}

	for _, spec := range specs {
		if spec.Exposes(workflow.ExposeCLI) {
			cmd.AddCommand(newRunCommand(spec, defs, loadErr))
		}
	}
	cmd.AddCommand(newValidateCommand(), newExplainCommand(specs, loadErr))
	return cmd
}

// cliName is the command name of a workflow: triage_pr_comments →
// triage-pr-comments.
func cliName(name string) string {
	return strings.ReplaceAll(name, "_", "-")
}

func newRunCommand(spec workflow.Spec, defs workflow.Defs, loadErr error) *cobra.Command {
	var args workflow.Args
	var trace bool
	var yes bool
	strInputs := map[string]*string{}
	intInputs := map[string]*int{}
	boolInputs := map[string]*bool{}
	cmd := &cobra.Command{
		Use:   cliName(spec.Name),
		Short: firstSentence(spec.Description),
		Long:  spec.Description + "\n\n" + targetHelp(spec.Target),
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if loadErr != nil {
				return loadErr
			}
			c, err := client.NewClient()
			if err != nil {
				return err
			}
			e, err := workflow.New(defs, workflow.Deps{Catalog: catalog.Default(), Client: c})
			if err != nil {
				return err
			}
			args.Inputs = map[string]any{}
			for _, in := range spec.Inputs {
				if !cmd.Flags().Changed(cliName(in.Name)) {
					continue
				}
				switch in.Type {
				case workflow.InputInteger:
					args.Inputs[in.Name] = *intInputs[in.Name]
				case workflow.InputBoolean:
					args.Inputs[in.Name] = *boolInputs[in.Name]
				default:
					args.Inputs[in.Name] = *strInputs[in.Name]
				}
			}
			res, err := runWorkflowWithConfirm(cmd, e, spec.Name, args, yes, trace)
			if err != nil {
				return err
			}
			_, err = io.WriteString(cmd.OutOrStdout(), res.Text)
			return err
		},
	}
	f := cmd.Flags()
	if spec.Target != workflow.TargetNone {
		f.StringVar(&args.Workspace, "workspace", "", "Workspace (default: from the git remote or BITBUCKET_WORKSPACE)")
		f.StringVar(&args.RepoSlug, "repo-slug", "", "Repository slug (default: from the git remote or BITBUCKET_REPO_SLUG)")
		f.StringVar(&args.Branch, "branch", "", "Branch (default: the checked-out branch)")
	}
	if spec.Target == workflow.TargetPR {
		f.IntVar(&args.PullRequestID, "pull-request-id", 0, "Pull request ID (default: the open pull request of --branch)")
	}
	for _, in := range spec.Inputs {
		flagName := cliName(in.Name)
		switch in.Type {
		case workflow.InputInteger:
			intInputs[in.Name] = f.Int(flagName, 0, in.Description)
		case workflow.InputBoolean:
			boolInputs[in.Name] = f.Bool(flagName, false, in.Description)
		default:
			strInputs[in.Name] = f.String(flagName, "", in.Description)
		}
	}
	if spec.Tier != catalog.TierRead {
		f.BoolVar(&yes, "yes", false, "Skip confirmation prompt and execute the planned actions")
	} else {
		f.StringVar(&args.Cursor, "cursor", "", "Continue a result from the cursor of its last line")
	}
	f.BoolVar(&trace, "trace", false, "Print each step's operation, requests, bytes, tokens and duration to stderr")
	return cmd
}

func readYesNo(r io.Reader) (bool, error) {
	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("reading confirmation: %w", err)
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes", nil
}

// loadWorkflowEngine loads workflow definitions from default sources and
// builds an engine backed by a freshly configured Bitbucket client.
func loadWorkflowEngine() (*workflow.Engine, error) {
	defs, err := workflow.Load(workflow.DefaultSources(""))
	if err != nil {
		return nil, err
	}
	c, err := client.NewClient()
	if err != nil {
		return nil, err
	}
	return workflow.New(defs, workflow.Deps{Catalog: catalog.Default(), Client: c})
}

// runWorkflowWithConfirm executes workflow name on e, prompting y/N on stderr
// when the engine returns a write plan (unless yes is set), printing the step
// trace when trace is set, and mapping workflow input/target errors to
// UsageError.
func runWorkflowWithConfirm(cmd *cobra.Command, e *workflow.Engine, name string, args workflow.Args, yes, trace bool) (workflow.Result, error) {
	res, err := e.Run(cmd.Context(), name, args)
	if err == nil && res.Plan != nil {
		if !yes {
			_, _ = io.WriteString(cmd.ErrOrStderr(), res.Plan.Format(res.Target, false))
			_, _ = io.WriteString(cmd.ErrOrStderr(), "\nProceed? [y/N]: ")
			ok, readErr := readYesNo(cmd.InOrStdin())
			if readErr != nil {
				return res, readErr
			}
			if !ok {
				_, _ = io.WriteString(cmd.ErrOrStderr(), "Aborted.\n")
				return res, errors.New("aborted")
			}
		}
		args.Confirm = res.Plan.Token
		res, err = e.Run(cmd.Context(), name, args)
		if err == nil && res.Plan != nil {
			_, _ = io.WriteString(cmd.ErrOrStderr(), res.Plan.Format(res.Target, false))
			return res, fmt.Errorf("confirmation rejected: %s", res.Plan.Rejected)
		}
	}
	if trace {
		writeTrace(cmd.ErrOrStderr(), res)
	}
	if err != nil {
		return res, runError(err)
	}
	return res, nil
}

// runError marks errors the caller fixes by passing flags as usage errors.
func runError(err error) error {
	var amb *workflow.AmbiguousTargetError
	if errors.As(err, &amb) ||
		errors.Is(err, workflow.ErrNoTarget) ||
		errors.Is(err, workflow.ErrMissingInput) ||
		errors.Is(err, workflow.ErrInvalidInput) ||
		errors.Is(err, handlers.ErrInvalidCursor) {
		return &UsageError{Err: err}
	}
	return err
}

func targetHelp(target string) string {
	switch target {
	case workflow.TargetPR:
		return "Target: a pull request. --workspace and --repo-slug default to the git remote; --pull-request-id defaults to " +
			"the open pull request of --branch (the checked-out branch). Several open pull requests for the branch are an error."
	case workflow.TargetRepo:
		return "Target: a repository. --workspace and --repo-slug default to the git remote, --branch to the checked-out branch."
	}
	return "Target: none."
}

func firstSentence(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if i := strings.Index(s, ". "); i >= 0 {
		return s[:i]
	}
	return strings.TrimSuffix(s, ".")
}

func writeTrace(w io.Writer, res workflow.Result) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "STEP\tKIND\tOP\tREQUESTS\tBYTES\tTOKENS\tITEMS\tDURATION")
	for _, t := range res.Trace {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%d\t%d\t%s\n",
			t.Step, t.Kind, dash(t.Op), t.Requests, t.Bytes, t.Tokens, t.Items, t.Duration.Round(time.Millisecond))
	}
	if res.Text != "" {
		_, _ = fmt.Fprintf(tw, "output\t\t-\t0\t%d\t%d\t%d\t\n", len(res.Text), tokenbudget.EstimateTokens([]byte(res.Text)), len(res.Data))
	}
	_ = tw.Flush()
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func newValidateCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "validate [file]",
		Short: "Check the workflow definitions",
		Long: `Check the workflow definitions: the embedded workflows, the user file
($BB_WORKFLOWS or bb-cli/workflows.yaml in the user configuration directory)
and the repository file (.bb-cli/workflows.yaml). A file argument replaces the
user file, so CI can check a workflow file before it is installed.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, files []string) error {
			src := workflow.DefaultSources("")
			if len(files) == 1 {
				if _, err := os.Stat(files[0]); err != nil {
					return err
				}
				src.User = files[0]
			}
			defs, err := workflow.Load(src)
			if err != nil {
				return err
			}
			e, err := workflow.New(defs, workflow.Deps{Catalog: catalog.Default()})
			if err != nil {
				return err
			}
			var names []string
			for _, s := range e.List() {
				names = append(names, s.Name)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "ok: %d workflows: %s\n", len(names), strings.Join(names, ", "))
			return err
		},
	}
}

func newExplainCommand(specs []workflow.Spec, loadErr error) *cobra.Command {
	return &cobra.Command{
		Use:   "explain <workflow>",
		Short: "Show the static plan of a workflow",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if loadErr != nil {
				return loadErr
			}
			name := strings.ReplaceAll(args[0], "-", "_")
			for _, s := range specs {
				if s.Name == name {
					_, err := io.WriteString(cmd.OutOrStdout(), explain(s))
					return err
				}
			}
			var valid []string
			for _, s := range specs {
				valid = append(valid, cliName(s.Name))
			}
			return usageErrorf("unknown workflow %q (valid: %s)", args[0], strings.Join(valid, ", "))
		},
	}
}

func explain(s workflow.Spec) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s\n\n", s.Name, s.Description)
	fmt.Fprintf(&b, "source:  %s\n", s.Source)
	fmt.Fprintf(&b, "target:  %s\n", dash(s.Target))
	if s.Target == workflow.TargetPR {
		b.WriteString("         workspace, repo_slug from the git remote; pull_request_id from listPullRequests\n" +
			"         q=source.branch.name=\"<branch>\" AND state=\"OPEN\" (exactly one match)\n")
	}
	fmt.Fprintf(&b, "tier:    %s\n", s.Tier)
	fmt.Fprintf(&b, "expose:  %s\n", strings.Join(s.Expose, ", "))
	fmt.Fprintf(&b, "budget:  %d tokens\n", s.Tokens)
	if len(s.Inputs) > 0 {
		b.WriteString("\ninputs:\n")
		for _, in := range s.Inputs {
			req := ""
			if in.Required {
				req = ", required"
			}
			fmt.Fprintf(&b, "  --%s (%s%s): %s\n", cliName(in.Name), in.Type, req, in.Description)
		}
	}
	b.WriteString("\nsteps:\n")
	for i, st := range s.Steps {
		head := st.Kind
		for _, op := range st.Ops {
			head += fmt.Sprintf(" %s: %s %s", op.ID, op.Method, op.Path)
		}
		if len(st.From) > 0 {
			head += ", from " + strings.Join(st.From, ", ")
		}
		fmt.Fprintf(&b, "  %d. %s (%s)\n", i+1, st.ID, head)
		for _, w := range st.Where {
			fmt.Fprintf(&b, "     where %s\n", w)
		}
		if st.Explain != "" {
			fmt.Fprintf(&b, "     %s\n", st.Explain)
		}
	}
	if len(s.Output.Sections) > 0 {
		b.WriteString("\noutput:\n")
		for _, sec := range s.Output.Sections {
			fmt.Fprintf(&b, "  %s: %s — fields %s", sec.Title, strings.Join(sec.From, ", "), strings.Join(sec.Fields, ", "))
			if sec.Table {
				b.WriteString(" (table)")
			}
			if sec.GroupBy != "" {
				fmt.Fprintf(&b, "; grouped by %s", sec.GroupBy)
			}
			if len(sec.Quote) > 0 {
				fmt.Fprintf(&b, "; quoted %s", strings.Join(sec.Quote, ", "))
			}
			if len(sec.Verbatim) > 0 {
				fmt.Fprintf(&b, "; verbatim %s", strings.Join(sec.Verbatim, ", "))
			}
			b.WriteString("\n")
		}
	} else {
		fmt.Fprintf(&b, "\noutput:  %s — fields %s", strings.Join(s.Output.From, ", "), strings.Join(s.Output.Fields, ", "))
		if s.Output.GroupBy != "" {
			fmt.Fprintf(&b, "; grouped by %s", s.Output.GroupBy)
		}
		if len(s.Output.Quote) > 0 {
			fmt.Fprintf(&b, "; quoted %s", strings.Join(s.Output.Quote, ", "))
		}
		if len(s.Output.Verbatim) > 0 {
			fmt.Fprintf(&b, "; verbatim %s", strings.Join(s.Output.Verbatim, ", "))
		}
		b.WriteString("\n")
	}
	return b.String()
}
