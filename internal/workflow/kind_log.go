package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
	"github.com/FabianSchurig/bitbucket-cli/internal/logextract"
)

func init() {
	registerKind("log_extract", Kind{Compile: compileLogExtract})
}

const (
	stepLogOp = "getPipelineStepLogForRepository"

	// DefaultTailBytes and DefaultWidenBytes are how much of a step log
	// log_extract reads first and when nothing matched.
	DefaultTailBytes  = 256 << 10
	DefaultWidenBytes = 1 << 20
	maxLogBytes       = 16 << 20
)

// logExtractConfig: keys left out keep logextract.Default().
type logExtractConfig struct {
	TailBytes  int      `json:"tail_bytes"`
	WidenBytes int      `json:"widen_bytes"`
	Context    *int     `json:"context"`
	MaxMatches *int     `json:"max_matches"`
	MaxLineLen *int     `json:"max_line_len"`
	Strip      []string `json:"strip"`
	Toolchains any      `json:"toolchains"`
}

// compileLogExtract: a log_extract step reads the end of each pipeline step
// log it gets (from its first from step) with an HTTP Range request,
// widening once when nothing matched, and returns per step a summary
// {kind: step, pipeline, state, failed_step, step_uuid, image, source,
// toolchain, scanned_bytes, log_bytes} followed by the error blocks
// {kind: error, failed_step, toolchain, command, context} that
// logextract isolates. A step that has test items in the optional second
// from step (test_reports) is reported by those, without their step_uuid,
// instead of its log.
func compileLogExtract(s *StepConfig) (*Step, error) {
	var cfg logExtractConfig
	if err := s.Decode(&cfg); err != nil {
		return nil, err
	}
	if len(s.From) != 1 && len(s.From) != 2 {
		return nil, errors.New("log_extract reads pipeline steps and, optionally, their test items (from)")
	}
	if cfg.TailBytes == 0 {
		cfg.TailBytes = DefaultTailBytes
	}
	if cfg.WidenBytes == 0 {
		cfg.WidenBytes = max(DefaultWidenBytes, cfg.TailBytes)
	}
	if cfg.TailBytes < 0 || cfg.TailBytes > maxLogBytes {
		return nil, fmt.Errorf("tail_bytes must be from 1 to %d, got %d", maxLogBytes, cfg.TailBytes)
	}
	if cfg.WidenBytes < cfg.TailBytes || cfg.WidenBytes > maxLogBytes {
		return nil, fmt.Errorf("widen_bytes must be from tail_bytes (%d) to %d, got %d", cfg.TailBytes, maxLogBytes, cfg.WidenBytes)
	}
	lc, err := extractConfig(cfg)
	if err != nil {
		return nil, err
	}
	ex, err := logextract.New(lc)
	if err != nil {
		return nil, err
	}
	ops, err := pipelineOps(s, stepLogOp)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(lc.Toolchains))
	for i, tc := range lc.Toolchains {
		names[i] = tc.Name
	}
	explain := fmt.Sprintf("log tail (last %d bytes by Range, widened to %d bytes when nothing matched); toolchains %s; ±%d lines; at most %d blocks",
		cfg.TailBytes, cfg.WidenBytes, strings.Join(names, ", "), lc.Context, lc.MaxMatches)
	if len(s.From) == 2 {
		explain = fmt.Sprintf("steps with test items in %s: those; others: %s", s.From[1], explain)
	}
	return &Step{
		Ops:     ops,
		Explain: explain,
		Run: func(ctx context.Context, in *Input) (Output, error) {
			tests := map[string][]any{}
			if len(in.From) == 2 {
				for _, t := range in.From[1] {
					uuid, _ := lookupString(t, "step_uuid")
					tests[uuid] = append(tests[uuid], t)
				}
			}
			var res Output
			for _, step := range in.From[0] {
				if err := diagnoseStep(ctx, in, ops[0], cfg, ex, step, tests, &res); err != nil {
					return res, err
				}
			}
			return res, nil
		},
	}, nil
}

