// Package config loads the MCP server configuration.
//
// The configuration controls which tools are exposed to clients at runtime,
// allowing operators to filter dangerous endpoints (e.g. DELETE) and override
// tool descriptions without recompiling.
//
// The effective configuration is always the embedded default configuration
// with the optional user mcp_config.yaml merged over it:
//
//   - A key the user sets replaces the default value, including lists
//     (allowed_methods, ignored_tools, toolsets, exclude_tools,
//     primary_tools) and
//     descriptions.
//   - A key the user omits (or sets to null) keeps the default value.
//   - Maps (tool_overrides and their operations) merge key by key.
//
// Command-line Overrides are merged over the result with the same rule: a
// flag that is set replaces the value from the files.
//
// After merging, allowed_methods must name at least one known HTTP method,
// toolsets must be omitted or non-empty, and mode must be a known mode.
package config

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:embed default_mcp_config.yaml
var defaultYAML []byte

// DefaultConfigFile is the default filename looked for in the working directory.
const DefaultConfigFile = "mcp_config.yaml"

var knownMethods = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}

var knownModes = []string{"grouped", "tiered", "catalog"}

// Config holds the effective (merged and validated) MCP server configuration.
type Config struct {
	Server        ServerConfig
	ToolOverrides map[string]ToolOverrideItem
}

// ServerConfig controls which tools are exposed.
type ServerConfig struct {
	// Mode is the tool mode: "grouped", "tiered" or "catalog".
	Mode string
	// ReadOnly exposes only read operations, whatever the other settings say.
	ReadOnly bool
	// Toolsets lists the catalog groups to expose; nil exposes every group.
	Toolsets []string
	// ExcludeTools lists tool names to hide: a group tool (bitbucket_pr)
	// hides the group, a tier tool (bitbucket_pr_destructive) hides that tier.
	ExcludeTools   []string
	AllowedMethods []string
	IgnoredTools   []string
	// PrimaryTools lists the operation ids that catalog mode also exposes
	// as dedicated tools.
	PrimaryTools []string
	// AllowDestructiveWorkflows enables workflows whose tier is destructive
	// (default false). User-defined write workflows are always allowed when
	// policy exposes their operations.
	AllowDestructiveWorkflows bool
}

// Overrides are command-line settings merged over the configuration files.
// A nil field keeps the value from the files.
type Overrides struct {
	Mode         *string
	ReadOnly     *bool
	Toolsets     *[]string
	ExcludeTools *[]string
}

// ToolOverrideItem holds per-tool overrides.
type ToolOverrideItem struct {
	Description string
	Operations  map[string]OperationOverride
}

// OperationOverride holds per-operation overrides within a tool group.
type OperationOverride struct {
	Description string
}

// fileConfig mirrors the YAML file. Pointer fields distinguish "omitted"
// (nil, inherit the default) from "set" (replace the default).
type fileConfig struct {
	Server        fileServer                  `yaml:"server"`
	ToolOverrides map[string]fileToolOverride `yaml:"tool_overrides"`
}

type fileServer struct {
	Mode                      *string   `yaml:"mode"`
	ReadOnly                  *bool     `yaml:"read_only"`
	Toolsets                  *[]string `yaml:"toolsets"`
	ExcludeTools              *[]string `yaml:"exclude_tools"`
	AllowedMethods            *[]string `yaml:"allowed_methods"`
	IgnoredTools              *[]string `yaml:"ignored_tools"`
	PrimaryTools              *[]string `yaml:"primary_tools"`
	AllowDestructiveWorkflows *bool     `yaml:"allow_destructive_workflows"`
}

type fileToolOverride struct {
	Description *string                          `yaml:"description"`
	Operations  map[string]fileOperationOverride `yaml:"operations"`
}

type fileOperationOverride struct {
	Description *string `yaml:"description"`
}

// Load reads the user configuration from path, merges it over the embedded
// defaults and merges flags over the result. A missing file yields the
// embedded defaults.
func Load(path string, flags Overrides) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("reading config: %w", err)
		}
	}
	cfg, err := parse(data, flags)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// Parse parses a user YAML config and merges it over the embedded defaults.
// Empty data yields the embedded defaults.
// Unknown keys are rejected so that typos (e.g. "allowed_method" instead of
// "allowed_methods") do not silently fall back to a default.
func Parse(data []byte) (*Config, error) {
	return parse(data, Overrides{})
}

func parse(data []byte, flags Overrides) (*Config, error) {
	defaults, err := decode(defaultYAML)
	if err != nil {
		return nil, fmt.Errorf("embedded default config: %w", err)
	}
	user, err := decode(data)
	if err != nil {
		return nil, err
	}
	cli := fileConfig{Server: fileServer{
		Mode:         flags.Mode,
		ReadOnly:     flags.ReadOnly,
		Toolsets:     flags.Toolsets,
		ExcludeTools: flags.ExcludeTools,
	}}
	return resolve(merge(merge(defaults, user), cli))
}

