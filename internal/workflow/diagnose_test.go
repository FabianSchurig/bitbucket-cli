package workflow_test

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/config"
	"github.com/FabianSchurig/bitbucket-cli/internal/tokenbudget"
	"github.com/FabianSchurig/bitbucket-cli/internal/workflow"
)

const (
	diagnoseFixtures = "testdata/diagnose-pipeline-failure"
	pipeline43       = "{00000000-0000-4000-8000-000000000043}"
	buildStep        = "{00000000-0000-4000-8000-000000000102}"
	unitTestStep     = "{00000000-0000-4000-8000-000000000103}"
)

// fakePipelines is a Bitbucket API serving the diagnose-pipeline-failure
// fixtures. Step logs redirect (307) to a storage server that honours
// Range, as Bitbucket does for finished steps; the "Build and test" step
// has log, the "Unit tests" step has published test reports.
type fakePipelines struct {
	t   *testing.T
	log []byte
	// logStatus, when set, answers step log requests instead of the
	// redirect.
	logStatus int

	mu        sync.Mutex
	requests  []string // API paths
	logRanges []string // Range headers received by storage
}

func (f *fakePipelines) client() *client.BBClient {
	f.t.Helper()
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.logRanges = append(f.logRanges, r.Header.Get("Range"))
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(f.log))
	}))
	f.t.Cleanup(storage.Close)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, r.URL.Path)
		f.mu.Unlock()
		f.serveAPI(w, r, storage.URL)
	}))
	f.t.Cleanup(api.Close)
	c, err := client.NewClientWithConfig("fixture-user", "fixture-token", api.URL+"/2.0", "", "")
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *fakePipelines) serveAPI(w http.ResponseWriter, r *http.Request, storage string) {
	path, ok := strings.CutPrefix(r.URL.Path, "/2.0/repositories/acme/sample-repo/pipelines")
	steps := "/" + pipeline43 + "/steps"
	reports := steps + "/" + unitTestStep + "/test_reports"
	file := ""
	switch {
	case !ok:
	case path == "":
		q := r.URL.Query()
		if q.Get("target.branch") != "main" || q.Get("sort") != "-created_on" || q.Get("pagelen") != "10" {
			f.t.Errorf("pipelines listed with %s, want target.branch=main, sort=-created_on, pagelen=10", r.URL.RawQuery)
		}
		file = "pipelines.json"
	case path == "/"+pipeline43:
		file = "pipeline-43.json"
	case path == steps:
		file = "steps.json"
	case strings.HasPrefix(path, steps+"/") && strings.HasSuffix(path, "/log") && f.logStatus != 0:
		w.WriteHeader(f.logStatus)
		return
	case strings.HasPrefix(path, steps+"/") && strings.HasSuffix(path, "/log"):
		http.Redirect(w, r, storage+"/logs/step.txt", http.StatusTemporaryRedirect)
		return
	case path == reports:
		file = "test-reports.json"
	case path == reports+"/test_cases":
		file = "test-cases.json"
	case path == reports+"/test_cases/{00000000-0000-4000-8000-000000000201}/test_case_reasons":
		file = "test-case-reasons-201.json"
	case path == reports+"/test_cases/{00000000-0000-4000-8000-000000000203}/test_case_reasons":
		file = "test-case-reasons-203.json"
	}
	if file == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"type":"error","error":{"message":"Not found"}}`))
		return
	}
	data, err := os.ReadFile(filepath.Join(diagnoseFixtures, file))
	if err != nil {
		f.t.Fatal(err)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

func (f *fakePipelines) ranges() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.logRanges)
}

func (f *fakePipelines) apiRequests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// logRequests returns the steps whose log the API was asked for.
func (f *fakePipelines) logRequests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var steps []string
	for _, p := range f.requests {
		if rest, ok := strings.CutSuffix(p, "/log"); ok {
			steps = append(steps, rest[strings.LastIndex(rest, "/")+1:])
		}
	}
	return steps
}

func readLog(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(diagnoseFixtures, name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func diagnose(t *testing.T, f *fakePipelines, dir string, args workflow.Args) workflow.Result {
	t.Helper()
	e, err := workflow.New(workflow.Embedded(), workflow.Deps{
		Catalog: catalog.Default(), Policy: config.DefaultConfig(), Client: f.client(), Dir: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.Run(t.Context(), "diagnose_pipeline_failure", args)
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, res.Text)
	}
	if tokens := tokenbudget.EstimateTokens([]byte(res.Text)); tokens > 3000 {
		t.Errorf("output costs %d tokens, budget 3000:\n%s", tokens, res.Text)
	}
	return res
}

func TestRun_DiagnosePipelineFailure_Toolchains(t *testing.T) {
	tests := []struct {
		log, toolchain, command string
		want, hidden            []string
	}{
		{
			log: "pytest.log", toolchain: "pytest", command: "pytest -q",
			want: []string{
				">       assert cart.total(tax=0.2) == 12.5",
				"E       assert 12.0 == 12.5",
				"FAILED tests/test_cart.py::test_total_with_tax - assert 12.0 == 12.5",
			},
			hidden: []string{"Downloading pytest"},
		},
		{
			log: "gcc.log", toolchain: "gcc", command: "cmake --build build",
			want: []string{
				"/build/src/parser.c:42:17: error: 'buf_len' undeclared (first use in this function)",
				"if (len > buf_len) {",
				"[ 50%] Building C object CMakeFiles/app.dir/src/parser.c.o",
			},
			hidden: []string{"The C compiler identification"},
		},
		{
			log: "go.log", toolchain: "go", command: "go test ./...",
			want: []string{
				"   > --- FAIL: TestCheckout (0.00s)",
				"checkout_test.go:27: total = 11, want 12",
				"FAIL\texample.com/shop/checkout",
			},
			hidden: []string{"2026-11-30T10:43", "\x1b["},
		},
		{
			log: "npm.log", toolchain: "npm", command: "npm run build",
			want: []string{
				"src/cart.ts(14,7): error TS2322: Type 'string' is not assignable to type 'number'.",
				"npm ERR! command failed",
				"npm ERR! command sh -c tsc -p .",
			},
			hidden: []string{"added 312 packages"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.toolchain, func(t *testing.T) {
			f := &fakePipelines{t: t, log: readLog(t, tt.log)}
			res := diagnose(t, f, gitCheckout(t, "main"), workflow.Args{})

			for _, want := range append(tt.want,
				"1. kind: step · pipeline: #43 "+pipeline43+" · state: FAILED · failed_step: Build and test",
				"toolchain: "+tt.toolchain+" · scanned_bytes: ",
				"kind: error · failed_step: Build and test · toolchain: "+tt.toolchain+" · command: "+tt.command,
			) {
				if !strings.Contains(res.Text, want) {
					t.Errorf("output lacks %q:\n%s", want, res.Text)
				}
			}
			for _, hidden := range tt.hidden {
				if strings.Contains(res.Text, hidden) {
					t.Errorf("output contains %q:\n%s", hidden, res.Text)
				}
			}
			if got := f.logRequests(); !slices.Equal(got, []string{buildStep}) {
				t.Errorf("logs read = %v, want only %s: Unit tests has test reports", got, buildStep)
			}
		})
	}
}

func TestRun_DiagnosePipelineFailure_PrefersTestReports(t *testing.T) {
	f := &fakePipelines{t: t, log: readLog(t, "go.log")}
	res := diagnose(t, f, gitCheckout(t, "main"), workflow.Args{})

	for _, want := range []string{
		"kind: step · pipeline: #43 " + pipeline43 + " · state: FAILED · failed_step: Unit tests · step_uuid: " + unitTestStep + " · image: python:3.12 · source: test report",
		"kind: test · failed_step: Unit tests · test: tests.test_cart.test_total_with_tax\n   > AssertionError: assert 12.0 == 12.5\n",
		"kind: test · failed_step: Unit tests · test: tests.test_cart.test_discount_code\n   > KeyError: 'SPRING10'\n",
		"# note: newer pipelines on main did not fail: #44 STOPPED",
		"# diagnose_pipeline_failure: acme/sample-repo (branch main; inferred workspace, repo_slug, branch)",
	} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("output lacks %q:\n%s", want, res.Text)
		}
	}
	if strings.Contains(res.Text, "test_empty_cart") || strings.Contains(res.Text, "failed_step: Lint") {
		t.Errorf("output contains a passed test or step:\n%s", res.Text)
	}
	var steps []string
	for _, tr := range res.Trace {
		steps = append(steps, tr.Step)
	}
	if got := strings.Join(steps, ","); got != "pipeline,failed_steps,tests,diagnosis" {
		t.Errorf("trace steps = %s", got)
	}
}

// fillerLog returns n bytes of build output that no toolchain pattern
// matches.
func fillerLog(n int) []byte {
	var b bytes.Buffer
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "[INFO] Downloading from central: https://repo.example.test/maven2/org/example/lib-%d/1.0.%d/lib-%d-1.0.%d.jar\n", i%97, i, i%97, i)
	}
	data := b.Bytes()[:n]
	return data[:bytes.LastIndexByte(data, '\n')+1]
}

func TestRun_DiagnosePipelineFailure_MultiMBLogReadsOnlyItsTail(t *testing.T) {
	log := append(append([]byte("+ make build\n"), fillerLog(3<<20)...), readLog(t, "go.log")...)
	f := &fakePipelines{t: t, log: log}
	res := diagnose(t, f, gitCheckout(t, "main"), workflow.Args{})

	for _, want := range []string{
		fmt.Sprintf("scanned_bytes: 262144 · log_bytes: %d", len(log)),
		"--- FAIL: TestCheckout (0.00s)",
	} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("output lacks %q:\n%s", want, res.Text)
		}
	}
	if got := f.ranges(); !slices.Equal(got, []string{"bytes=-262145"}) {
		t.Errorf("storage got Range %q, want one request for the last 256 KB through the redirect", got)
	}
	if res.Next != "" {
		t.Errorf("output needs a cursor: %s", res.Next)
	}
	t.Logf("%d-byte log → %d tokens:\n%s", len(log), tokenbudget.EstimateTokens([]byte(res.Text)), res.Text)
}

func TestRun_DiagnosePipelineFailure_WidensWhenTailHasNoMatch(t *testing.T) {
	log := append(append(fillerLog(200<<10), readLog(t, "go.log")...), fillerLog(400<<10)...)
	f := &fakePipelines{t: t, log: log}
	res := diagnose(t, f, gitCheckout(t, "main"), workflow.Args{})

	if got := f.ranges(); !slices.Equal(got, []string{"bytes=-262145", "bytes=-1048577"}) {
		t.Errorf("storage got Range %q, want 256 KB then 1 MB", got)
	}
	if want := fmt.Sprintf("scanned_bytes: %d", len(log)); !strings.Contains(res.Text, want) || !strings.Contains(res.Text, "--- FAIL: TestCheckout") {
		t.Errorf("output lacks %q or the Go failure:\n%s", want, res.Text)
	}
}

func TestRun_DiagnosePipelineFailure_NoKnownPatternShowsTheLastLines(t *testing.T) {
	f := &fakePipelines{t: t, log: append(fillerLog(10<<10), "Killed\n"...)}
	res := diagnose(t, f, gitCheckout(t, "main"), workflow.Args{})

	for _, want := range []string{"kind: log_tail · failed_step: Build and test", "   > Killed\n", "no known error pattern"} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("output lacks %q:\n%s", want, res.Text)
		}
	}
}

func TestRun_DiagnosePipelineFailure_ExplicitPipeline(t *testing.T) {
	f := &fakePipelines{t: t, log: readLog(t, "npm.log")}
	res := diagnose(t, f, t.TempDir(), workflow.Args{
		Workspace: "acme", RepoSlug: "sample-repo",
		Inputs: map[string]any{"pipeline": strings.Trim(pipeline43, "{}")},
	})

	if !strings.Contains(res.Text, "npm ERR! command failed") {
		t.Errorf("output lacks the npm failure:\n%s", res.Text)
	}
	if got := f.apiRequests(); slices.Contains(got, "/2.0/repositories/acme/sample-repo/pipelines") {
		t.Errorf("listed pipelines although the pipeline was given: %v", got)
	}

	e, err := workflow.New(workflow.Embedded(), workflow.Deps{Catalog: catalog.Default(), Client: f.client(), Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.Run(t.Context(), "diagnose_pipeline_failure", workflow.Args{Inputs: map[string]any{"pipe": "x"}})
	if err == nil || !strings.Contains(err.Error(), `unknown input "pipe" (valid: pipeline)`) {
		t.Errorf("unknown input: err = %v", err)
	}
}

func TestList_DiagnosePipelineFailureDeclaresItsInput(t *testing.T) {
	e, err := workflow.New(workflow.Embedded(), workflow.Deps{Catalog: catalog.Default()})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range e.List() {
		if s.Name != "diagnose_pipeline_failure" {
			continue
		}
		if len(s.Inputs) != 1 || s.Inputs[0].Name != "pipeline" || s.Inputs[0].Type != workflow.InputString || s.Tier != catalog.TierRead || s.Target != workflow.TargetRepo {
			t.Errorf("spec = %+v", s)
		}
		return
	}
	t.Error("diagnose_pipeline_failure is not embedded")
}

func TestRun_DiagnosePipelineFailure_LogErrors(t *testing.T) {
	f := &fakePipelines{t: t, logStatus: http.StatusNotFound}
	res := diagnose(t, f, gitCheckout(t, "main"), workflow.Args{})
	if !strings.Contains(res.Text, "# note: step Build and test: log not read: bitbucket API error 404") {
		t.Errorf("a missing log is not a note:\n%s", res.Text)
	}

	f = &fakePipelines{t: t, logStatus: http.StatusForbidden}
	e, err := workflow.New(workflow.Embedded(), workflow.Deps{Catalog: catalog.Default(), Client: f.client(), Dir: gitCheckout(t, "main")})
	if err != nil {
		t.Fatal(err)
	}
	var apiErr *client.APIError
	if _, err := e.Run(t.Context(), "diagnose_pipeline_failure", workflow.Args{}); !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
		t.Errorf("a forbidden log: err = %v, want the 403", err)
	}
}
