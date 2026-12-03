package workflow

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
	"github.com/FabianSchurig/bitbucket-cli/internal/operation"
)

func init() {
	registerKind("pipeline_select", Kind{Compile: compilePipelineSelect})
	registerKind("pipeline_steps", Kind{Compile: compilePipelineSteps})
	registerKind("test_reports", Kind{Compile: compileTestReports})
}

const (
	listPipelinesOp   = "getPipelinesForRepository"
	getPipelineOp     = "getPipelineForRepository"
	listStepsOp       = "getPipelineStepsForRepository"
	testReportsOp     = "getPipelineTestReports"
	testCasesOp       = "getPipelineTestReportTestCases"
	testCaseReasonsOp = "getPipelineTestReportTestCaseReasons"

	defaultRecentPipelines = 10
	maxPipelineSteps       = 100
	defaultMaxTests        = 10
	maxTestCases           = 500
	maxReasonLines         = 12
)

var failedResults = []string{"FAILED", "ERROR"}

// pipelineOps resolves ids to catalog operations, rejecting a target that
// does not name a repository.
func pipelineOps(s *StepConfig, ids ...string) ([]catalog.Operation, error) {
	if s.Target != TargetRepo && s.Target != TargetPR {
		return nil, fmt.Errorf("needs a repository: set target to %s or %s", TargetRepo, TargetPR)
	}
	ops := make([]catalog.Operation, len(ids))
	for i, id := range ids {
		op, err := s.Operation(id)
		if err != nil {
			return nil, err
		}
		ops[i] = op
	}
	return ops, nil
}

// buildRequest builds a request for op with the target's workspace and
// repo_slug plus values.
func buildRequest(op catalog.Operation, t Target, values map[string]any) (handlers.Request, error) {
	args := operation.Args{Values: map[string]operation.Arg{
		"workspace": operation.Value(t.Workspace),
		"repo_slug": operation.Value(t.RepoSlug),
	}}
	for k, v := range values {
		args.Values[k] = operation.Value(v)
	}
	return operation.Build(operationDef(op), args, operation.Options{})
}

func fetch(ctx context.Context, c *client.BBClient, op catalog.Operation, t Target, values map[string]any, budget handlers.Budget) (Output, error) {
	req, err := buildRequest(op, t, values)
	if err != nil {
		return Output{}, err
	}
	return retrieve(ctx, c, op.ID, req, budget)
}

type pipelineSelectConfig struct {
	// UUID selects a pipeline; "" selects the latest pipeline of the
	// target's branch whose result is one of Results.
	UUID    string   `json:"uuid"`
	Results []string `json:"results"`
	// Recent is how many of the branch's latest pipelines are searched.
	Recent int `json:"recent"`
}

// compilePipelineSelect: a pipeline_select step returns one pipeline —
// the one uuid names, or the latest with a failed result on the target's
// branch — as {uuid, build_number, state, branch, commit, created_on}.
func compilePipelineSelect(s *StepConfig) (*Step, error) {
	var cfg pipelineSelectConfig
	if err := s.Decode(&cfg); err != nil {
		return nil, err
	}
	if len(s.From) > 0 {
		return nil, errors.New("pipeline_select reads no steps (from)")
	}
	if cfg.Results == nil {
		cfg.Results = failedResults
	}
	if len(cfg.Results) == 0 {
		return nil, errors.New("results: name at least one pipeline result")
	}
	if cfg.Recent < 0 || cfg.Recent > handlers.MaxPageLen {
		return nil, fmt.Errorf("recent must be from 1 to %d, got %d", handlers.MaxPageLen, cfg.Recent)
	}
	if cfg.Recent == 0 {
		cfg.Recent = defaultRecentPipelines
	}
	ops, err := pipelineOps(s, listPipelinesOp, getPipelineOp)
	if err != nil {
		return nil, err
	}
	list, one := ops[0], ops[1]
	return &Step{
		Ops: ops,
		Explain: fmt.Sprintf("uuid %s, else the latest of %d pipelines on the branch (sort -created_on) with result %s",
			describe(cfg.UUID), cfg.Recent, strings.Join(cfg.Results, " or ")),
		Run: func(ctx context.Context, in *Input) (Output, error) {
			uuid, err := resolveString(in, cfg.UUID, "uuid")
			if err != nil {
				return Output{}, err
			}
			if uuid != "" {
				out, err := fetch(ctx, in.Client, one, in.Target, map[string]any{"pipeline_uuid": braceUUID(uuid)}, handlers.Unlimited)
				if err != nil || len(out.Items) == 0 {
					return out, err
				}
				p := pipelineRecord(out.Items[0])
				if !slices.Contains(cfg.Results, fmt.Sprint(p["state"])) {
					out.Notes = append(out.Notes, fmt.Sprintf("pipeline #%v is %v, not %s", p["build_number"], p["state"], strings.Join(cfg.Results, " or ")))
				}
				return Output{Items: []any{p}, Notes: out.Notes}, nil
			}
			branch, err := in.Resolve("${target.branch}")
			if err != nil {
				return Output{}, errors.New("no branch is checked out; pass the pipeline uuid or a branch")
			}
			out, err := fetch(ctx, in.Client, list, in.Target, map[string]any{"target.branch": branch, "sort": "-created_on"},
				handlers.Budget{MaxItems: cfg.Recent, MaxPages: 1})
			if err != nil {
				return Output{}, err
			}
			var newer []string
			for _, item := range out.Items {
				p := pipelineRecord(item)
				if slices.Contains(cfg.Results, fmt.Sprint(p["state"])) {
					var notes []string
					if len(newer) > 0 {
						notes = append(notes, fmt.Sprintf("newer pipelines on %s did not fail: %s", branch, strings.Join(newer, ", ")))
					}
					return Output{Items: []any{p}, Notes: notes}, nil
				}
				newer = append(newer, fmt.Sprintf("#%v %v", p["build_number"], p["state"]))
			}
			return Output{Notes: []string{fmt.Sprintf("no %s pipeline among the latest %d on branch %s",
				strings.Join(cfg.Results, " or "), len(out.Items), branch)}}, nil
		},
	}, nil
}

