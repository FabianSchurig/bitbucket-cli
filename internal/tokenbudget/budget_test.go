package tokenbudget_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FabianSchurig/bitbucket-cli/internal/tokenbudget"
)

func TestEstimateTokens(t *testing.T) {
	for n, want := range map[int]int{0: 0, 1: 1, 7: 2, 8: 3, 35: 10, 36: 11} {
		if got := tokenbudget.EstimateTokens(make([]byte, n)); got != want {
			t.Errorf("EstimateTokens(%d bytes) = %d, want %d", n, got, want)
		}
	}
}

func TestCheck(t *testing.T) {
	budget := tokenbudget.Budget{Session: 100, Steps: map[string]int{"tools/list": 50, "get": 40, "gone": 5}}
	measured := []tokenbudget.Measurement{
		{Step: "tools/list", Bytes: 175, Tokens: 50},
		{Step: "get", Bytes: 160, Tokens: 46},
		{Step: "new", Bytes: 7, Tokens: 2},
	}
	report := tokenbudget.Check(budget, measured)

	if report.OK() {
		t.Fatal("report is OK, want failures")
	}
	want := []string{
		"get: 46 tokens exceeds budget 40 by 6",
		"new: no budget (actual 2 tokens)",
		"gone: budgeted but not measured (remove it from the budgets file)",
	}
	if got := report.Failures(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("Failures() =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	table := report.Table()
	for _, line := range []string{
		"step           bytes    budget    actual      diff  status",
		"tools/list       175        50        50        +0  ok",
		"get              160        40        46        +6  OVER",
		"new                7         -         2         -  OVER",
		"session          342       100        98        -2  ok",
	} {
		if !strings.Contains(table, line) {
			t.Errorf("table lacks %q:\n%s", line, table)
		}
	}
}

func TestCheck_WithinBudget(t *testing.T) {
	report := tokenbudget.Check(
		tokenbudget.Budget{Session: 10, Steps: map[string]int{"a": 5, "b": 5}},
		[]tokenbudget.Measurement{tokenbudget.Measure("a", []byte("12345678")), tokenbudget.Measure("b", nil)},
	)
	if !report.OK() {
		t.Errorf("unexpected failures: %v", report.Failures())
	}
}

func TestLoadBudgets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "budgets.yaml")
	data := "# comment\ngrouped:\n  session: 30\n  steps:\n    tools/list: 20\n    get: 10\n"
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	budgets, err := tokenbudget.LoadBudgets(path)
	if err != nil {
		t.Fatal(err)
	}
	got := budgets["grouped"]
	if got.Session != 30 || got.Steps["tools/list"] != 20 || got.Steps["get"] != 10 {
		t.Errorf("LoadBudgets = %+v", budgets)
	}
}

func TestRebaseline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "budgets.yaml")
	src := `# Budgets.
grouped:
  session: 100
  steps:
    tools/list: 60 # tools
    get: 40
tiered:
  session: 50
  steps:
    tools/list: 30
    get: 20
`
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	old, err := tokenbudget.Rebaseline(path, "grouped", "tools/list", 66)
	if err != nil {
		t.Fatal(err)
	}
	if old != 60 {
		t.Errorf("old budget = %d, want 60", old)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(strings.Replace(src, "session: 100", "session: 106", 1), "tools/list: 60", "tools/list: 66", 1)
	if string(got) != want {
		t.Errorf("budgets file =\n%s\nwant\n%s", got, want)
	}

	if _, err := tokenbudget.Rebaseline(path, "flat", "tools/list", 1); err == nil {
		t.Error("Rebaseline of an unknown mode succeeded")
	}
}
