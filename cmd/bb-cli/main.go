// bb-cli is a command-line interface for Bitbucket Cloud pull requests.
//
// Install:
//
//	go install github.com/FabianSchurig/bitbucket-cli/cmd/bb-cli@latest
//
// Authentication:
//
//	API token (recommended):
//	  export BITBUCKET_USERNAME=myuser
//	  export BITBUCKET_TOKEN=<token>
//
//	Repository/workspace access token:
//	  export BITBUCKET_TOKEN=<token>
package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/fatih/color"
	"github.com/spf13/cobra"

	"github.com/FabianSchurig/bitbucket-cli/internal/commands"
)

// Set via ldflags at build time (see goreleaser.yaml).
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func fullVersion() string {
	return fmt.Sprintf("%s (commit: %s, built: %s)", version, commit, date)
}

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

// run executes bb-cli with args and returns the process exit code
// (see commands.ExitCode). Errors are written to stderr.
func run(args []string, stderr io.Writer) int {
	rootCmd := newRootCmd()
	rootCmd.SetArgs(args)
	rootCmd.SetErr(stderr)
	err := rootCmd.Execute()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
	}
	return commands.ExitCode(err)
}

func newRootCmd() *cobra.Command {
	rootCmd := &cobra.Command{
		Use:     "bb-cli",
		Short:   "Bitbucket CLI",
		Version: fullVersion(),
		// main prints the error once; usage is only shown for flag errors,
		// which cobra reports before PersistentPreRun runs.
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return commands.CheckOutputFlag()
		},
		Long: `bb-cli is a command-line interface for Bitbucket Cloud.

Set authentication environment variables before running:
  API token (recommended):
    BITBUCKET_USERNAME    your Bitbucket username
    BITBUCKET_TOKEN       your API token

  Repository/workspace access token:
    BITBUCKET_TOKEN       your repository or workspace access token (Bearer)

  Internal API (e.g. project-branch-restrictions, /!api/internal/...):
    BITBUCKET_CSRF_TOKEN           value of the csrftoken cookie
    BITBUCKET_CLOUD_SESSION_TOKEN  value of the cloud.session.token cookie
  Internal endpoints reject Basic Auth — both cookies above are required.`,
	}

	setColoredHelp(rootCmd)
	rootCmd.SetFlagErrorFunc(commands.FlagErrorFunc)
	rootCmd.ValidArgsFunction = commands.CompleteSubcommandAliases

	prCmd := commands.NewPRCommand()
	commands.AddOutputFlag(prCmd)

	hooksCmd := commands.NewHooksCommand()
	commands.AddOutputFlag(hooksCmd)

	searchCmd := commands.NewSearchCommand()
	commands.AddOutputFlag(searchCmd)

	refsCmd := commands.NewRefsCommand()
	commands.AddOutputFlag(refsCmd)

	commitsCmd := commands.NewCommitsCommand()
	commands.AddOutputFlag(commitsCmd)

	reportsCmd := commands.NewReportsCommand()
	commands.AddOutputFlag(reportsCmd)

	reposCmd := commands.NewReposCommand()
	commands.AddOutputFlag(reposCmd)

	workspacesCmd := commands.NewWorkspacesCommand()
	commands.AddOutputFlag(workspacesCmd)

	projectsCmd := commands.NewProjectsCommand()
	commands.AddOutputFlag(projectsCmd)

	pipelinesCmd := commands.NewPipelinesCommand()
	commands.AddOutputFlag(pipelinesCmd)

	snippetsCmd := commands.NewSnippetsCommand()
	commands.AddOutputFlag(snippetsCmd)

	deploymentsCmd := commands.NewDeploymentsCommand()
	commands.AddOutputFlag(deploymentsCmd)

	branchRestrictionsCmd := commands.NewBranchRestrictionsCommand()
	commands.AddOutputFlag(branchRestrictionsCmd)

	projectBranchRestrictionsCmd := commands.NewProjectBranchRestrictionsCommand()
	commands.AddOutputFlag(projectBranchRestrictionsCmd)

	branchingModelCmd := commands.NewBranchingModelCommand()
	commands.AddOutputFlag(branchingModelCmd)

	commitStatusesCmd := commands.NewCommitStatusesCommand()
	commands.AddOutputFlag(commitStatusesCmd)

	downloadsCmd := commands.NewDownloadsCommand()
	commands.AddOutputFlag(downloadsCmd)

	usersCmd := commands.NewUsersCommand()
	commands.AddOutputFlag(usersCmd)

	propertiesCmd := commands.NewPropertiesCommand()
	commands.AddOutputFlag(propertiesCmd)

	addonCmd := commands.NewAddonCommand()
	commands.AddOutputFlag(addonCmd)

	rootCmd.AddCommand(
		prCmd, hooksCmd, searchCmd, refsCmd, commitsCmd, reportsCmd,
		reposCmd, workspacesCmd, projectsCmd, pipelinesCmd,
		snippetsCmd, deploymentsCmd,
		branchRestrictionsCmd, projectBranchRestrictionsCmd,
		branchingModelCmd, commitStatusesCmd,
		downloadsCmd, usersCmd, propertiesCmd, addonCmd,
		commands.NewWorkflowCommand(),
	)
	return rootCmd
}

