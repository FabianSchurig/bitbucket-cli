// Package catalog holds the generated, data-only description of every
// Bitbucket API operation exposed by bb-mcp.
//
// The data lives in catalog.gen.json, written by scripts/gen_catalog from
// schema/*-schema.yaml. It carries no interface text: tool names, tool
// descriptions and input schemas are built from it at runtime by the Tool
// surface in internal/mcptools.
package catalog

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode"
)

//go:embed catalog.gen.json
var embedded []byte

// Catalog lists the operation groups, sorted by group ID.
type Catalog struct {
	Groups []Group `json:"groups"`
}

// Group is a set of related operations, one per schema/*-schema.yaml file.
type Group struct {
	ID         string      `json:"id"`      // e.g. "pr", "repos"
	Summary    string      `json:"summary"` // e.g. "Manage Bitbucket pull requests"
	Operations []Operation `json:"operations"`
}

// Operation describes one Bitbucket API operation.
type Operation struct {
	ID           string      `json:"id"`
	Group        string      `json:"group"`
	Method       string      `json:"method"`
	Path         string      `json:"path"`
	Summary      string      `json:"summary,omitempty"`
	Description  string      `json:"description,omitempty"`
	Deprecated   bool        `json:"deprecated,omitempty"`
	Params       []Param     `json:"params,omitempty"`
	HasBody      bool        `json:"has_body,omitempty"`
	Body         []BodyField `json:"body,omitempty"`
	BodyEnvelope string      `json:"body_envelope,omitempty"`
	Paginated    bool        `json:"paginated,omitempty"`
	Multipart    bool        `json:"multipart,omitempty"`
	Scopes       []string    `json:"scopes,omitempty"`
	View         *View       `json:"view,omitempty"`
	Tier         Tier        `json:"tier"`
}

// View lists the dot-path response fields shown by the concise and detailed
// views, in display order, the identifier keys of the id format and the text
// fields concise never cuts (x-bb-view of the operation or its response
// schema).
type View struct {
	Concise  []string `json:"concise,omitempty"`
	Detailed []string `json:"detailed,omitempty"`
	ID       []string `json:"id,omitempty"`
	FullText []string `json:"full_text,omitempty"`
}

// Tier classifies what an operation does to Bitbucket state.
type Tier string

// Tiers, from least to most risky.
const (
	TierRead        Tier = "read"
	TierWrite       Tier = "write"
	TierDestructive Tier = "destructive"
)

// Tiers lists every tier, from least to most risky.
var Tiers = []Tier{TierRead, TierWrite, TierDestructive}

// Valid reports whether t is one of Tiers.
func (t Tier) Valid() bool {
	return slices.Contains(Tiers, t)
}

// OperationTier returns the tier of an operation: risk when set (the
// x-bb-risk overlay), else the tier implied by method. GET, HEAD and OPTIONS
// read, DELETE is destructive, and every other method writes.
func OperationTier(method, risk string) (Tier, error) {
	if risk != "" {
		t := Tier(risk)
		if !t.Valid() {
			return "", fmt.Errorf("unknown risk tier %q (valid: read, write, destructive)", risk)
		}
		return t, nil
	}
	switch strings.ToUpper(method) {
	case "GET", "HEAD", "OPTIONS":
		return TierRead, nil
	case "DELETE":
		return TierDestructive, nil
	default:
		return TierWrite, nil
	}
}

// Param is a path or query parameter.
type Param struct {
	Name     string `json:"name"`
	In       string `json:"in"`   // "path" or "query"
	Type     string `json:"type"` // "string", "integer" or "boolean"
	Required bool   `json:"required,omitempty"`
}

// BodyField is a node of the nested request body schema.
type BodyField struct {
	Name        string      `json:"name"`
	Type        string      `json:"type"` // "string", "integer", "boolean", "object" or "array"
	Description string      `json:"description,omitempty"`
	Enum        []string    `json:"enum,omitempty"` // allowed values of a scalar field
	Required    bool        `json:"required,omitempty"`
	Fields      []BodyField `json:"fields,omitempty"` // object properties or array item fields
}

// FlatBodyField is a scalar request body field addressed by its dotted path.
type FlatBodyField struct {
	Path        string // e.g. "source.branch.name"
	Type        string // "string", "integer" or "boolean"; arrays are passed as "string"
	Description string
}

var (
	defaultOnce    sync.Once
	defaultCatalog *Catalog
	defaultErr     error
)

// Default returns the embedded catalog. It panics if the embedded data is
// invalid, which TestDefault rules out at build time.
func Default() *Catalog {
	defaultOnce.Do(func() {
		defaultCatalog, defaultErr = Parse(embedded)
	})
	if defaultErr != nil {
		panic(fmt.Sprintf("embedded catalog: %v", defaultErr))
	}
	return defaultCatalog
}

// Parse decodes catalog JSON and sorts the groups by ID. Unknown fields and
// operations without a valid tier are rejected so a catalog written by a
// different generator is not misread.
func Parse(data []byte) (*Catalog, error) {
	var c Catalog
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("decoding catalog: %w", err)
	}
	for _, g := range c.Groups {
		for _, op := range g.Operations {
			if !op.Tier.Valid() {
				return nil, fmt.Errorf("operation %s: invalid tier %q", op.ID, op.Tier)
			}
		}
	}
	sort.SliceStable(c.Groups, func(i, j int) bool { return c.Groups[i].ID < c.Groups[j].ID })
	return &c, nil
}

// FlatBodyFields flattens nested objects into dotted paths in schema order.
// Arrays stay single fields. Paths that differ only in separators or the case
// of a segment's first letter (e.g. "subject.type" and "subject_type") keep
// the first occurrence.
func (op Operation) FlatBodyFields() []FlatBodyField {
	var flat []FlatBodyField
	seen := map[string]bool{}
	var walk func(fields []BodyField, prefix string)
	walk = func(fields []BodyField, prefix string) {
		for _, f := range fields {
			path := f.Name
			if prefix != "" {
				path = prefix + "." + f.Name
			}
			if f.Type == "object" && len(f.Fields) > 0 {
				walk(f.Fields, path)
				continue
			}
			key := dedupKey(path)
			if seen[key] {
				continue
			}
			seen[key] = true
			flat = append(flat, FlatBodyField{Path: path, Type: scalarType(f.Type), Description: f.Description})
		}
	}
	walk(op.Body, "")
	return flat
}

func scalarType(t string) string {
	switch t {
	case "integer", "boolean":
		return t
	default:
		return "string"
	}
}

var nonAlnum = regexp.MustCompile(`[^a-zA-Z0-9]+`)

// dedupKey matches the CLI flag variable naming in scripts/internal/spec, so
// MCP and CLI drop the same colliding fields.
func dedupKey(path string) string {
	var b strings.Builder
	for _, part := range nonAlnum.Split(path, -1) {
		if part == "" {
			continue
		}
		r := []rune(part)
		r[0] = unicode.ToUpper(r[0])
		b.WriteString(string(r))
	}
	return b.String()
}