func extractConfig(cfg logExtractConfig) (logextract.Config, error) {
	lc := logextract.Default()
	if cfg.Context != nil {
		lc.Context = *cfg.Context
	}
	if cfg.MaxMatches != nil {
		lc.MaxMatches = *cfg.MaxMatches
	}
	if cfg.MaxLineLen != nil {
		lc.MaxLineLen = *cfg.MaxLineLen
	}
	if cfg.Strip != nil {
		lc.Strip = cfg.Strip
	}
	if cfg.Toolchains != nil {
		data, err := json.Marshal(cfg.Toolchains)
		if err != nil {
			return lc, err
		}
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&lc.Toolchains); err != nil {
			return lc, fmt.Errorf("toolchains: %w (each is {name, match, fallback})", err)
		}
	}
	return lc, nil
}

func diagnoseStep(ctx context.Context, in *Input, op catalog.Operation, cfg logExtractConfig, ex *logextract.Extractor,
	step any, tests map[string][]any, res *Output) error {
	get := func(path string) any {
		v, _ := lookup(step, path)
		return v
	}
	uuid, _ := lookupString(step, "uuid")
	pipeline, _ := lookupString(step, "pipeline_uuid")
	name := get("name")
	summary := map[string]any{
		"kind": "step", "failed_step": name, "step_uuid": uuid, "image": get("image"), "state": get("state"),
	}
	if b := get("build_number"); b != nil {
		summary["pipeline"] = fmt.Sprintf("#%v %s", b, pipeline)
	}
	if t := tests[uuid]; len(t) > 0 {
		summary["source"] = "test report"
		res.Items = append(res.Items, summary)
		for _, item := range t {
			if m, ok := item.(map[string]any); ok {
				m = maps.Clone(m)
				delete(m, "step_uuid")
				item = m
			}
			res.Items = append(res.Items, item)
		}
		return nil
	}
	summary["source"] = "log"
	res.Items = append(res.Items, summary)

	req, err := buildRequest(op, in.Target, map[string]any{"pipeline_uuid": pipeline, "step_uuid": uuid})
	if err != nil {
		return err
	}
	tail, err := handlers.Tail(ctx, in.Client, req, cfg.TailBytes)
	if err != nil {
		return logError(ctx, err, name, res)
	}
	found := ex.Extract(tail.Text)
	if len(found.Matches) == 0 && tail.Partial && cfg.WidenBytes > cfg.TailBytes {
		wide, err := handlers.Tail(ctx, in.Client, req, cfg.WidenBytes)
		if err != nil {
			return logError(ctx, err, name, res)
		}
		tail, found = wide, ex.Extract(wide.Text)
	}
	summary["scanned_bytes"] = tail.Bytes
	if tail.Total > 0 {
		summary["log_bytes"] = tail.Total
	}
	if found.Toolchain != "" {
		summary["toolchain"] = found.Toolchain
	}
	for _, m := range found.Matches {
		item := map[string]any{"kind": "error", "failed_step": name, "toolchain": m.Toolchain, "context": m.Text()}
		if m.Command != "" {
			item["command"] = m.Command
		}
		res.Items = append(res.Items, item)
	}
	if found.Omitted > 0 {
		res.Notes = append(res.Notes, fmt.Sprintf("step %v: %d more error blocks not shown", name, found.Omitted))
	}
	switch {
	case len(found.Matches) > 0:
	case len(found.Tail) > 0:
		res.Items = append(res.Items, map[string]any{"kind": "log_tail", "failed_step": name, "context": strings.Join(found.Tail, "\n")})
		res.Notes = append(res.Notes, fmt.Sprintf("step %v: no known error pattern in the last %d bytes of its log; showing its last lines", name, tail.Bytes))
	default:
		res.Notes = append(res.Notes, fmt.Sprintf("step %v: its log is empty", name))
	}
	return nil
}

// logError reports a log that is not available (e.g. 404, too large) as a
// note; missing or rejected credentials, rate limits and cancellation stop
// the run.
func logError(ctx context.Context, err error, step any, res *Output) error {
	var apiErr *client.APIError
	var rateErr *client.RateLimitError
	if errors.Is(err, client.ErrAuthRequired) || errors.As(err, &rateErr) || ctx.Err() != nil ||
		errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden) {
		return err
	}
	res.Notes = append(res.Notes, fmt.Sprintf("step %v: log not read: %v", step, err))
	return nil
}
