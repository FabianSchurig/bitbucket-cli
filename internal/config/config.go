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
//     (allowed_methods, ignored_tools) and descriptions.
//   - A key the user omits (or sets to null) keeps the default value.
//   - Maps (tool_overrides and their operations) merge key by key.
//
// After merging, allowed_methods must name at least one known HTTP method.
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

// Config holds the effective (merged and validated) MCP server configuration.
type Config struct {
	Server        ServerConfig
	ToolOverrides map[string]ToolOverrideItem
}

// ServerConfig controls which tools are exposed.
type ServerConfig struct {
	AllowedMethods []string
	IgnoredTools   []string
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
	AllowedMethods *[]string `yaml:"allowed_methods"`
	IgnoredTools   *[]string `yaml:"ignored_tools"`
}

type fileToolOverride struct {
	Description *string                          `yaml:"description"`
	Operations  map[string]fileOperationOverride `yaml:"operations"`
}

type fileOperationOverride struct {
	Description *string `yaml:"description"`
}

// Load reads the user configuration from path and merges it over the embedded
// defaults. A missing file yields the embedded defaults.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("reading config: %w", err)
		}
	}
	cfg, err := Parse(data)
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
	defaults, err := decode(defaultYAML)
	if err != nil {
		return nil, fmt.Errorf("embedded default config: %w", err)
	}
	user, err := decode(data)
	if err != nil {
		return nil, err
	}
	return resolve(merge(defaults, user))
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
	if overlay.Server.AllowedMethods != nil {
		out.Server.AllowedMethods = overlay.Server.AllowedMethods
	}
	if overlay.Server.IgnoredTools != nil {
		out.Server.IgnoredTools = overlay.Server.IgnoredTools
	}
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
