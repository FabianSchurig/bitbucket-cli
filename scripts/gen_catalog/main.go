// gen_catalog reads every schema YAML file and writes the data-only operation
// catalog embedded by internal/catalog.
//
// Usage: go run scripts/gen_catalog/main.go <output.json> <schema.yaml>...
//
// Groups are sorted by ID and operations keep spec.BuildOperations order, so
// the output is deterministic. This script is run in CI whenever the schema
// changes.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"sort"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/scripts/internal/spec"
)

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintf(os.Stderr, "Usage: %s <output.json> <schema.yaml>...\n", os.Args[0])
		os.Exit(1)
	}
	outputPath := os.Args[1]

	var cat catalog.Catalog
	ops := 0
	for _, schemaPath := range os.Args[2:] {
		schema, err := spec.LoadSchema(schemaPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", schemaPath, err)
			os.Exit(1)
		}
		group, err := buildGroup(schema)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", schemaPath, err)
			os.Exit(1)
		}
		ops += len(group.Operations)
		cat.Groups = append(cat.Groups, group)
	}
	sort.Slice(cat.Groups, func(i, j int) bool { return cat.Groups[i].ID < cat.Groups[j].ID })
	for i := 1; i < len(cat.Groups); i++ {
		if cat.Groups[i].ID == cat.Groups[i-1].ID {
			fmt.Fprintf(os.Stderr, "duplicate group %q\n", cat.Groups[i].ID)
			os.Exit(1)
		}
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(cat); err != nil {
		fmt.Fprintf(os.Stderr, "encoding catalog: %v\n", err)
		os.Exit(1)
	}
	if err := os.WriteFile(outputPath, buf.Bytes(), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "writing output file: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Generated catalog with %d groups and %d operations → %s\n", len(cat.Groups), ops, outputPath)
}

func buildGroup(schema *spec.Schema) (catalog.Group, error) {
	_, use, short, _ := spec.CommandMeta(schema.Info)
	group := catalog.Group{ID: use, Summary: short}
	for _, op := range spec.BuildOperations(schema) {
		o, err := buildOperation(use, op)
		if err != nil {
			return catalog.Group{}, err
		}
		view, err := spec.OperationView(schema.Components.Schemas, op)
		if err != nil {
			return catalog.Group{}, fmt.Errorf("operation %s: %w", op.OperationID, err)
		}
		if view != nil {
			o.View = &catalog.View{Concise: view.Concise, Detailed: view.Detailed, ID: view.ID, FullText: view.FullText}
		}
		group.Operations = append(group.Operations, o)
	}
	return group, nil
}

func buildOperation(group string, op spec.OperationDef) (catalog.Operation, error) {
	tier, err := catalog.OperationTier(op.Method, op.Risk)
	if err != nil {
		return catalog.Operation{}, fmt.Errorf("operation %s: %w", op.OperationID, err)
	}
	params := make([]catalog.Param, 0, len(op.Params))
	for _, p := range op.Params {
		params = append(params, catalog.Param{Name: p.Name, In: p.In, Type: p.Type, Required: p.Required})
	}
	return catalog.Operation{
		ID:           op.OperationID,
		Group:        group,
		Method:       op.Method,
		Path:         op.Path,
		Summary:      op.Summary,
		Description:  op.Description,
		Deprecated:   op.Deprecated,
		Params:       params,
		HasBody:      op.HasBody,
		Body:         bodyFields(op.BodyFields),
		BodyEnvelope: op.BodyEnvelope,
		Paginated:    op.Paginated,
		Multipart:    op.MultipartFiles,
		Scopes:       op.Scopes,
		Tier:         tier,
	}, nil
}

func bodyFields(fields []spec.BodyField) []catalog.BodyField {
	if len(fields) == 0 {
		return nil
	}
	out := make([]catalog.BodyField, 0, len(fields))
	for _, f := range fields {
		typ := spec.OpenAPIType(f.GoType)
		switch {
		case f.IsObject:
			typ = "object"
		case f.IsArray, f.JSONArray:
			typ = "array"
		}
		out = append(out, catalog.BodyField{
			Name:        f.Path,
			Type:        typ,
			Description: f.Desc,
			Enum:        f.Enum,
			Required:    f.Required,
			Fields:      bodyFields(f.ItemFields),
		})
	}
	return out
}