func setColoredHelp(cmd *cobra.Command) {
	bold := color.New(color.Bold).SprintFunc()
	yellow := color.New(color.FgYellow).SprintFunc()
	cyan := color.New(color.FgCyan).SprintFunc()

	cobra.AddTemplateFunc("bold", bold)
	cobra.AddTemplateFunc("yellow", yellow)
	cobra.AddTemplateFunc("cyan", cyan)
	cobra.AddTemplateFunc("aliasHint", func(aliases []string) string {
		switch len(aliases) {
		case 0:
			return ""
		case 1:
			return " (alias: " + aliases[0] + ")"
		default:
			return " (aliases: " + strings.Join(aliases, ", ") + ")"
		}
	})

	cmd.SetUsageTemplate(`{{bold "Usage:"}}{{if .Runnable}}
  {{yellow .UseLine}}{{end}}{{if .HasAvailableSubCommands}}
  {{yellow .CommandPath}} [command]{{end}}{{if gt (len .Aliases) 0}}

{{bold "Aliases:"}} {{.NameAndAliases}}{{end}}{{if .HasAvailableSubCommands}}{{$cmds := .Commands}}{{if eq (len .Groups) 0}}

{{bold "Available Commands:"}}{{range $cmds}}{{if (or .IsAvailableCommand (eq .Name "help"))}}
  {{cyan (rpad .Name .NamePadding)}} {{.Short}}{{aliasHint .Aliases}}{{end}}{{end}}{{else}}{{range $group := .Groups}}

{{bold .Title}}{{range $cmds}}{{if (and (eq .GroupID $group.ID) (or .IsAvailableCommand (eq .Name "help")))}}
  {{cyan (rpad .Name .NamePadding)}} {{.Short}}{{aliasHint .Aliases}}{{end}}{{end}}{{end}}{{if not .AllChildCommandsHaveGroup}}

{{bold "Additional Commands:"}}{{range $cmds}}{{if (and (eq .GroupID "") (or .IsAvailableCommand (eq .Name "help")))}}
  {{cyan (rpad .Name .NamePadding)}} {{.Short}}{{aliasHint .Aliases}}{{end}}{{end}}{{end}}{{end}}{{end}}{{if .HasAvailableLocalFlags}}

{{bold "Flags:"}}
{{.LocalFlags.FlagUsages | trimTrailingWhitespaces}}{{end}}{{if .HasAvailableInheritedFlags}}

{{bold "Global Flags:"}}
{{.InheritedFlags.FlagUsages | trimTrailingWhitespaces}}{{end}}{{if .HasHelpSubCommands}}

Additional help topics:{{range .Commands}}{{if .IsAdditionalHelpTopicCommand}}
  {{rpad .CommandPath .CommandPathPadding}} {{.Short}}{{end}}{{end}}{{end}}{{if .HasAvailableSubCommands}}

Use "{{yellow (print .CommandPath " [command] --help")}}" for more information about a command.{{end}}
`)
}
