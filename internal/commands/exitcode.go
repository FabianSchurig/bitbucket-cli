package commands

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
	"github.com/FabianSchurig/bitbucket-cli/internal/output"
	"github.com/FabianSchurig/bitbucket-cli/internal/view"
)

// Process exit codes of bb-cli (documented in docs/cli.md).
const (
	ExitOK            = 0
	ExitError         = 1
	ExitUsage         = 2
	ExitAuth          = 3
	ExitNotFound      = 4
	ExitRateLimited   = 5
	ExitNotSuccessful = 8
)

// UsageError marks an invalid invocation: bad or missing flags, unknown
// commands.
type UsageError struct {
	Err error
}

func (e *UsageError) Error() string { return e.Err.Error() }
func (e *UsageError) Unwrap() error { return e.Err }

func usageErrorf(format string, args ...any) error {
	return &UsageError{Err: fmt.Errorf(format, args...)}
}

// FlagErrorFunc is a cobra.Command.SetFlagErrorFunc hook that marks flag
// parsing errors as usage errors.
func FlagErrorFunc(_ *cobra.Command, err error) error {
	return &UsageError{Err: err}
}

// helpOrUnknownSubcommand is the RunE of command groups. Cobra treats an
// unknown subcommand of a non-runnable group as a help request and exits 0.
func helpOrUnknownSubcommand(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return cmd.Help()
	}
	return usageErrorf("unknown command %q for %q", args[0], cmd.CommandPath())
}

// CheckOutputFlag rejects an invalid --output value before any request is
// sent.
func CheckOutputFlag() error {
	if err := output.CheckFormat(output.Format); err != nil {
		return &UsageError{Err: err}
	}
	return nil
}

// render prints result in the --output format. The CLI shows the full
// response, so json output is exactly what Bitbucket returned.
func render(result any) error {
	shaped, err := view.Shape(result, view.Spec{}, view.Options{Preset: view.Full})
	if err != nil {
		return err
	}
	return shaped.Encode(os.Stdout, output.Format)
}

// ErrNotSuccessful is returned by --exit-status commands after rendering the
// result when the pipeline, step or commit status has not completed
// successfully.
var ErrNotSuccessful = errors.New("result not successful")

// ExitCode maps an error returned by the root command to the process exit code.
func ExitCode(err error) int {
	if err == nil {
		return ExitOK
	}
	var usage *UsageError
	if errors.As(err, &usage) || strings.HasPrefix(err.Error(), "unknown command ") {
		return ExitUsage
	}
	if errors.Is(err, ErrNotSuccessful) {
		return ExitNotSuccessful
	}
	if errors.Is(err, client.ErrAuthRequired) {
		return ExitAuth
	}
	var rateLimited *client.RateLimitError
	if errors.As(err, &rateLimited) {
		return ExitRateLimited
	}
	var apiErr *client.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return ExitAuth
		case http.StatusNotFound:
			return ExitNotFound
		}
	}
	return ExitError
}

// dispatchWithExitStatus behaves like handlers.Dispatch within budget, notes
// a truncated list on stderr and, when exitStatus is set, returns an
// ErrNotSuccessful-wrapping error unless the response reports a successful
// outcome.
func dispatchWithExitStatus(ctx context.Context, c *client.BBClient, r handlers.Request, budget handlers.Budget, exitStatus bool) error {
	res, err := handlers.Retrieve(ctx, c, r, budget, "")
	if err != nil {
		return err
	}
	result := res.Value
	if result == nil && !exitStatus {
		fmt.Println("OK")
		return nil
	}
	if err := render(result); err != nil {
		return err
	}
	if res.Truncated {
		fmt.Fprintf(os.Stderr, "# showing %s; more items available (raise --limit or drop --all=false)\n", res.Shown())
	}
	if !exitStatus {
		return nil
	}
	if outcome, ok := successOutcome(result); !ok {
		return fmt.Errorf("%w: %s", ErrNotSuccessful, outcome)
	}
	return nil
}

// successOutcome reads the outcome of a pipeline or step
// (state.result.name, falling back to state.name while it runs) or a commit
// status (state) and reports whether it is SUCCESSFUL.
func successOutcome(result any) (string, bool) {
	obj, _ := result.(map[string]any)
	var outcome string
	switch state := obj["state"].(type) {
	case string:
		outcome = state
	case map[string]any:
		outcome, _ = state["name"].(string)
		if res, ok := state["result"].(map[string]any); ok {
			if name, ok := res["name"].(string); ok {
				outcome = name
			}
		}
	}
	if outcome == "" {
		outcome = "unknown state"
	}
	return outcome, outcome == "SUCCESSFUL"
}
