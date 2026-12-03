package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
	"github.com/FabianSchurig/bitbucket-cli/internal/operation"
	"github.com/FabianSchurig/bitbucket-cli/internal/output"
	"github.com/FabianSchurig/bitbucket-cli/internal/workflow"
)

// extraCommands returns hand-written everyday commands attached to a
// generated command group.
func extraCommands(groupUse string) []*cobra.Command {
	switch groupUse {
	case "pr":
		return []*cobra.Command{newPRCheckoutCommand(), newPRCreateCommand()}
	case "pipelines":
		return []*cobra.Command{newPipelineLogsCommand()}
	default:
		return nil
	}
}

// ─── bb-cli pr checkout ──────────────────────────────────────────────────────

func newPRCheckoutCommand() *cobra.Command {
	var workspace, repoSlug, remote, worktreeDir string
	var worktree bool

	cmd := &cobra.Command{
		Use:     "checkout <pull-request-id>",
		Aliases: []string{"co"},
		Short:   "Fetch a pull request's source branch and check it out locally",
		Long: `Fetch the source branch of a pull request from Bitbucket and check it out
in the local git repository.

Workspace and repository are inferred from the origin remote (or
BITBUCKET_WORKSPACE / BITBUCKET_REPO_SLUG) unless overridden with flags.

Refuses when the working tree has uncommitted changes. Pass --worktree (or
--worktree-dir) to check out the pull request into a new linked git worktree
without modifying your current working tree.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			prID, err := strconv.Atoi(args[0])
			if err != nil || prID <= 0 {
				return usageErrorf("pull request ID must be a positive integer, got %q", args[0])
			}
			if worktreeDir != "" {
				worktree = true
			}

			op, ok := findOperation(groupPR, "getAPullRequest")
			if !ok {
				return errors.New("getAPullRequest operation not found in command table")
			}
			names := flagsFor(op)
			opArgs := operation.Args{Values: map[string]operation.Arg{
				names.params["pull_request_id"]: operation.Value(prID),
			}}
			if cmd.Flags().Changed("workspace") {
				opArgs.Values[names.params["workspace"]] = operation.Value(workspace)
			}
			if cmd.Flags().Changed("repo-slug") {
				opArgs.Values[names.params["repo_slug"]] = operation.Value(repoSlug)
			}

			req, err := operation.Build(op.Def, opArgs, operation.Options{
				ParamKey:  func(name string) string { return names.params[name] },
				InferRepo: handlers.InferRepoContext,
			})
			if err != nil {
				var missing *operation.MissingParamError
				if errors.As(err, &missing) {
					return usageErrorf("--%s is required", missing.Key)
				}
				return &UsageError{Err: err}
			}

			c, err := client.NewClient()
			if err != nil {
				return err
			}
			res, err := handlers.Retrieve(cmd.Context(), c, req, handlers.Unlimited, "")
			if err != nil {
				return err
			}

			branch := lookupPathString(res.Value, "source.branch.name")
			if branch == "" {
				return fmt.Errorf("pull request #%d has no source branch", prID)
			}
			sourceRepo := lookupPathString(res.Value, "source.repository.full_name")
			sourceCommit := lookupPathString(res.Value, "source.commit.hash")

			coRes, err := workflow.GitCheckout(cmd.Context(), workflow.GitCheckoutOptions{
				Remote:         remote,
				Branch:         branch,
				ExpectedRepo:   sourceRepo,
				ExpectedCommit: sourceCommit,
				Worktree:       worktree,
				WorktreeDir:    worktreeDir,
				Label:          fmt.Sprintf("pr-%d", prID),
			})
			if err != nil {
				return err
			}

			if cmd.Flags().Changed(outputFlagName) && output.Format == "json" {
				payload := map[string]any{
					"pull_request_id": prID,
					"branch":          coRes.Branch,
					"remote":          coRes.Remote,
					"commit":          coRes.Commit,
				}
				if coRes.WorktreeDir != "" {
					payload["worktree_dir"] = coRes.WorktreeDir
				}
				return writeJSON(cmd.OutOrStdout(), payload)
			}

			if coRes.WorktreeDir != "" {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Checked out pull request #%d (branch %s) in worktree %s\n",
					prID, coRes.Branch, coRes.WorktreeDir)
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Checked out pull request #%d (branch %s)\n", prID, coRes.Branch)
			return err
		},
	}

	f := cmd.Flags()
	f.StringVar(&workspace, "workspace", "", "Workspace (default: from the git remote or BITBUCKET_WORKSPACE)")
	f.StringVar(&repoSlug, "repo-slug", "", "Repository slug (default: from the git remote or BITBUCKET_REPO_SLUG)")
	f.StringVar(&remote, "remote", "origin", "Git remote to fetch the source branch from")
	f.BoolVar(&worktree, "worktree", false, "Check out the branch in a new linked git worktree")
	f.StringVar(&worktreeDir, "worktree-dir", "", "Directory for the new worktree (implies --worktree)")
	return cmd
}

// ─── bb-cli pr create ────────────────────────────────────────────────────────

func newPRCreateCommand() *cobra.Command {
	var (
		fill              bool
		title             string
		description       string
		destination       string
		closeSourceBranch bool
		draft             bool
		yes               bool
		trace             bool
		workspace         string
		repoSlug          string
		branch            string
	)

	cmd := &cobra.Command{
		Use:   "create",
		Short: "Push the current branch and open a pull request",
		Long: `Push the current branch to origin and open a pull request via the open_pr
workflow, showing the planned git push and API request for confirmation before
making any remote changes.

Pass --fill to run prepare_pr_context first and pre-fill the title, description
and destination branch from local commits, the Jira key in the branch name and
the repository's main branch. Explicit --title, --description and --destination
flags override the pre-filled values.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !fill && strings.TrimSpace(title) == "" {
				return usageErrorf("either --title or --fill is required")
			}

			e, err := loadWorkflowEngine()
			if err != nil {
				return err
			}

			if fill {
				prepArgs := workflow.Args{
					Workspace: workspace,
					RepoSlug:  repoSlug,
					Branch:    branch,
					Inputs:    map[string]any{},
				}
				if cmd.Flags().Changed("destination") && destination != "" {
					prepArgs.Inputs["target_branch"] = destination
				}
				prepRes, err := runWorkflowWithConfirm(cmd, e, "prepare_pr_context", prepArgs, yes, trace)
				if err != nil {
					return err
				}
				filled := fillPRFromContext(prepRes.Data)
				if filled.Dirty {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
						"Warning: working tree has uncommitted changes (%s); only committed changes will be pushed.\n",
						filled.UncommittedSummary)
				}
				if !cmd.Flags().Changed("title") {
					title = filled.Title
				}
				if !cmd.Flags().Changed("description") {
					description = filled.Description
				}
				if !cmd.Flags().Changed("destination") && filled.TargetBranch != "" {
					destination = filled.TargetBranch
				}
				if strings.TrimSpace(title) == "" {
					return usageErrorf("could not infer a pull request title from commits or branch; pass --title")
				}
			}

			openArgs := workflow.Args{
				Workspace: workspace,
				RepoSlug:  repoSlug,
				Branch:    branch,
				Inputs: map[string]any{
					"title": title,
				},
			}
			if description != "" || cmd.Flags().Changed("description") {
				openArgs.Inputs["description"] = description
			}
			if destination != "" {
				openArgs.Inputs["target_branch"] = destination
			}
			if cmd.Flags().Changed("close-source-branch") {
				openArgs.Inputs["close_source_branch"] = closeSourceBranch
			}
			if cmd.Flags().Changed("draft") {
				openArgs.Inputs["draft"] = draft
			}

			res, err := runWorkflowWithConfirm(cmd, e, "open_pr", openArgs, yes, trace)
			if err != nil {
				return err
			}

			if cmd.Flags().Changed(outputFlagName) && output.Format == "json" && len(res.Data) > 0 {
				return writeJSON(cmd.OutOrStdout(), res.Data[0])
			}
			_, err = io.WriteString(cmd.OutOrStdout(), formatCreatedPR(res))
			return err
		},
	}

	f := cmd.Flags()
	f.BoolVar(&fill, "fill", false, "Pre-fill title and description from commits and the Jira key via prepare_pr_context")
	f.StringVar(&title, "title", "", "Pull request title (overrides --fill)")
	f.StringVar(&description, "description", "", "Pull request description (overrides --fill)")
	f.StringVar(&destination, "destination", "", "Destination branch (default: repository main branch)")
	f.BoolVar(&closeSourceBranch, "close-source-branch", false, "Close the source branch when the pull request is merged")
	f.BoolVar(&draft, "draft", false, "Open the pull request as a draft")
	f.BoolVar(&yes, "yes", false, "Skip confirmation prompt and execute the planned actions")
	f.StringVar(&workspace, "workspace", "", "Workspace (default: from the git remote or BITBUCKET_WORKSPACE)")
	f.StringVar(&repoSlug, "repo-slug", "", "Repository slug (default: from the git remote or BITBUCKET_REPO_SLUG)")
	f.StringVar(&branch, "branch", "", "Source branch (default: the checked-out branch)")
	f.BoolVar(&trace, "trace", false, "Print each step's operation, requests, bytes, tokens and duration to stderr")
	return cmd
}

