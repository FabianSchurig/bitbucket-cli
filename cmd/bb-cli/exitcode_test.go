package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/FabianSchurig/bitbucket-cli/internal/output"
)

var (
	getPipeline = []string{"pipelines", "get-pipeline-for-repository",
		"--workspace", "ws", "--repo-slug", "repo", "--pipeline-uuid", "{p1}"}
	getStep = []string{"pipelines", "get-pipeline-step-for-repository",
		"--workspace", "ws", "--repo-slug", "repo", "--pipeline-uuid", "{p1}", "--step-uuid", "{s1}"}
	getBuildStatus = []string{"commit-statuses", "get-a-build-status-for-a-commit",
		"--workspace", "ws", "--repo-slug", "repo", "--commit", "abc", "--key", "ci"}
)

func pipelineState(name, result string) map[string]any {
	state := map[string]any{"name": name}
	if result != "" {
		state["result"] = map[string]any{"name": result}
	}
	return map[string]any{"uuid": "{p1}", "state": state}
}

// runCLI runs bb-cli with token against an httptest server answering every
// request with status, body and, if set, a Retry-After header, and returns
// the exit code and the captured streams.
func runCLI(t *testing.T, token string, status int, retryAfter string, body any, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	return runCLIWith(t, token, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}, args...)
}

// runCLIWith is runCLI with a custom handler for the httptest server.
func runCLIWith(t *testing.T, token string, handler http.HandlerFunc, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	t.Setenv("BITBUCKET_TOKEN", token)
	t.Setenv("BITBUCKET_USERNAME", "testuser")
	t.Setenv("BITBUCKET_CSRF_TOKEN", "")
	t.Setenv("BITBUCKET_CLOUD_SESSION_TOKEN", "")
	t.Setenv("BITBUCKET_BASE_URL", srv.URL)
	t.Setenv("BITBUCKET_WORKSPACE", "")
	t.Setenv("BITBUCKET_REPO_SLUG", "")
	output.Format = "json"
	t.Cleanup(func() { output.Format = "table" })

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	origStdout := os.Stdout
	os.Stdout = w
	captured := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		captured <- string(b)
	}()

	var errBuf bytes.Buffer
	code = run(append([]string{"--output", "json"}, args...), &errBuf)

	os.Stdout = origStdout
	_ = w.Close()
	return code, <-captured, errBuf.String()
}