// DefaultConfig returns the embedded default configuration.
func DefaultConfig() *Config {
	cfg, err := Parse(nil)
	if err != nil {
		panic(err)
	}
	return cfg
}

func decode(data []byte) (fileConfig, error) {
	var fc fileConfig
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&fc); err != nil && !errors.Is(err, io.EOF) {
		return fileConfig{}, fmt.Errorf("parsing config: %w", err)
	}
	return fc, nil
}

func merge(base, overlay fileConfig) fileConfig {
	out := fileConfig{
		Server:        base.Server,
		ToolOverrides: map[string]fileToolOverride{},
	}
	replace(&out.Server.Mode, overlay.Server.Mode)
	replace(&out.Server.ReadOnly, overlay.Server.ReadOnly)
	replace(&out.Server.Toolsets, overlay.Server.Toolsets)
	replace(&out.Server.ExcludeTools, overlay.Server.ExcludeTools)
	replace(&out.Server.AllowedMethods, overlay.Server.AllowedMethods)
	replace(&out.Server.IgnoredTools, overlay.Server.IgnoredTools)
	replace(&out.Server.PrimaryTools, overlay.Server.PrimaryTools)
	replace(&out.Server.AllowDestructiveWorkflows, overlay.Server.AllowDestructiveWorkflows)
	for name, t := range base.ToolOverrides {
		out.ToolOverrides[name] = t
	}
	for name, o := range overlay.ToolOverrides {
		b := out.ToolOverrides[name]
		merged := fileToolOverride{
			Description: b.Description,
			Operations:  map[string]fileOperationOverride{},
		}
		if o.Description != nil {
			merged.Description = o.Description
		}
		for id, op := range b.Operations {
			merged.Operations[id] = op
		}
		for id, op := range o.Operations {
			if op.Description != nil {
				merged.Operations[id] = op
			}
		}
		out.ToolOverrides[name] = merged
	}
	return out
}

func replace[T any](dst **T, overlay *T) {
	if overlay != nil {
		*dst = overlay
	}
}

func resolve(fc fileConfig) (*Config, error) {
	if fc.Server.AllowedMethods == nil || len(*fc.Server.AllowedMethods) == 0 {
		return nil, errors.New("server.allowed_methods must list at least one HTTP method " +
			`explicitly (e.g. ["GET"]); an empty list is rejected instead of meaning "allow all" or "deny all"`)
	}
	cfg := &Config{ToolOverrides: map[string]ToolOverrideItem{}}
	for _, m := range *fc.Server.AllowedMethods {
		upper := strings.ToUpper(strings.TrimSpace(m))
		if !slices.Contains(knownMethods, upper) {
			return nil, fmt.Errorf("server.allowed_methods: unknown HTTP method %q (valid: %s)",
				m, strings.Join(knownMethods, ", "))
		}
		cfg.Server.AllowedMethods = append(cfg.Server.AllowedMethods, upper)
	}
	if fc.Server.IgnoredTools != nil {
		cfg.Server.IgnoredTools = *fc.Server.IgnoredTools
	}
	if fc.Server.Mode != nil {
		cfg.Server.Mode = *fc.Server.Mode
	}
	if !slices.Contains(knownModes, cfg.Server.Mode) {
		return nil, fmt.Errorf("server.mode: unknown mode %q (valid: %s)", cfg.Server.Mode, strings.Join(knownModes, ", "))
	}
	if fc.Server.ReadOnly != nil {
		cfg.Server.ReadOnly = *fc.Server.ReadOnly
	}
	if fc.Server.Toolsets != nil {
		if len(*fc.Server.Toolsets) == 0 {
			return nil, errors.New("server.toolsets must list at least one toolset; omit it to expose every toolset")
		}
		cfg.Server.Toolsets = *fc.Server.Toolsets
	}
	if fc.Server.ExcludeTools != nil {
		cfg.Server.ExcludeTools = *fc.Server.ExcludeTools
	}
	if fc.Server.PrimaryTools != nil {
		cfg.Server.PrimaryTools = *fc.Server.PrimaryTools
	}
	if fc.Server.AllowDestructiveWorkflows != nil {
		cfg.Server.AllowDestructiveWorkflows = *fc.Server.AllowDestructiveWorkflows
	}
	for name, t := range fc.ToolOverrides {
		item := ToolOverrideItem{Operations: map[string]OperationOverride{}}
		if t.Description != nil {
			item.Description = *t.Description
		}
		for id, op := range t.Operations {
			if op.Description != nil {
				item.Operations[id] = OperationOverride{Description: *op.Description}
			}
		}
		cfg.ToolOverrides[name] = item
	}
	return cfg, nil
}

// IsMethodAllowed reports whether the given HTTP method is permitted.
// An empty allowed list permits nothing.
func (c *Config) IsMethodAllowed(method string) bool {
	return slices.Contains(c.Server.AllowedMethods, strings.ToUpper(method))
}

// IsToolIgnored reports whether the given tool name is in the ignored list.
func (c *Config) IsToolIgnored(name string) bool {
	return slices.Contains(c.Server.IgnoredTools, name)
}