type prDraft struct {
	Title              string
	Description        string
	TargetBranch       string
	Dirty              bool
	UncommittedSummary string
}

// fillPRFromContext derives a PR title, markdown description and target branch
// from the output items of the prepare_pr_context workflow.
func fillPRFromContext(data []any) prDraft {
	if len(data) == 0 {
		return prDraft{}
	}
	gitItem, ok := data[0].(map[string]any)
	if !ok {
		return prDraft{}
	}
	branch := lookupPathString(gitItem, "branch")
	jiraKey := lookupPathString(gitItem, "jira_key")
	targetBranch := lookupPathString(gitItem, "target_branch")
	diffSummary := lookupPathString(gitItem, "diff_summary")
	dirty, _ := gitItem["dirty"].(bool)
	uncommitted := lookupPathString(gitItem, "uncommitted_summary")

	commits := parseCommitEntries(gitItem["commits"])
	var baseTitle string
	if len(commits) > 0 {
		// Use the earliest commit on the branch (the primary feature commit);
		// fall back to the newest if its subject was truncated with "…".
		pick := commits[len(commits)-1]
		if strings.HasSuffix(pick.subject, "…") {
			pick = commits[0]
		}
		baseTitle = pick.subject
	}
	if baseTitle == "" {
		baseTitle = humanizeBranch(branch, jiraKey)
	}

	title := baseTitle
	if jiraKey != "" && baseTitle != "" && !strings.Contains(strings.ToUpper(baseTitle), strings.ToUpper(jiraKey)) {
		title = jiraKey + ": " + baseTitle
	} else if jiraKey != "" && baseTitle == "" {
		title = jiraKey
	}

	var sections []string
	if jiraKey != "" {
		sections = append(sections, "Issue: "+jiraKey)
	}
	if len(commits) > 0 {
		var b strings.Builder
		b.WriteString("## Commits")
		for _, c := range commits {
			b.WriteString("\n- ")
			b.WriteString(c.raw)
		}
		sections = append(sections, b.String())
	}
	if diffSummary != "" && !strings.HasPrefix(diffSummary, "no committed file changes") {
		sections = append(sections, "## Changes\n"+diffSummary)
	}

	return prDraft{
		Title:              title,
		Description:        strings.Join(sections, "\n\n"),
		TargetBranch:       targetBranch,
		Dirty:              dirty,
		UncommittedSummary: uncommitted,
	}
}

