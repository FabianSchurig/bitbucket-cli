package spec

import (
	"bytes"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// View holds the view presets of a component schema (x-bb-view, injected by
// enrich_spec.py): the dot-path fields shown for each preset, in order.
type View struct {
	Concise  []string `yaml:"concise"`
	Detailed []string `yaml:"detailed"`
}

// SchemaView returns the view presets of the component schema name, or nil
// when it declares none.
func SchemaView(schemas map[string]any, name string) (*View, error) {
	s, _ := schemas[name].(map[string]any)
	raw, ok := s["x-bb-view"]
	if !ok {
		return nil, nil
	}
	b, err := yaml.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("schema %s: x-bb-view: %w", name, err)
	}
	var v View
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("schema %s: x-bb-view: %w", name, err)
	}
	for _, path := range append(append([]string{}, v.Concise...), v.Detailed...) {
		if path == "" || strings.HasPrefix(path, ".") || strings.HasSuffix(path, ".") || strings.Contains(path, "..") {
			return nil, fmt.Errorf("schema %s: x-bb-view: invalid field %q", name, path)
		}
	}
	return &v, nil
}