// braceUUID wraps a bare UUID in the braces Bitbucket's pipeline paths use.
func braceUUID(s string) string {
	if len(s) == 36 && strings.Count(s, "-") == 4 {
		return "{" + s + "}"
	}
	return s
}

// state is the result of a finished pipeline or step (FAILED, …), else
// its state (IN_PROGRESS, …).
func state(item any) any {
	if r, ok := lookup(item, "state.result.name"); ok && r != nil {
		return r
	}
	s, _ := lookup(item, "state.name")
	return s
}

func pipelineRecord(item any) map[string]any {
	get := func(path string) any {
		v, _ := lookup(item, path)
		return v
	}
	commit, _ := get("target.commit.hash").(string)
	if len(commit) > 12 {
		commit = commit[:12]
	}
	return map[string]any{
		"uuid":         get("uuid"),
		"build_number": get("build_number"),
		"state":        state(item),
		"branch":       get("target.ref_name"),
		"commit":       commit,
		"created_on":   get("created_on"),
	}
}

// compilePipelineSteps: a pipeline_steps step lists the steps of the
// pipelines it reads as {pipeline_uuid, build_number, uuid, name, image,
// state, commands}.
func compilePipelineSteps(s *StepConfig) (*Step, error) {
	var cfg struct{}
	if err := s.Decode(&cfg); err != nil {
		return nil, err
	}
	if len(s.From) != 1 {
		return nil, errors.New("pipeline_steps reads exactly one step of pipelines (from)")
	}
	ops, err := pipelineOps(s, listStepsOp)
	if err != nil {
		return nil, err
	}
	return &Step{
		Ops:     ops,
		Explain: fmt.Sprintf("up to %d steps per pipeline", maxPipelineSteps),
		Run: func(ctx context.Context, in *Input) (Output, error) {
			var res Output
			for _, p := range in.From[0] {
				uuid, ok := lookupString(p, "uuid")
				if !ok {
					return res, errors.New("a pipeline without uuid")
				}
				out, err := fetch(ctx, in.Client, ops[0], in.Target, map[string]any{"pipeline_uuid": uuid}, handlers.Budget{MaxItems: maxPipelineSteps})
				if err != nil {
					return res, err
				}
				build, _ := lookup(p, "build_number")
				for _, item := range out.Items {
					res.Items = append(res.Items, stepRecord(item, uuid, build))
				}
				res.Notes = append(res.Notes, out.Notes...)
			}
			return res, nil
		},
	}, nil
}

func stepRecord(item any, pipeline string, build any) map[string]any {
	get := func(path string) any {
		v, _ := lookup(item, path)
		return v
	}
	var commands []any
	for _, key := range []string{"setup_commands", "script_commands"} {
		list, _ := get(key).([]any)
		for _, c := range list {
			if cmd, ok := lookupString(c, "command"); ok {
				commands = append(commands, cmd)
			}
		}
	}
	return map[string]any{
		"pipeline_uuid": pipeline,
		"build_number":  build,
		"uuid":          get("uuid"),
		"name":          get("name"),
		"image":         get("image.name"),
		"state":         state(item),
		"commands":      commands,
	}
}

type testReportsConfig struct {
	// MaxTests bounds the failed test cases reported per step.
	MaxTests int `json:"max_tests"`
}

