package tokenbudget

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// SessionStep is the pseudo step name of the per-session total in a Report.
const SessionStep = "session"

// EstimateTokens approximates the LLM token count of payload as bytes/3.5,
// rounded up. It is deterministic and dependency-free; exact tokenizer
// counts are left to scripts/token_benchmark.py.
func EstimateTokens(payload []byte) int {
	return TokensForBytes(len(payload))
}

// TokensForBytes is EstimateTokens for a payload of n bytes.
func TokensForBytes(n int) int {
	return (2*n + 6) / 7
}

// Measurement is the estimated cost of one session step.
type Measurement struct {
	Step   string
	Bytes  int
	Tokens int
}

// Measure estimates the cost of payload as step.
func Measure(step string, payload []byte) Measurement {
	return Measurement{Step: step, Bytes: len(payload), Tokens: EstimateTokens(payload)}
}

// Budget holds the token limits of one session in one MCP mode.
type Budget struct {
	Session int            `yaml:"session"`
	Steps   map[string]int `yaml:"steps"`
}

// Budgets maps an MCP mode (e.g. "grouped") to its budget.
type Budgets map[string]Budget

// LoadBudgets reads a budgets YAML file.
func LoadBudgets(path string) (Budgets, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading budgets: %w", err)
	}
	var b Budgets
	if err := yaml.Unmarshal(data, &b); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	return b, nil
}

// Row is one line of a Report: a step (or SessionStep) with its budget.
// Budget is 0 when the step has no budget.
type Row struct {
	Step   string
	Bytes  int
	Budget int
	Actual int
}

// Over reports whether the row fails its budget.
func (r Row) Over() bool {
	return r.Budget == 0 || r.Actual > r.Budget
}

// Report is the outcome of checking measurements against a Budget.
type Report struct {
	Rows []Row
	// Stale lists budgeted steps that the session did not measure.
	Stale []string
}

// Check compares the measured steps and their sum against b.
func Check(b Budget, measured []Measurement) Report {
	var r Report
	seen := map[string]bool{}
	total, totalBytes := 0, 0
	for _, m := range measured {
		seen[m.Step] = true
		total += m.Tokens
		totalBytes += m.Bytes
		r.Rows = append(r.Rows, Row{Step: m.Step, Bytes: m.Bytes, Budget: b.Steps[m.Step], Actual: m.Tokens})
	}
	r.Rows = append(r.Rows, Row{Step: SessionStep, Bytes: totalBytes, Budget: b.Session, Actual: total})
	for step := range b.Steps {
		if !seen[step] {
			r.Stale = append(r.Stale, step)
		}
	}
	return r
}

// OK reports whether every step and the session are within budget and no
// budget is stale.
func (r Report) OK() bool {
	return len(r.Failures()) == 0
}

// Failures describes every budget violation, one per line.
func (r Report) Failures() []string {
	var out []string
	for _, row := range r.Rows {
		switch {
		case row.Budget == 0:
			out = append(out, fmt.Sprintf("%s: no budget (actual %d tokens)", row.Step, row.Actual))
		case row.Actual > row.Budget:
			out = append(out, fmt.Sprintf("%s: %d tokens exceeds budget %d by %d", row.Step, row.Actual, row.Budget, row.Actual-row.Budget))
		}
	}
	for _, step := range r.Stale {
		out = append(out, fmt.Sprintf("%s: budgeted but not measured (remove it from the budgets file)", step))
	}
	return out
}

// Table renders the report as a fixed-width table: step, bytes, budget,
// actual, the difference (negative = headroom) and a status.
func (r Report) Table() string {
	width := len("step")
	for _, row := range r.Rows {
		width = max(width, len(row.Step))
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%-*s %9s %9s %9s %9s  %s\n", width, "step", "bytes", "budget", "actual", "diff", "status")
	for _, row := range r.Rows {
		status := "ok"
		if row.Over() {
			status = "OVER"
		}
		budget := "-"
		diff := "-"
		if row.Budget > 0 {
			budget = fmt.Sprint(row.Budget)
			diff = fmt.Sprintf("%+d", row.Actual-row.Budget)
		}
		fmt.Fprintf(&sb, "%-*s %9d %9s %9d %9s  %s\n", width, row.Step, row.Bytes, budget, row.Actual, diff, status)
	}
	return sb.String()
}
