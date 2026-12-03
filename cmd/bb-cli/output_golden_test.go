package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fatih/color"
)

const prFixtures = "../../internal/view/testdata"

// TestOutputGolden pins what bb-cli prints for a pull request and a list of
// ten in every output format. The json goldens are the scripting contract
// (piped to jq) and must stay byte-identical.
func TestOutputGolden(t *testing.T) {
	noColor, local := color.NoColor, time.Local
	color.NoColor, time.Local = true, time.UTC
	t.Cleanup(func() { color.NoColor, time.Local = noColor, local })

	repo := []string{"--workspace", "acme", "--repo-slug", "sample-repo"}
	commands := []struct {
		name    string
		fixture string
		args    []string
	}{
		{"pr-get", "pullrequest.json", append([]string{"pr", "get-a-pull-request", "--pull-request-id", "1"}, repo...)},
		{"pr-list", "pullrequests.json", append([]string{"pr", "list-pull-requests"}, repo...)},
	}
	for _, c := range commands {
		body, err := os.ReadFile(filepath.Join(prFixtures, c.fixture))
		if err != nil {
			t.Fatal(err)
		}
		for _, format := range []string{"json", "table", "markdown", "id"} {
			t.Run(c.name+"/"+format, func(t *testing.T) {
				code, stdout, stderr := runCLIWith(t, "test-token", func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write(body)
				}, append(c.args, "--output", format)...)
				if code != 0 {
					t.Fatalf("exit code %d, stderr: %s", code, stderr)
				}
				assertGolden(t, filepath.Join("testdata", "output", c.name+"."+format+".golden"), stdout)
			})
		}
	}
}

func assertGolden(t *testing.T, path, got string) {
	t.Helper()
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run `go test ./cmd/bb-cli -run TestOutputGolden -update` to create it)", err)
	}
	if !bytes.Equal([]byte(got), want) {
		t.Fatalf("output differs from %s:\n%s", path, firstDiff(string(want), got))
	}
}
