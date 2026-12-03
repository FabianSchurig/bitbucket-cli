package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/config"
)

var update = flag.Bool("update", false, "rewrite golden files")

const toolsListGolden = "testdata/tools_list.golden.json"

// TestToolsList_Golden pins the tools/list response for the embedded default
// configuration. Regenerate with: go test ./cmd/bb-mcp -run Golden -update
func TestToolsList_Golden(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0.0.1"}, nil)
	registerAllTools(server, config.DefaultConfig(), nil)

	res, err := connect(t, server).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	got, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')

	if *update {
		if err := os.MkdirAll(filepath.Dir(toolsListGolden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(toolsListGolden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(toolsListGolden)
	if err != nil {
		t.Fatalf("reading golden file (run with -update to create it): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("tools/list differs from %s; rerun with -update and review the diff", toolsListGolden)
	}
}