func TestExitCodes(t *testing.T) {
	notFound := map[string]any{"type": "error", "error": map[string]any{"message": "nope"}}
	tests := []struct {
		name       string
		status     int
		retryAfter string
		body       any
		args       []string
		noAuth     bool
		wantCode   int
		wantStdout string
		wantStderr string
		wantText   bool
	}{
		{name: "success", status: 200, body: pipelineState("COMPLETED", "FAILED"),
			args: getPipeline, wantCode: 0, wantStdout: `"FAILED"`},
		{name: "generic API error", status: 500, body: notFound,
			args: getPipeline, wantCode: 1, wantStderr: "bitbucket API error 500"},
		{name: "unknown flag", args: append(getPipeline, "--nope"),
			wantCode: 2, wantStderr: "unknown flag: --nope"},
		{name: "invalid flag value", args: []string{"pipelines", "get-pipelines-for-repository", "--page", "x"},
			wantCode: 2, wantStderr: "invalid argument"},
		{name: "missing required flag", args: getPipeline[:6],
			wantCode: 2, wantStderr: "--pipeline-uuid is required"},
		{name: "unknown command", args: []string{"nope"},
			wantCode: 2, wantStderr: `unknown command "nope"`},
		{name: "unknown subcommand", args: []string{"pipelines", "nope"},
			wantCode: 2, wantStderr: `unknown command "nope" for "bb-cli pipelines"`},
		{name: "bare command group shows help", args: []string{"pipelines"},
			wantCode: 0, wantStdout: "Available Commands:", wantText: true},
		{name: "invalid output format", args: append(getPipeline, "--output", "csv"),
			wantCode: 2, wantStderr: "unknown output format: csv"},
		{name: "malformed upload flag", args: []string{"repos", "create-a-commit-by-uploading-a-file",
			"--workspace", "ws", "--repo-slug", "repo", "--file", "broken"},
			wantCode: 2, wantStderr: `invalid --file "broken"`},
		{name: "unauthorized", status: 401, body: notFound,
			args: getPipeline, wantCode: 3, wantStderr: "bitbucket API error 401"},
		{name: "forbidden", status: 403, body: notFound,
			args: getPipeline, wantCode: 3, wantStderr: "bitbucket API error 403"},
		{name: "no credentials", args: getPipeline, noAuth: true,
			wantCode: 3, wantStderr: "auth required"},
		{name: "internal API without cookies", args: []string{"project-branch-restrictions",
			"get-project-branch-restrictions-grouped-by-branch", "--workspace", "ws", "--project-key", "PROJ"},
			wantCode: 3, wantStderr: "requires cookie auth"},
		{name: "not found", status: 404, body: notFound,
			args: getPipeline, wantCode: 4, wantStderr: "bitbucket API error 404"},
		{name: "rate limited after retries", status: 429, body: notFound,
			args: getPipeline, wantCode: 5, wantStderr: "bitbucket API error 429"},
		{name: "rate limited beyond the Retry-After cap", status: 429, retryAfter: "3600", body: notFound,
			args: getPipeline, wantCode: 5, wantStderr: "rate limited, retry in 3600 s"},
		{name: "exit-status successful pipeline", status: 200, body: pipelineState("COMPLETED", "SUCCESSFUL"),
			args: append(getPipeline, "--exit-status"), wantCode: 0, wantStdout: `"SUCCESSFUL"`},
		{name: "exit-status failed pipeline", status: 200, body: pipelineState("COMPLETED", "FAILED"),
			args: append(getPipeline, "--exit-status"), wantCode: 8, wantStdout: `"FAILED"`,
			wantStderr: "result not successful: FAILED"},
		{name: "exit-status errored pipeline", status: 200, body: pipelineState("COMPLETED", "ERROR"),
			args: append(getPipeline, "--exit-status"), wantCode: 8, wantStdout: `"ERROR"`,
			wantStderr: "result not successful: ERROR"},
		{name: "exit-status running pipeline", status: 200, body: pipelineState("IN_PROGRESS", ""),
			args: append(getPipeline, "--exit-status"), wantCode: 8, wantStdout: `"IN_PROGRESS"`,
			wantStderr: "result not successful: IN_PROGRESS"},
		{name: "exit-status failed step", status: 200, body: pipelineState("COMPLETED", "FAILED"),
			args: append(getStep, "--exit-status"), wantCode: 8, wantStderr: "result not successful: FAILED"},
		{name: "exit-status failed commit status", status: 200, body: map[string]any{"key": "ci", "state": "FAILED"},
			args: append(getBuildStatus, "--exit-status"), wantCode: 8, wantStderr: "result not successful: FAILED"},
		{name: "exit-status successful commit status", status: 200, body: map[string]any{"key": "ci", "state": "SUCCESSFUL"},
			args: append(getBuildStatus, "--exit-status"), wantCode: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.status == 0 {
				tt.status = http.StatusTeapot
			}
			token := "test-token"
			if tt.noAuth {
				token = ""
			}
			code, stdout, stderr := runCLI(t, token, tt.status, tt.retryAfter, tt.body, tt.args...)
			if code != tt.wantCode {
				t.Fatalf("exit code = %d, want %d (stderr: %q)", code, tt.wantCode, stderr)
			}
			if !strings.Contains(stdout, tt.wantStdout) {
				t.Errorf("stdout = %q, want it to contain %q", stdout, tt.wantStdout)
			}
			if tt.wantStderr == "" {
				if stderr != "" {
					t.Errorf("stderr = %q, want empty", stderr)
				}
			} else if !strings.Contains(stderr, tt.wantStderr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr, tt.wantStderr)
			}
			if tt.wantCode != 0 && tt.wantCode != 8 && stdout != "" {
				t.Errorf("stdout = %q, want empty on error", stdout)
			}
			if tt.wantStdout != "" && !tt.wantText && !json.Valid([]byte(stdout)) {
				t.Errorf("stdout is not JSON: %q", stdout)
			}
		})
	}
}
