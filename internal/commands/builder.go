package commands

import (
	"context"
	"errors"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
	"github.com/FabianSchurig/bitbucket-cli/internal/operation"
)

// commandGroup is the generated operation table of one command group
// (e.g. "pr"); newGroupCommand turns it into Cobra commands.
type commandGroup struct {
	Use        string
	Short      string
	Long       string
	Operations []commandOperation
}

// commandOperation is one sub-command: the operation plus its help text.
type commandOperation struct {
	operation.Def
	Use        string // kebab-case operation ID
	Short      string
	Long       string
	Deprecated bool
	// ExitStatus adds --exit-status: exit code 8 unless the returned
	// pipeline, step or commit status is SUCCESSFUL.
	ExitStatus bool
}

const (
	bodyFlag       = "body"
	allFlag        = "all"
	limitFlag      = "limit"
	fileFlag       = "file"
	exitStatusFlag = "exit-status"
)

func newGroupCommand(g commandGroup) *cobra.Command {
	cmd := &cobra.Command{
		Use:               g.Use,
		Aliases:           groupAliases[g.Use],
		Short:             g.Short,
		Long:              g.Long,
		RunE:              helpOrUnknownSubcommand,
		ValidArgsFunction: CompleteSubcommandAliases,
	}
	for _, op := range g.Operations {
		cmd.AddCommand(newOperationCommand(g.Use, op))
	}
	for _, extra := range extraCommands(g.Use) {
		cmd.AddCommand(extra)
	}
	return cmd
}

func findOperation(g commandGroup, id string) (commandOperation, bool) {
	for _, op := range g.Operations {
		if op.ID == id {
			return op, true
		}
	}
	return commandOperation{}, false
}

// operationFlags maps parameter names and body field paths of one
// operation to flag names.
type operationFlags struct {
	params map[string]string
	body   map[string]string
}

// flagsFor names the flags of op: parameters in kebab-case, body fields with
// dots and underscores as dashes and a "body-" prefix when the name is taken
// by a parameter or a fixed flag.
func flagsFor(op commandOperation) operationFlags {
	f := operationFlags{
		params: make(map[string]string, len(op.Params)),
		body:   make(map[string]string, len(op.BodyFields)),
	}
	taken := map[string]bool{bodyFlag: true, allFlag: true, limitFlag: true}
	if op.ExitStatus {
		taken[exitStatusFlag] = true
	}
	for _, p := range op.Params {
		name := strings.ReplaceAll(p.Name, "_", "-")
		f.params[p.Name] = name
		taken[name] = true
	}
	for _, bf := range op.BodyFields {
		name := strings.NewReplacer(".", "-", "_", "-").Replace(bf.Path)
		if taken[name] {
			name = "body-" + name
		}
		f.body[bf.Path] = name
	}
	return f
}

func newOperationCommand(groupUse string, op commandOperation) *cobra.Command {
	names := flagsFor(op)
	cmd := &cobra.Command{
		Use:     op.Use,
		Aliases: operationAliases[groupUse][op.ID],
		Short:   op.Short,
		Long:    op.Long,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runOperation(cmd, op, names)
		},
	}
	if op.Deprecated {
		cmd.Deprecated = "This API endpoint is deprecated."
	}

	flags := cmd.Flags()
	for _, p := range op.Params {
		addTypedFlag(flags, names.params[p.Name], p.Type, p.Desc)
	}
	for _, bf := range op.BodyFields {
		addTypedFlag(flags, names.body[bf.Path], bf.Type, bf.Desc)
	}
	if op.HasBody {
		flags.String(bodyFlag, "", "Raw JSON request body (advanced)")
	}
	if op.Paginated {
		flags.Bool(allFlag, true, "Traverse all pages (follows 'next' cursor)")
		flags.Int(limitFlag, 0, "Return at most this many items (0: no limit)")
	}
	if op.Multipart {
		flags.StringArray(fileFlag, nil, "File to upload, as <repository path>=<local file>; repeat for more files")
	}
	if op.ExitStatus {
		flags.Bool(exitStatusFlag, false, "Exit with status 8 unless the result is SUCCESSFUL")
	}
	return cmd
}

func addTypedFlag(flags *pflag.FlagSet, name, oaType, usage string) {
	switch oaType {
	case "integer":
		flags.Int(name, 0, usage)
	case "boolean":
		flags.Bool(name, false, usage)
	default:
		flags.String(name, "", usage)
	}
}

// runOperation sends the request built from the flags the user set, so an
// explicit 0, false or "" is sent and an omitted flag is not.
func runOperation(cmd *cobra.Command, op commandOperation, names operationFlags) error {
	flags := cmd.Flags()
	args := operation.Args{Values: map[string]operation.Arg{}}
	for _, p := range op.Params {
		setFlagArg(flags, args.Values, names.params[p.Name], p.Type)
	}
	for _, bf := range op.BodyFields {
		setFlagArg(flags, args.Values, names.body[bf.Path], bf.Type)
	}
	if op.HasBody {
		if raw, _ := flags.GetString(bodyFlag); raw != "" {
			args.RawBody = operation.Value(raw)
		}
	}
	if op.Multipart {
		values, _ := flags.GetStringArray(fileFlag)
		files, err := handlers.ParseUploadFiles(values)
		if err != nil {
			return &UsageError{Err: err}
		}
		args.Files = files
	}

	req, err := operation.Build(op.Def, args, operation.Options{
		ParamKey:     func(name string) string { return names.params[name] },
		BodyFieldKey: func(path string) string { return names.body[path] },
		InferRepo:    handlers.InferRepoContext,
	})
	if err != nil {
		var missing *operation.MissingParamError
		if errors.As(err, &missing) {
			return usageErrorf("--%s is required", missing.Key)
		}
		return &UsageError{Err: err}
	}
	budget, err := budgetFor(flags, op)
	if err != nil {
		return err
	}
	exitStatus := false
	if op.ExitStatus {
		exitStatus, _ = flags.GetBool(exitStatusFlag)
	}

	c, err := client.NewClient()
	if err != nil {
		return err
	}
	return dispatchWithExitStatus(context.Background(), c, req, budget, exitStatus)
}

// budgetFor maps --all and --limit to a retrieval budget: every page by
// default, the first page with --all=false, at most --limit items with
// --limit.
func budgetFor(flags *pflag.FlagSet, op commandOperation) (handlers.Budget, error) {
	if !op.Paginated {
		return handlers.Unlimited, nil
	}
	limit, _ := flags.GetInt(limitFlag)
	if limit < 0 {
		return handlers.Budget{}, usageErrorf("--%s must not be negative", limitFlag)
	}
	if all, _ := flags.GetBool(allFlag); !all {
		return handlers.Budget{MaxItems: limit, MaxPages: 1}, nil
	}
	return handlers.Budget{MaxItems: limit}, nil
}

// setFlagArg records the value of flag name in args when the user set it.
func setFlagArg(flags *pflag.FlagSet, args map[string]operation.Arg, name, oaType string) {
	if !flags.Changed(name) {
		return
	}
	var v any
	switch oaType {
	case "integer":
		v, _ = flags.GetInt(name)
	case "boolean":
		v, _ = flags.GetBool(name)
	default:
		v, _ = flags.GetString(name)
	}
	args[name] = operation.Value(v)
}
