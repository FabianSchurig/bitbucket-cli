package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mcp_config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func mustParse(t *testing.T, content string) *Config {
	t.Helper()
	cfg, err := Parse([]byte(content))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return cfg
}

func assertDefaultSafety(t *testing.T, cfg *Config) {
	t.Helper()
	if cfg.IsMethodAllowed("DELETE") {
		t.Error("DELETE should be denied by the embedded default")
	}
	for _, m := range []string{"GET", "POST", "PUT", "PATCH"} {
		if !cfg.IsMethodAllowed(m) {
			t.Errorf("%s should be allowed by the embedded default", m)
		}
	}
	for _, tool := range []string{"bitbucket_addon", "bitbucket_properties"} {
		if !cfg.IsToolIgnored(tool) {
			t.Errorf("%s should be hidden by the embedded default", tool)
		}
	}
}

func TestLoad_MissingFile_UsesEmbeddedDefault(t *testing.T) {
	cfg, err := Load("/nonexistent/mcp_config.yaml", Overrides{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assertDefaultSafety(t, cfg)
	if cfg.ToolOverrides["bitbucket_pr"].Description == "" {
		t.Error("embedded default should override the bitbucket_pr description")
	}
}

func TestDefaultConfig_IsEmbeddedDefault(t *testing.T) {
	assertDefaultSafety(t, DefaultConfig())
}

func TestParse_EmptyInput_UsesEmbeddedDefault(t *testing.T) {
	for _, content := range []string{"", "# only a comment\n", "server: {}\n"} {
		assertDefaultSafety(t, mustParse(t, content))
	}
}

func TestLoad_SingleToolOverride_KeepsDefaultSafety(t *testing.T) {
	path := writeConfig(t, `
tool_overrides:
  bitbucket_search:
    description: "Custom search description"
`)
	cfg, err := Load(path, Overrides{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDefaultSafety(t, cfg)
	if got := cfg.ToolOverrides["bitbucket_search"].Description; got != "Custom search description" {
		t.Errorf("user description not applied, got %q", got)
	}
	if cfg.ToolOverrides["bitbucket_search"].Operations["searchWorkspace"].Description == "" {
		t.Error("default operation description of the overridden tool should be kept")
	}
	if cfg.ToolOverrides["bitbucket_pipelines"].Description == "" {
		t.Error("default overrides of other tools should be kept")
	}
}

func TestParse_ToolOverrides_MergeByKey(t *testing.T) {
	defaults := DefaultConfig().ToolOverrides["bitbucket_pr"]
	cfg := mustParse(t, `
tool_overrides:
  bitbucket_pr:
    operations:
      listPullRequests:
        description: "Custom list"
      mergeAPullRequest:
        description: ""
      getAPullRequest: {}
`)
	pr := cfg.ToolOverrides["bitbucket_pr"]

	if pr.Description != defaults.Description {
		t.Error("omitted tool description should inherit the default")
	}
	if got := pr.Operations["listPullRequests"].Description; got != "Custom list" {
		t.Errorf("listPullRequests: got %q, want user description", got)
	}
	if got := pr.Operations["mergeAPullRequest"].Description; got != "" {
		t.Errorf("explicit empty description should reset to the generated one, got %q", got)
	}
	if got := pr.Operations["getAPullRequest"].Description; got != defaults.Operations["getAPullRequest"].Description {
		t.Errorf("omitted operation description should inherit the default, got %q", got)
	}
	if got := pr.Operations["approveAPullRequest"].Description; got != defaults.Operations["approveAPullRequest"].Description {
		t.Errorf("untouched operation should keep the default, got %q", got)
	}
}

func TestParse_AllowedMethods_ReplaceDefault(t *testing.T) {
	cfg := mustParse(t, `
server:
  allowed_methods: ["get", "Delete"]
`)
	for method, want := range map[string]bool{"GET": true, "get": true, "DELETE": true, "POST": false, "PATCH": false} {
		if got := cfg.IsMethodAllowed(method); got != want {
			t.Errorf("IsMethodAllowed(%q) = %v, want %v", method, got, want)
		}
	}
	if !cfg.IsToolIgnored("bitbucket_addon") {
		t.Error("omitted ignored_tools should inherit the default")
	}
}

func TestParse_AllowedMethods_NullInheritsDefault(t *testing.T) {
	assertDefaultSafety(t, mustParse(t, `
server:
  allowed_methods:
`))
}

func TestParse_IgnoredTools_ReplaceDefault(t *testing.T) {
	cfg := mustParse(t, `
server:
  ignored_tools: [bitbucket_search]
`)
	if !cfg.IsToolIgnored("bitbucket_search") {
		t.Error("bitbucket_search should be ignored")
	}
	if cfg.IsToolIgnored("bitbucket_addon") {
		t.Error("a set ignored_tools list replaces the default list")
	}
	if cfg.IsMethodAllowed("DELETE") {
		t.Error("omitted allowed_methods should inherit the default")
	}

	cfg = mustParse(t, `
server:
  ignored_tools: []
`)
	if cfg.IsToolIgnored("bitbucket_addon") || cfg.IsToolIgnored("bitbucket_properties") {
		t.Error("an explicitly empty ignored_tools list should hide nothing")
	}
}

func TestLoad_Errors(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name:    "empty allowed_methods",
			content: "server:\n  allowed_methods: []\n",
			wantErr: "server.allowed_methods must list at least one HTTP method",
		},
		{
			name:    "unknown method",
			content: "server:\n  allowed_methods: [GET, FETCH]\n",
			wantErr: `unknown HTTP method "FETCH"`,
		},
		{
			name:    "unknown field",
			content: "server:\n  allowed_method: [GET]\n",
			wantErr: "field allowed_method not found",
		},
		{
			name:    "invalid YAML",
			content: "{invalid",
			wantErr: "parsing config",
		},
		{
			name:    "unknown mode",
			content: "server:\n  mode: flat\n",
			wantErr: `server.mode: unknown mode "flat"`,
		},
		{
			name:    "empty toolsets",
			content: "server:\n  toolsets: []\n",
			wantErr: "server.toolsets must list at least one toolset",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeConfig(t, tt.content)
			_, err := Load(path, Overrides{})
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tt.wantErr) || !strings.Contains(err.Error(), path) {
				t.Errorf("error %q should mention %q and the file path", err, tt.wantErr)
			}
		})
	}
}

