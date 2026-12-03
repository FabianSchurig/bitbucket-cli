package spec

import (
	"bytes"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// View holds the view presets of a response (x-bb-view, injected by
// enrich_spec.py): the dot-path fields shown for each preset, in order, the
// identifier keys of the id format and the text fields concise never cuts.
type View struct {
	Concise  []string `yaml:"concise"`
	Detailed []string `yaml:"detailed"`
	ID       []string `yaml:"id"`
	FullText []string `yaml:"full_text"`
}

// SchemaView returns the view presets of the component schema name, or nil
// when it declares none.
func SchemaView(schemas map[string]any, name string) (*View, error) {
	s, _ := schemas[name].(map[string]any)
	raw, ok := s["x-bb-view"]
	if !ok {
		return nil, nil
	}
	v, err := decodeView(raw)
	if err != nil {
		return nil, fmt.Errorf("schema %s: x-bb-view: %w", name, err)
	}
	return v, nil
}

// OperationView returns the view presets of op: its own x-bb-view, for
// operations whose response schema Bitbucket does not publish, or else
// those of its response schema.
func OperationView(schemas map[string]any, op OperationDef) (*View, error) {
	if op.View == nil {
		return SchemaView(schemas, op.ResponseSchema)
	}
	v, err := decodeView(op.View)
	if err != nil {
		return nil, fmt.Errorf("x-bb-view: %w", err)
	}
	return v, nil
}

func decodeView(raw any) (*View, error) {
	b, err := yaml.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var v View
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	for _, paths := range [][]string{v.Concise, v.Detailed, v.ID, v.FullText} {
		for _, path := range paths {
			if path == "" || strings.HasPrefix(path, ".") || strings.HasSuffix(path, ".") || strings.Contains(path, "..") {
				return nil, fmt.Errorf("invalid field %q", path)
			}
		}
	}
	return &v, nil
}
