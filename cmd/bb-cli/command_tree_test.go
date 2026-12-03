package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fatih/color"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/FabianSchurig/bitbucket-cli/internal/workflow"
)

var update = flag.Bool("update", false, "rewrite testdata/command_tree.golden")

const commandTreeGolden = "testdata/command_tree.golden"

// TestCommandTree pins the --help output, aliases and flags (type, default,
// usage) of every bb-cli command. Refresh after schema changes with
// `make generate-docs`.
func TestCommandTree(t *testing.T) {
	t.Setenv(workflow.UserFileEnv, "")
	noColor := color.NoColor
	color.NoColor = true
	t.Cleanup(func() { color.NoColor = noColor })

	var got bytes.Buffer
	for _, path := range commandPaths(newRootCmd(), nil) {
		got.WriteString(describeCommand(t, path))
	}

	if *update {
		if err := os.MkdirAll(filepath.Dir(commandTreeGolden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(commandTreeGolden, got.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(commandTreeGolden)
	if err != nil {
		t.Fatalf("%v (run `make generate-docs` to create it)", err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("command tree differs from %s:\n%s", commandTreeGolden, firstDiff(string(want), got.String()))
	}
}

// commandPaths lists the argument paths of cmd and all its sub-commands,
// skipping cobra's built-in help and completion commands.
func commandPaths(cmd *cobra.Command, prefix []string) [][]string {
	paths := [][]string{prefix}
	for _, sub := range cmd.Commands() {
		if len(prefix) == 0 && (sub.Name() == "help" || sub.Name() == "completion") {
			continue
		}
		path := append(append([]string{}, prefix...), sub.Name())
		paths = append(paths, commandPaths(sub, path)...)
	}
	return paths
}

// describeCommand runs `bb-cli <path> --help` on a fresh command tree and
// returns its output followed by the command's aliases and flags.
func describeCommand(t *testing.T, path []string) string {
	t.Helper()
	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(append(append([]string{}, path...), "--help"))
	if err := root.Execute(); err != nil {
		t.Fatalf("bb-cli %s --help: %v", strings.Join(path, " "), err)
	}
	cmd, _, err := root.Find(path)
	if err != nil {
		t.Fatalf("find %v: %v", path, err)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "=== %s\n", cmd.CommandPath())
	fmt.Fprintf(&b, "aliases: %q deprecated: %q hidden: %t runnable: %t\n",
		cmd.Aliases, cmd.Deprecated, cmd.Hidden, cmd.Runnable())
	writeFlags(&b, "local", cmd.LocalFlags())
	writeFlags(&b, "inherited", cmd.InheritedFlags())
	b.WriteString("--- help\n")
	b.WriteString(out.String())
	b.WriteString("\n")
	return b.String()
}

func writeFlags(b *strings.Builder, kind string, flags *pflag.FlagSet) {
	flags.VisitAll(func(f *pflag.Flag) {
		fmt.Fprintf(b, "%s --%s shorthand=%q type=%s default=%q hidden=%t deprecated=%q usage=%q\n",
			kind, f.Name, f.Shorthand, f.Value.Type(), f.DefValue, f.Hidden, f.Deprecated, f.Usage)
	})
}

// firstDiff returns the first differing line of want and got with context.
func firstDiff(want, got string) string {
	wl, gl := strings.Split(want, "\n"), strings.Split(got, "\n")
	for i := 0; i < len(wl) || i < len(gl); i++ {
		var w, g string
		if i < len(wl) {
			w = wl[i]
		}
		if i < len(gl) {
			g = gl[i]
		}
		if w != g {
			section := ""
			for j := min(i, len(gl)-1); j >= 0; j-- {
				if strings.HasPrefix(gl[j], "=== ") {
					section = gl[j]
					break
				}
			}
			return fmt.Sprintf("%s, line %d:\nwant: %s\ngot:  %s", section, i+1, w, g)
		}
	}
	return "files differ"
}