// compileTestReports: a test_reports step reads the published test reports
// of the steps it reads and returns their failed test cases as {kind:
// test, step_uuid, failed_step, test, context}, context being the failure
// reasons. Steps without reports are skipped.
func compileTestReports(s *StepConfig) (*Step, error) {
	var cfg testReportsConfig
	if err := s.Decode(&cfg); err != nil {
		return nil, err
	}
	if len(s.From) != 1 {
		return nil, errors.New("test_reports reads exactly one step of pipeline steps (from)")
	}
	if cfg.MaxTests < 0 || cfg.MaxTests > handlers.MaxPageLen {
		return nil, fmt.Errorf("max_tests must be from 1 to %d, got %d", handlers.MaxPageLen, cfg.MaxTests)
	}
	if cfg.MaxTests == 0 {
		cfg.MaxTests = defaultMaxTests
	}
	ops, err := pipelineOps(s, testReportsOp, testCasesOp, testCaseReasonsOp)
	if err != nil {
		return nil, err
	}
	return &Step{
		Ops:     ops,
		Explain: fmt.Sprintf("failed and errored test cases with their reasons, up to %d per step", cfg.MaxTests),
		Run: func(ctx context.Context, in *Input) (Output, error) {
			var res Output
			for _, step := range in.From[0] {
				items, notes, err := failedTests(ctx, in, ops, step, cfg.MaxTests)
				if err != nil {
					return res, err
				}
				res.Items = append(res.Items, items...)
				res.Notes = append(res.Notes, notes...)
			}
			return res, nil
		},
	}, nil
}

func failedTests(ctx context.Context, in *Input, ops []catalog.Operation, step any, maxTests int) ([]any, []string, error) {
	pipeline, _ := lookupString(step, "pipeline_uuid")
	uuid, _ := lookupString(step, "uuid")
	name, _ := lookup(step, "name")
	ids := map[string]any{"pipeline_uuid": pipeline, "step_uuid": uuid}
	summary, err := fetch(ctx, in.Client, ops[0], in.Target, ids, handlers.Unlimited)
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if len(summary.Items) == 1 {
		s := summary.Items[0]
		if _, reported := lookup(s, "number_of_failed_test_cases"); reported &&
			countOf(s, "number_of_failed_test_cases")+countOf(s, "number_of_error_test_cases") == 0 {
			return nil, nil, nil
		}
	}
	req, err := buildRequest(ops[1], in.Target, ids)
	if err != nil {
		return nil, nil, err
	}
	req.Paginated = true
	cases, err := retrieve(ctx, in.Client, ops[1].ID, req, handlers.Budget{MaxItems: maxTestCases})
	if err != nil {
		return nil, nil, err
	}
	var failed []any
	for _, c := range cases.Items {
		if status, _ := lookupString(c, "status"); slices.Contains(failedResults, status) {
			failed = append(failed, c)
		}
	}
	notes := cases.Notes
	if len(failed) > maxTests {
		notes = append(notes, fmt.Sprintf("step %v: %d more failed tests not shown", name, len(failed)-maxTests))
		failed = failed[:maxTests]
	}
	var items []any
	for _, c := range failed {
		test, ok := lookupString(c, "fully_qualified_name")
		if !ok || test == "" {
			test, _ = lookupString(c, "name")
		}
		item := map[string]any{"kind": "test", "step_uuid": uuid, "failed_step": name, "test": test}
		if caseUUID, ok := lookupString(c, "uuid"); ok {
			reasons, err := fetch(ctx, in.Client, ops[2], in.Target,
				map[string]any{"pipeline_uuid": pipeline, "step_uuid": uuid, "test_case_uuid": caseUUID}, handlers.Budget{MaxItems: 10})
			if err != nil {
				return nil, nil, err
			}
			if text := reasonText(reasons.Items); text != "" {
				item["context"] = text
			}
		}
		items = append(items, item)
	}
	return items, notes, nil
}

func countOf(item any, key string) int {
	v, _ := lookup(item, key)
	var n int
	_, _ = fmt.Sscan(fmt.Sprint(v), &n)
	return n
}

// reasonText joins the messages (else stack traces) of failure reasons,
// cut to maxReasonLines lines.
func reasonText(reasons []any) string {
	var lines []string
	for _, r := range reasons {
		text, _ := lookupString(r, "message")
		if strings.TrimSpace(text) == "" {
			text, _ = lookupString(r, "stack_trace")
		}
		if t := strings.TrimSpace(text); t != "" {
			lines = append(lines, strings.Split(t, "\n")...)
		}
	}
	if len(lines) > maxReasonLines {
		lines = append(lines[:maxReasonLines], fmt.Sprintf("… %d more lines", len(lines)-maxReasonLines))
	}
	return strings.Join(lines, "\n")
}
