package commands

import (
	"slices"
	"strings"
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

func TestCompleteSubcommandAliases(t *testing.T) {
	parent := &cobra.Command{Use: "parent"}
	parent.AddCommand(
		&cobra.Command{
			Use:     "list-items",
			Aliases: []string{"list", "ls"},
			Short:   "List all items",
			RunE:    func(*cobra.Command, []string) error { return nil },
		},
		&cobra.Command{
			Use:     "get-item",
			Aliases: []string{"view"},
			RunE:    func(*cobra.Command, []string) error { return nil },
		},
		&cobra.Command{
			Use:     "hidden-item",
			Aliases: []string{"hid"},
			Hidden:  true,
			RunE:    func(*cobra.Command, []string) error { return nil },
		},
		&cobra.Command{
			Use:     "unrunnable",
			Aliases: []string{"unr"},
		},
	)

	// Already has an arg -> no alias completions.
	got, dir := CompleteSubcommandAliases(parent, []string{"existing"}, "")
	if len(got) != 0 || dir != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("with existing arg: got=%v dir=%v", got, dir)
	}

	// Empty prefix -> includes aliases of available commands (with and without Short), skips hidden/unrunnable.
	got, dir = CompleteSubcommandAliases(parent, nil, "")
	if dir != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("dir = %v, want NoFileComp", dir)
	}
	wantAll := []string{
		"list\tAlias for list-items: List all items",
		"ls\tAlias for list-items: List all items",
		"view\tAlias for get-item",
	}
	for _, want := range wantAll {
		if !slices.Contains(got, want) {
			t.Errorf("completions %v missing %q", got, want)
		}
	}
	for _, c := range got {
		if strings.HasPrefix(c, "hid\t") || strings.HasPrefix(c, "unr\t") {
			t.Errorf("unavailable command alias leaked into completions: %q", c)
		}
	}

	// Prefix filtering returns only matching aliases.
	got, _ = CompleteSubcommandAliases(parent, nil, "l")
	if len(got) != 2 {
		t.Fatalf("prefix 'l': got %v, want 2 completions", got)
	}

	// Verify real generated PR and Workflow commands expose alias completions.
	prCmd := NewPRCommand()
	prComps, _ := CompleteSubcommandAliases(prCmd, nil, "c")
	foundCo := false
	for _, c := range prComps {
		if strings.HasPrefix(c, "co\tAlias for checkout:") {
			foundCo = true
			break
		}
	}
	if !foundCo {
		t.Errorf("pr completions for 'c' missing co alias: %v", prComps)
	}
}