func TestParse_ToolSelectionDefaults(t *testing.T) {
	s := DefaultConfig().Server
	if s.Mode != "grouped" || s.ReadOnly || s.AllowDestructiveWorkflows || s.Toolsets != nil || len(s.ExcludeTools) != 0 {
		t.Errorf("default: mode %q, read_only %v, allow_destructive_workflows %v, toolsets %v, exclude_tools %v; want grouped, false, false, all, none",
			s.Mode, s.ReadOnly, s.AllowDestructiveWorkflows, s.Toolsets, s.ExcludeTools)
	}
	if got := strings.Join(s.PrimaryTools, ","); got != "listPullRequests,getAPullRequest,listCommentsOnAPullRequest,getPipelinesForRepository" {
		t.Errorf("default primary_tools %s", got)
	}
}

func TestParse_AllowDestructiveWorkflows(t *testing.T) {
	cfg, err := Parse([]byte("server: {allow_destructive_workflows: true}"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Server.AllowDestructiveWorkflows {
		t.Error("expected allow_destructive_workflows=true")
	}
}

func TestParse_PrimaryToolsReplaceDefaults(t *testing.T) {
	for yaml, want := range map[string]string{
		"server: {mode: catalog, primary_tools: [listTags, getACommit]}": "listTags,getACommit",
		"server: {mode: catalog, primary_tools: []}":                     "",
	} {
		cfg, err := Parse([]byte(yaml))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(cfg.Server.PrimaryTools, ","); cfg.Server.Mode != "catalog" || got != want {
			t.Errorf("%s: mode %q, primary_tools %q; want catalog, %q", yaml, cfg.Server.Mode, got, want)
		}
	}
}

func TestLoad_FlagsReplaceFileValues(t *testing.T) {
	path := writeConfig(t, `
server:
  mode: tiered
  read_only: true
  toolsets: [pr, repos]
  exclude_tools: [bitbucket_pr_destructive]
`)
	fromFile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	s := fromFile.Server
	if s.Mode != "tiered" || !s.ReadOnly || strings.Join(s.Toolsets, ",") != "pr,repos" ||
		strings.Join(s.ExcludeTools, ",") != "bitbucket_pr_destructive" {
		t.Fatalf("file values not applied: %+v", s)
	}
	assertDefaultSafety(t, fromFile)

	mode, readOnly := "grouped", false
	toolsets, exclude := []string{"pipelines"}, []string{}
	cfg, err := Load(path, Overrides{Mode: &mode, ReadOnly: &readOnly, Toolsets: &toolsets, ExcludeTools: &exclude})
	if err != nil {
		t.Fatal(err)
	}
	s = cfg.Server
	if s.Mode != "grouped" || s.ReadOnly || strings.Join(s.Toolsets, ",") != "pipelines" || len(s.ExcludeTools) != 0 {
		t.Errorf("flags should replace file values: %+v", s)
	}

	partial, err := Load(path, Overrides{Mode: &mode})
	if err != nil {
		t.Fatal(err)
	}
	if !partial.Server.ReadOnly || len(partial.Server.Toolsets) != 2 {
		t.Errorf("unset flags should keep file values: %+v", partial.Server)
	}
}

func TestLoad_InvalidFlags(t *testing.T) {
	path := writeConfig(t, "")
	mode := "flat"
	if _, err := Load(path, Overrides{Mode: &mode}); err == nil || !strings.Contains(err.Error(), "unknown mode") {
		t.Errorf("expected an unknown mode error, got %v", err)
	}
	empty := []string{}
	if _, err := Load(path, Overrides{Toolsets: &empty}); err == nil || !strings.Contains(err.Error(), "toolsets") {
		t.Errorf("expected an empty toolsets error, got %v", err)
	}
}

func TestIsMethodAllowed_EmptyConfigDeniesAll(t *testing.T) {
	var cfg Config
	if cfg.IsMethodAllowed("GET") {
		t.Error("a Config without allowed methods must not allow anything")
	}
}