type commitEntry struct {
	raw     string
	subject string
}

func parseCommitEntries(val any) []commitEntry {
	switch t := val.(type) {
	case []any:
		out := make([]commitEntry, 0, len(t))
		for _, el := range t {
			switch item := el.(type) {
			case map[string]any:
				hash := strings.TrimSpace(lookupPathString(item, "hash"))
				subject := strings.TrimSpace(lookupPathString(item, "subject"))
				if subject == "" && hash == "" {
					continue
				}
				raw := subject
				if hash != "" && subject != "" {
					raw = hash + " " + subject
				} else if hash != "" {
					raw = hash
				}
				out = append(out, commitEntry{raw: raw, subject: subject})
			case string:
				if entry, ok := parseCommitLine(item); ok {
					out = append(out, entry)
				}
			}
		}
		return out
	case string:
		raw := strings.TrimSpace(t)
		if raw == "" {
			return nil
		}
		lines := strings.Split(raw, "\n")
		out := make([]commitEntry, 0, len(lines))
		for _, line := range lines {
			if entry, ok := parseCommitLine(line); ok {
				out = append(out, entry)
			}
		}
		return out
	default:
		return nil
	}
}

func parseCommitLine(line string) (commitEntry, bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return commitEntry{}, false
	}
	subject := line
	if _, rest, ok := strings.Cut(line, " "); ok && strings.TrimSpace(rest) != "" {
		subject = strings.TrimSpace(rest)
	}
	return commitEntry{raw: line, subject: subject}, true
}

