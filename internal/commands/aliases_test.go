package commands

import (
	"testing"

	"github.com/spf13/cobra"
)

func allCommandGroups() []commandGroup {
	return []commandGroup{
		groupAddon,
		groupBranchRestrictions,
		groupBranchingModel,
		groupCommitStatuses,
		groupCommits,
		groupDeployments,
		groupDownloads,
		groupHooks,
		groupPR,
		groupPipelines,
		groupProjectBranchRestrictions,
		groupProjects,
		groupProperties,
		groupRefs,
		groupReports,
		groupRepos,
		groupSearch,
		groupSnippets,
		groupUsers,
		groupWorkspaces,
	}
}

// TestAliases_ValidAndCollisionFree verifies that every configured group and
// operation alias refers to an existing command and never collides with any
// sibling command name or alias.
func TestAliases_ValidAndCollisionFree(t *testing.T) {
	groups := allCommandGroups()
	groupByUse := make(map[string]commandGroup, len(groups))
	for _, g := range groups {
		groupByUse[g.Use] = g
	}

	for gUse := range groupAliases {
		if _, ok := groupByUse[gUse]; !ok {
			t.Errorf("groupAliases references unknown group %q", gUse)
		}
	}

	for gUse, ops := range operationAliases {
		g, ok := groupByUse[gUse]
		if !ok {
			t.Errorf("operationAliases references unknown group %q", gUse)
			continue
		}
		for opID := range ops {
			if _, ok := findOperation(g, opID); !ok {
				t.Errorf("operationAliases[%q] references unknown operation ID %q", gUse, opID)
			}
		}
	}

	// Build a root with every group + workflow command and verify no name/alias
	// collides at any level.
	root := &cobra.Command{Use: "bb-cli"}
	for _, g := range groups {
		root.AddCommand(newGroupCommand(g))
	}
	root.AddCommand(NewWorkflowCommand())

	checkCollisions(t, root)
}

func checkCollisions(t *testing.T, parent *cobra.Command) {
	t.Helper()
	seen := map[string]string{}
	for _, sub := range parent.Commands() {
		owner := sub.Name()
		if prev, dup := seen[owner]; dup {
			t.Errorf("%s: command name %q collides with %s", parent.CommandPath(), owner, prev)
		}
		seen[owner] = "command " + owner
		for _, alias := range sub.Aliases {
			if prev, dup := seen[alias]; dup {
				t.Errorf("%s: alias %q on %q collides with %s", parent.CommandPath(), alias, owner, prev)
			}
			seen[alias] = "alias on " + owner
		}
		checkCollisions(t, sub)
	}
}
