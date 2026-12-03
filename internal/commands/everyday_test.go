package commands

import (
	"strings"
	"testing"

	"github.com/FabianSchurig/bitbucket-cli/internal/workflow"
)

func TestFillPRFromContext(t *testing.T) {
	tests := []struct {
		name     string
		item     map[string]any
		wantTit  string
		wantDesc []string
		wantDst  string
	}{
		{
			name: "single commit with jira key",
			item: map[string]any{
				"branch":        "feature/PROJ-1234-add-login",
				"jira_key":      "PROJ-1234",
				"target_branch": "main",
				"commits": []any{
					map[string]any{"hash": "a1b2c3d", "subject": "feat: add login flow"},
				},
				"diff_summary": "2 files: login.go (+40/-0), login_test.go (+60/-0)",
			},
			wantTit:  "PROJ-1234: feat: add login flow",
			wantDesc: []string{"Issue: PROJ-1234", "## Commits", "- a1b2c3d feat: add login flow", "## Changes", "2 files: login.go"},
			wantDst:  "main",
		},
		{
			name: "commit subject containing semicolon is not split",
			item: map[string]any{
				"branch":        "fix/parsing",
				"jira_key":      "",
				"target_branch": "main",
				"commits": []any{
					map[string]any{"hash": "a1b2c3d", "subject": "fix parsing; preserve whitespace"},
				},
			},
			wantTit:  "fix parsing; preserve whitespace",
			wantDesc: []string{"- a1b2c3d fix parsing; preserve whitespace"},
			wantDst:  "main",
		},
		{
			name: "multiple commits picks earliest feature commit and avoids duplicating jira key",
			item: map[string]any{
				"branch":        "feature/PROJ-99-cache",
				"jira_key":      "PROJ-99",
				"target_branch": "develop",
				"commits": []any{
					map[string]any{"hash": "bbb2222", "subject": "test: cover cache misses"},
					map[string]any{"hash": "aaa1111", "subject": "PROJ-99 add response cache"},
				},
				"diff_summary": "1 files: cache.go (+12/-3)",
			},
			wantTit:  "PROJ-99 add response cache",
			wantDesc: []string{"Issue: PROJ-99", "- bbb2222 test: cover cache misses", "- aaa1111 PROJ-99 add response cache"},
			wantDst:  "develop",
		},
		{
			name: "truncated commit list falls back to newest complete commit",
			item: map[string]any{
				"branch":   "feature/short",
				"jira_key": "",
				"commits": []any{
					map[string]any{"hash": "ccc3333", "subject": "feat: latest complete commit"},
					map[string]any{"hash": "aaa1111", "subject": "older trun…"},
				},
			},
			wantTit: "feat: latest complete commit",
		},
		{
			name: "no commits falls back to humanized branch",
			item: map[string]any{
				"branch":        "fix/PROJ-7-token-expiry",
				"jira_key":      "PROJ-7",
				"target_branch": "main",
				"commits":       []any{},
				"diff_summary":  "no committed file changes vs origin/main",
			},
			wantTit:  "PROJ-7: token expiry",
			wantDesc: []string{"Issue: PROJ-7"},
			wantDst:  "main",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := fillPRFromContext([]any{tt.item})
			if got.Title != tt.wantTit {
				t.Errorf("Title = %q, want %q", got.Title, tt.wantTit)
			}
			if got.TargetBranch != tt.wantDst {
				t.Errorf("TargetBranch = %q, want %q", got.TargetBranch, tt.wantDst)
			}
			for _, sub := range tt.wantDesc {
				if !strings.Contains(got.Description, sub) {
					t.Errorf("Description lacks %q:\n%s", sub, got.Description)
				}
			}
		})
	}
}

func TestFormatPipelineLogs(t *testing.T) {
	res := workflow.Result{
		Target: workflow.Target{Workspace: "acme", RepoSlug: "sample-repo", Branch: "main"},
		Data: []any{
			map[string]any{
				"kind": "step", "pipeline": "#43 {p1}", "state": "FAILED",
				"failed_step": "Build and test", "image": "golang:1.26",
				"source": "log", "toolchain": "go", "scanned_bytes": 512, "log_bytes": 1024,
			},
			map[string]any{
				"kind": "error", "failed_step": "Build and test", "toolchain": "go",
				"command": "go test ./...",
				"context": "--- FAIL: TestCheckout (0.00s)\n    checkout_test.go:27: total = 11, want 12",
			},
			map[string]any{
				"kind": "step", "pipeline": "#43 {p1}", "state": "FAILED",
				"failed_step": "Unit tests", "image": "python:3.12", "source": "test report",
			},
			map[string]any{
				"kind": "test", "failed_step": "Unit tests",
				"test": "tests.test_cart.test_total", "context": "AssertionError: 12 != 12.5",
			},
		},
		Text: "# diagnose_pipeline_failure: acme/sample-repo\n# note: newer pipelines on main did not fail: #44 STOPPED\n",
		Next: "nextcursor",
	}

	human := formatPipelineLogsHuman(res)
	for _, want := range []string{
		"Pipeline #43 {p1}",
		"Step: Build and test [FAILED] (image: golang:1.26, source: log, toolchain: go, scanned 512/1024 B)",
		"Command: go test ./...",
		"  --- FAIL: TestCheckout (0.00s)",
		"Step: Unit tests [FAILED] (image: python:3.12, source: test report)",
		"Failed test: tests.test_cart.test_total",
		"  AssertionError: 12 != 12.5",
		"Note: newer pipelines on main did not fail: #44 STOPPED",
		"pass --cursor nextcursor",
	} {
		if !strings.Contains(human, want) {
			t.Errorf("human output lacks %q:\n%s", want, human)
		}
	}

	raw := formatPipelineLogsRaw(res)
	wantRaw := "--- FAIL: TestCheckout (0.00s)\n    checkout_test.go:27: total = 11, want 12\n"
	if raw != wantRaw {
		t.Errorf("raw output =\n%q\nwant:\n%q", raw, wantRaw)
	}

	// Test-report-only fallback in --raw mode.
	testOnly := workflow.Result{
		Data: []any{
			map[string]any{"kind": "test", "test": "t1", "context": "AssertionError: boom"},
		},
	}
	if got := formatPipelineLogsRaw(testOnly); got != "AssertionError: boom\n" {
		t.Errorf("test-only raw = %q, want %q", got, "AssertionError: boom\n")
	}
}
