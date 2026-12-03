package tfprovider

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
	"github.com/FabianSchurig/bitbucket-cli/internal/operation"
)

// attributeReader reads Terraform attributes from a plan, state or config.
type attributeReader interface {
	GetAttribute(ctx context.Context, p path.Path, target interface{}) diag.Diagnostics
}

// definition returns the request layout of op for operation.Build.
func (op *OperationDef) definition() operation.Def {
	params := make([]operation.Param, 0, len(op.Params))
	for _, p := range op.Params {
		params = append(params, operation.Param{Name: p.Name, In: p.In, Type: p.Type, Required: p.Required})
	}
	fields := make([]operation.BodyField, 0, len(op.BodyFields))
	for _, bf := range op.BodyFields {
		fields = append(fields, operation.BodyField{Path: bf.Path, Type: bodyFieldOpenAPIType(bf)})
	}
	return operation.Def{
		ID:           op.OperationID,
		Method:       op.Method,
		Path:         op.Path,
		Params:       params,
		BodyFields:   fields,
		HasBody:      op.HasBody,
		BodyEnvelope: op.BodyEnvelope,
		Paginated:    op.Paginated,
	}
}

// bodyFieldOpenAPIType maps the Go type of a top-level body field to the
// type operation.Build checks. Objects and arrays are passed as read.
func bodyFieldOpenAPIType(bf BodyFieldDef) string {
	switch {
	case bf.IsObject || bf.IsArray:
		return ""
	case bf.Type == "int":
		return "integer"
	case bf.Type == "bool":
		return "boolean"
	default:
		return "string"
	}
}

// withoutBody and withoutParams split a definition into its parameter half
// and its request body half.
func withoutBody(def operation.Def) operation.Def {
	def.HasBody, def.BodyFields, def.BodyEnvelope = false, nil, ""
	return def
}

func withoutParams(def operation.Def) operation.Def {
	def.Params = nil
	return def
}

// bodyArgKey keeps body field arguments apart from parameters of the same
// name.
func bodyArgKey(path string) string { return "body." + path }

// requestArgs reads the arguments of def from Terraform attributes. Parameters
// come from source, or from fallback when they are null, unknown or empty in
// source. The body comes from source: the raw request_body when set, else
// the body fields. Null, unknown and empty values are unset.
func requestArgs(ctx context.Context, op *OperationDef, def operation.Def, source, fallback attributeReader, diags *diag.Diagnostics) operation.Args {
	args := operation.Args{Values: map[string]operation.Arg{}}
	if len(def.Params) > 0 {
		for _, p := range op.Params {
			if val, ok := readParamValue(ctx, ParamAttrName(p.Name), source, fallback, diags); ok {
				args.Values[p.Name] = operation.Value(val)
			}
		}
	}
	if !def.HasBody {
		return args
	}
	if raw := rawRequestBody(ctx, source, diags); raw != "" {
		args.RawBody = operation.Value(raw)
		return args
	}
	for _, bf := range op.BodyFields {
		if value, ok := bodyFieldValue(ctx, source, bf, diags); ok {
			args.Values[bodyArgKey(bf.Path)] = operation.Value(value)
		}
	}
	return args
}

func readParamValue(ctx context.Context, attrName string, source, fallback attributeReader, diags *diag.Diagnostics) (string, bool) {
	var val types.String
	d := source.GetAttribute(ctx, attrPath(attrName), &val)
	diags.Append(d...)
	if d.HasError() {
		return "", false
	}
	if isEmptyString(val) && fallback != nil {
		var fb types.String
		if fd := fallback.GetAttribute(ctx, attrPath(attrName), &fb); !fd.HasError() && !isEmptyString(fb) {
			val = fb
		}
	}
	if isEmptyString(val) {
		return "", false
	}
	return val.ValueString(), true
}

func isEmptyString(v types.String) bool {
	return v.IsNull() || v.IsUnknown() || v.ValueString() == ""
}

// buildRequest reads the arguments of def from Terraform attributes (see
// requestArgs) and assembles the request with operation.Build. Failures are
// reported in diags.
func buildRequest(ctx context.Context, op *OperationDef, def operation.Def, source, fallback attributeReader, diags *diag.Diagnostics) (handlers.Request, bool) {
	var readDiags diag.Diagnostics
	args := requestArgs(ctx, op, def, source, fallback, &readDiags)
	diags.Append(readDiags...)
	if readDiags.HasError() {
		return handlers.Request{}, false
	}
	req, err := operation.Build(def, args, operation.Options{BodyFieldKey: bodyArgKey})
	if err != nil {
		var missing *operation.MissingParamError
		var invalid *operation.InvalidArgError
		switch {
		case errors.As(err, &missing):
			diags.AddError("Missing Required Parameter",
				fmt.Sprintf("Parameter %q is required for operation %s", missing.Key, missing.Op))
		case errors.As(err, &invalid):
			diags.AddError("Invalid Attribute Value",
				fmt.Sprintf("Invalid %s for operation %s: %v", strings.TrimPrefix(invalid.Key, bodyArgKey("")), invalid.Op, invalid.Err))
		default:
			diags.AddError("Invalid Request", err.Error())
		}
		return handlers.Request{}, false
	}
	// Unset path parameters stay absent, as the resource ID fallback expects.
	for name, val := range req.PathParams {
		if val == "" {
			delete(req.PathParams, name)
		}
	}
	// Query values "", "0" and "false" are still dropped for Terraform:
	// sending them would change the requests of existing configurations.
	req.ExplicitQuery = false
	return req, true
}
