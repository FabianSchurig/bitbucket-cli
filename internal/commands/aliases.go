package commands

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

// groupAliases maps generated command group names to short/singular aliases.
var groupAliases = map[string][]string{
	"commits":     {"commit"},
	"deployments": {"deployment"},
	"downloads":   {"download"},
	"hooks":       {"hook"},
	"pipelines":   {"pipeline"},
	"projects":    {"project"},
	"refs":        {"ref"},
	"reports":     {"report"},
	"repos":       {"repo"},
	"snippets":    {"snippet"},
	"users":       {"user"},
	"workspaces":  {"workspace"},
}

// operationAliases maps (group Use -> stable OpenAPI operation ID) to short
// everyday aliases. Keyed by operation ID (locked in schema/operation-ids.json)
// so aliases survive schema regeneration.
var operationAliases = map[string]map[string][]string{
	"pr": {
		"listPullRequests":                  {"list", "ls"},
		"getAPullRequest":                   {"view", "get"},
		"updateAPullRequest":                {"edit", "update"},
		"mergeAPullRequest":                 {"merge"},
		"declineAPullRequest":               {"decline", "close"},
		"approveAPullRequest":               {"approve"},
		"unapproveAPullRequest":             {"unapprove"},
		"requestChangesForAPullRequest":     {"request-changes"},
		"listChangesInAPullRequest":         {"diff"},
		"getTheDiffStatForAPullRequest":     {"diffstat"},
		"getThePatchForAPullRequest":        {"patch"},
		"listCommentsOnAPullRequest":        {"comments"},
		"createACommentOnAPullRequest":      {"comment"},
		"listCommitsOnAPullRequest":         {"commits"},
		"listCommitStatusesForAPullRequest": {"checks", "statuses"},
		"listTasksOnAPullRequest":           {"tasks"},
		"listPullRequestMergeabilityChecks": {"merge-checks"},
	},
	"pipelines": {
		"getPipelinesForRepository":       {"list", "ls"},
		"getPipelineForRepository":        {"view", "get"},
		"createPipelineForRepository":     {"run", "trigger"},
		"stopPipeline":                    {"stop"},
		"getPipelineStepsForRepository":   {"steps"},
		"getPipelineStepForRepository":    {"step"},
		"getPipelineStepLogForRepository": {"step-log"},
		"getPipelineTestReports":          {"test-reports"},
	},
	"repos": {
		"listRepositoriesInAWorkspace": {"list", "ls"},
		"getARepository":               {"view", "get"},
		"createARepository":            {"create"},
		"updateARepository":            {"edit", "update"},
		"deleteARepository":            {"delete"},
		"forkARepository":              {"fork"},
	},
	"refs": {
		"listOpenBranches": {"branches"},
		"getABranch":       {"branch"},
		"createABranch":    {"create-branch"},
		"deleteABranch":    {"delete-branch"},
		"listTags":         {"tags"},
		"getATag":          {"tag"},
		"createATag":       {"create-tag"},
		"deleteATag":       {"delete-tag"},
	},
	"commits": {
		"listCommits":       {"list", "ls"},
		"getACommit":        {"view", "get"},
		"compareTwoCommits": {"diff", "compare"},
		"approveACommit":    {"approve"},
		"unapproveACommit":  {"unapprove"},
	},
	"projects": {
		"listProjectsInAWorkspace":    {"list", "ls"},
		"getAProjectForAWorkspace":    {"view", "get"},
		"createAProjectInAWorkspace":  {"create"},
		"updateAProjectForAWorkspace": {"edit", "update"},
		"deleteAProjectForAWorkspace": {"delete"},
	},
	"workspaces": {
		"getUserWorkspaces": {"list", "ls"},
		"getAWorkspace":     {"view", "get"},
	},
	"deployments": {
		"getDeploymentsForRepository":  {"list", "ls"},
		"getDeploymentForRepository":   {"view", "get"},
		"getEnvironmentsForRepository": {"environments", "envs"},
	},
	"users": {
		"getCurrentUser": {"me", "whoami"},
		"getAUser":       {"view", "get"},
	},
	"commit-statuses": {
		"listCommitStatusesForACommit": {"list", "ls"},
		"getABuildStatusForACommit":    {"view", "get"},
		"createABuildStatusForACommit": {"create"},
	},
}

// CompleteSubcommandAliases is a Cobra ValidArgsFunction for command groups
// (and the root command) that adds available subcommand aliases to shell
// completion alongside Cobra's built-in canonical subcommand completion.
func CompleteSubcommandAliases(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	var completions []string
	for _, sub := range cmd.Commands() {
		if !sub.IsAvailableCommand() {
			continue
		}
		for _, alias := range sub.Aliases {
			if !strings.HasPrefix(alias, toComplete) {
				continue
			}
			desc := fmt.Sprintf("Alias for %s", sub.Name())
			if sub.Short != "" {
				desc = fmt.Sprintf("Alias for %s: %s", sub.Name(), sub.Short)
			}
			completions = append(completions, cobra.CompletionWithDesc(alias, desc))
		}
	}
	return completions, cobra.ShellCompDirectiveNoFileComp
}