func humanizeBranch(branch, jiraKey string) string {
	if branch == "" {
		return ""
	}
	if i := strings.LastIndex(branch, "/"); i >= 0 && i+1 < len(branch) {
		branch = branch[i+1:]
	}
	if jiraKey != "" {
		branch = strings.Replace(branch, jiraKey, "", 1)
	}
	branch = strings.NewReplacer("-", " ", "_", " ").Replace(branch)
	return strings.Join(strings.Fields(branch), " ")
}

func formatCreatedPR(res workflow.Result) string {
	if len(res.Data) == 0 {
		return res.Text
	}
	item := res.Data[0]
	id := lookupPathScalar(item, "id")
	title := lookupPathString(item, "title")
	if id == "" && title == "" {
		return res.Text
	}
	src := lookupPathString(item, "source.branch.name")
	dst := lookupPathString(item, "destination.branch.name")
	href := lookupPathString(item, "links.html.href")

	var b strings.Builder
	fmt.Fprintf(&b, "Created pull request #%s", id)
	if title != "" {
		fmt.Fprintf(&b, ": %s", title)
	}
	if src != "" && dst != "" {
		fmt.Fprintf(&b, " (%s -> %s)", src, dst)
	}
	b.WriteByte('\n')
	if href != "" {
		b.WriteString(href + "\n")
	}
	return b.String()
}

// ─── bb-cli pipeline logs ────────────────────────────────────────────────────

func newPipelineLogsCommand() *cobra.Command {
	var (
		failed    bool
		pipeline  string
		raw       bool
		trace     bool
		workspace string
		repoSlug  string
		branch    string
		cursor    string
	)

	cmd := &cobra.Command{
		Use:   "logs",
		Short: "Inspect failed pipeline logs and test failures",
		Long: `Inspect the logs and test failures of a failed pipeline via the
diagnose_pipeline_failure workflow.

With --failed, selects the latest FAILED or ERROR pipeline of the checked-out
branch (or the UUID passed with --pipeline), prefers published test reports,
and otherwise extracts only the error lines from the tail of each failed step's
log. Pass --raw to print only the extracted log sections without metadata or
quoting.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !failed {
				return usageErrorf("pass --failed to show failed pipeline logs (for a single step log use 'bb-cli pipelines get-pipeline-step-log-for-repository')")
			}
			if raw && cmd.Flags().Changed(outputFlagName) {
				return usageErrorf("--raw cannot be combined with --output")
			}

			e, err := loadWorkflowEngine()
			if err != nil {
				return err
			}

			wfArgs := workflow.Args{
				Workspace: workspace,
				RepoSlug:  repoSlug,
				Branch:    branch,
				Cursor:    cursor,
				Inputs:    map[string]any{},
			}
			if pipeline != "" {
				wfArgs.Inputs["pipeline"] = pipeline
			}

			res, err := runWorkflowWithConfirm(cmd, e, "diagnose_pipeline_failure", wfArgs, false, trace)
			if err != nil {
				return err
			}

			if raw {
				rawOut := formatPipelineLogsRaw(res)
				if rawOut == "" {
					for _, note := range extractWorkflowNotes(res.Text) {
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Note: %s\n", note)
					}
				} else if _, err = io.WriteString(cmd.OutOrStdout(), rawOut); err != nil {
					return err
				}
				if res.Next != "" {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "# more output available — pass --cursor %s\n", res.Next)
				}
				return nil
			}
			if cmd.Flags().Changed(outputFlagName) && output.Format == "json" {
				if err := writeJSON(cmd.OutOrStdout(), res.Data); err != nil {
					return err
				}
				if res.Next != "" {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "# more output available — pass --cursor %s\n", res.Next)
				}
				return nil
			}
			_, err = io.WriteString(cmd.OutOrStdout(), formatPipelineLogsHuman(res))
			return err
		},
	}

	f := cmd.Flags()
	f.BoolVar(&failed, "failed", false, "Show failed steps, failed tests and extracted error logs via diagnose_pipeline_failure")
	f.StringVar(&pipeline, "pipeline", "", "Pipeline UUID (default: the latest FAILED or ERROR pipeline of the branch)")
	f.BoolVar(&raw, "raw", false, "Print only the extracted log sections without headers or quoting")
	f.StringVar(&workspace, "workspace", "", "Workspace (default: from the git remote or BITBUCKET_WORKSPACE)")
	f.StringVar(&repoSlug, "repo-slug", "", "Repository slug (default: from the git remote or BITBUCKET_REPO_SLUG)")
	f.StringVar(&branch, "branch", "", "Branch (default: the checked-out branch)")
	f.StringVar(&cursor, "cursor", "", "Continue a result from the cursor of its last line")
	f.BoolVar(&trace, "trace", false, "Print each step's operation, requests, bytes, tokens and duration to stderr")
	return cmd
}

// formatPipelineLogsRaw extracts the raw log sections from diagnose_pipeline_failure
// items without headers, item numbers or ">" quoting.
func formatPipelineLogsRaw(res workflow.Result) string {
	var blocks []string
	for _, item := range res.Data {
		kind := lookupPathString(item, "kind")
		if kind != "error" && kind != "log_tail" {
			continue
		}
		if ctx := lookupPathString(item, "context"); ctx != "" {
			blocks = append(blocks, strings.TrimRight(ctx, "\n"))
		}
	}
	if len(blocks) == 0 {
		for _, item := range res.Data {
			if lookupPathString(item, "kind") != "test" {
				continue
			}
			if ctx := lookupPathString(item, "context"); ctx != "" {
				blocks = append(blocks, strings.TrimRight(ctx, "\n"))
			}
		}
	}
	if len(blocks) == 0 {
		return ""
	}
	return strings.Join(blocks, "\n") + "\n"
}

// formatPipelineLogsHuman renders diagnose_pipeline_failure's structured items
// in a concise, human-readable layout for terminal use.
func formatPipelineLogsHuman(res workflow.Result) string {
	var b strings.Builder

	pipelineLabel := ""
	for _, item := range res.Data {
		if p := lookupPathString(item, "pipeline"); p != "" {
			pipelineLabel = p
			break
		}
	}
	if pipelineLabel != "" {
		fmt.Fprintf(&b, "Pipeline %s — %s\n", pipelineLabel, res.Target)
	} else {
		fmt.Fprintf(&b, "Pipeline diagnosis — %s\n", res.Target)
	}

	if len(res.Data) == 0 {
		b.WriteString("No failed pipeline steps found.\n")
	}

	for _, item := range res.Data {
		switch lookupPathString(item, "kind") {
		case "step":
			name := lookupPathString(item, "failed_step")
			state := lookupPathString(item, "state")
			var meta []string
			if img := lookupPathString(item, "image"); img != "" {
				meta = append(meta, "image: "+img)
			}
			if src := lookupPathString(item, "source"); src != "" {
				meta = append(meta, "source: "+src)
			}
			if tc := lookupPathString(item, "toolchain"); tc != "" {
				meta = append(meta, "toolchain: "+tc)
			}
			if scanned := lookupPathScalar(item, "scanned_bytes"); scanned != "" {
				if total := lookupPathScalar(item, "log_bytes"); total != "" {
					meta = append(meta, fmt.Sprintf("scanned %s/%s B", scanned, total))
				} else {
					meta = append(meta, fmt.Sprintf("scanned %s B", scanned))
				}
			}
			b.WriteByte('\n')
			fmt.Fprintf(&b, "Step: %s", name)
			if state != "" {
				fmt.Fprintf(&b, " [%s]", state)
			}
			if len(meta) > 0 {
				fmt.Fprintf(&b, " (%s)", strings.Join(meta, ", "))
			}
			b.WriteByte('\n')

		case "error":
			if cmdStr := lookupPathString(item, "command"); cmdStr != "" {
				fmt.Fprintf(&b, "Command: %s\n", cmdStr)
			}
			writeIndentedBlock(&b, lookupPathString(item, "context"))

		case "log_tail":
			b.WriteString("Log tail:\n")
			writeIndentedBlock(&b, lookupPathString(item, "context"))

		case "test":
			testName := lookupPathString(item, "test")
			fmt.Fprintf(&b, "Failed test: %s\n", testName)
			writeIndentedBlock(&b, lookupPathString(item, "context"))
		}
	}

	notes := extractWorkflowNotes(res.Text)
	if len(notes) > 0 {
		b.WriteByte('\n')
		for _, n := range notes {
			fmt.Fprintf(&b, "Note: %s\n", n)
		}
	}
	if res.Next != "" {
		fmt.Fprintf(&b, "\nMore output available — pass --cursor %s\n", res.Next)
	}
	return b.String()
}

func writeIndentedBlock(b *strings.Builder, text string) {
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return
	}
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			b.WriteByte('\n')
		} else {
			b.WriteString("  " + line + "\n")
		}
	}
}

func extractWorkflowNotes(text string) []string {
	var notes []string
	for _, line := range strings.Split(text, "\n") {
		if note, ok := strings.CutPrefix(line, "# note: "); ok && strings.TrimSpace(note) != "" {
			notes = append(notes, strings.TrimSpace(note))
		}
	}
	return notes
}

// ─── Small helpers ───────────────────────────────────────────────────────────

func lookupPath(v any, path string) (any, bool) {
	cur := v
	for _, part := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = m[part]
		if !ok || cur == nil {
			return nil, false
		}
	}
	return cur, true
}

func lookupPathString(v any, path string) string {
	val, ok := lookupPath(v, path)
	if !ok {
		return ""
	}
	s, _ := val.(string)
	return s
}

func lookupPathScalar(v any, path string) string {
	val, ok := lookupPath(v, path)
	if !ok || val == nil {
		return ""
	}
	switch t := val.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		return fmt.Sprint(val)
	}
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
