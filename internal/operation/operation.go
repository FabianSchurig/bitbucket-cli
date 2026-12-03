// Package operation turns the arguments of one Bitbucket API operation into a
// dispatchable request: path and query placement, body fields, raw bodies,
// body envelopes, multipart uploads, repository inference and validation.
//
// Every argument carries explicit presence, so an argument that is set to
// false, 0 or "" is sent, and an argument that is not set is omitted.
package operation

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
)

// Param describes a path or query parameter.
type Param struct {
	Name     string
	In       string // "path" or "query"
	Type     string // "string", "integer" or "boolean"
	Required bool
	Desc     string // help text, e.g. a CLI flag's usage; not used by Build
}

// BodyField describes a flattened request body field.
type BodyField struct {
	Path string // dot-separated, e.g. "source.branch.name"
	Type string // "string", "integer" or "boolean"
	Desc string // help text, e.g. a CLI flag's usage; not used by Build
}

// Def describes one API operation.
type Def struct {
	ID           string
	Method       string
	Path         string
	Params       []Param
	BodyFields   []BodyField
	HasBody      bool
	BodyEnvelope string
	Paginated    bool
	// Multipart sends the query parameters as form fields and Args.Files as
	// file fields (x-bb-multipart-files).
	Multipart bool
}

// Arg is one argument value. Set reports whether the caller supplied it;
// Value is ignored when Set is false.
type Arg struct {
	Value any
	Set   bool
}

// Value returns an Arg that is set to v.
func Value(v any) Arg {
	return Arg{Value: v, Set: true}
}

// Args holds the arguments of one call.
type Args struct {
	// Values holds parameters and body fields by the caller's key (see
	// Options.ParamKey and Options.BodyFieldKey). Keys the operation does not
	// declare are ignored.
	Values  map[string]Arg
	RawBody Arg // raw JSON string; replaces the body fields when set
	Files   []handlers.UploadFile
}

// Options configures Build.
type Options struct {
	// ParamKey and BodyFieldKey return the Args.Values key of a parameter
	// name or body field path, e.g. "body_content_raw" for "content.raw".
	// Nil uses the name or path itself.
	ParamKey     func(name string) string
	BodyFieldKey func(path string) string
	// InferRepo fills empty "workspace" and "repo_slug" entries of the path
	// parameters (see handlers.InferRepoContext). Nil disables inference.
	InferRepo func(pathParams map[string]string)
}

func (o Options) paramKey(name string) string {
	if o.ParamKey == nil {
		return name
	}
	return o.ParamKey(name)
}

func (o Options) bodyFieldKey(path string) string {
	if o.BodyFieldKey == nil {
		return path
	}
	return o.BodyFieldKey(path)
}

// MissingParamError reports a required parameter that is neither set nor
// inferred. Key is the caller's key for it.
type MissingParamError struct {
	Op  string
	Key string
}

func (e *MissingParamError) Error() string {
	return fmt.Sprintf("missing required parameter: %s (for operation %s)", e.Key, e.Op)
}

// InvalidArgError reports a parameter or body field value that does not
// match its declared type, or a raw body that is not a JSON string. Key is
// the caller's key, or "body" for the raw body.
type InvalidArgError struct {
	Op  string
	Key string
	Err error
}

func (e *InvalidArgError) Error() string {
	return fmt.Sprintf("invalid %s (for operation %s): %v", e.Key, e.Op, e.Err)
}

func (e *InvalidArgError) Unwrap() error { return e.Err }

// UnsupportedArgError reports an argument the operation cannot send, such as
// a raw body for an operation without a request body.
type UnsupportedArgError struct {
	Op  string
	Arg string // "body" or "files"
}

func (e *UnsupportedArgError) Error() string {
	return fmt.Sprintf("operation %s does not accept %s", e.Op, e.Arg)
}

// Build assembles the request for def from args. The returned request sends
// every set query parameter, including "", "0" and "false".
func Build(def Def, args Args, opts Options) (handlers.Request, error) {
	pathParams, queryParams, err := buildParams(def, args.Values, opts)
	if err != nil {
		return handlers.Request{}, err
	}
	body, err := buildBody(def, args, opts)
	if err != nil {
		return handlers.Request{}, err
	}
	if len(args.Files) > 0 && !def.Multipart {
		return handlers.Request{}, &UnsupportedArgError{Op: def.ID, Arg: "files"}
	}
	return handlers.Request{
		Method:        def.Method,
		URLTemplate:   def.Path,
		PathParams:    pathParams,
		QueryParams:   queryParams,
		ExplicitQuery: true,
		Body:          handlers.ApplyBodyEnvelope(body, def.BodyEnvelope),
		Multipart:     def.Multipart,
		Files:         args.Files,
		Paginated:     def.Paginated,
	}, nil
}

func buildParams(def Def, args map[string]Arg, opts Options) (map[string]string, map[string]string, error) {
	pathParams := map[string]string{}
	queryParams := map[string]string{}
	for _, p := range def.Params {
		arg := args[opts.paramKey(p.Name)]
		if !arg.Set {
			if p.In == "path" {
				pathParams[p.Name] = ""
			}
			continue
		}
		val, err := formatParam(arg.Value, p.Type)
		if err != nil {
			return nil, nil, &InvalidArgError{Op: def.ID, Key: opts.paramKey(p.Name), Err: err}
		}
		switch p.In {
		case "path":
			pathParams[p.Name] = val
		case "query":
			queryParams[p.Name] = val
		}
	}

	if opts.InferRepo != nil {
		opts.InferRepo(pathParams)
	}

	for _, p := range def.Params {
		if !p.Required {
			continue
		}
		missing := false
		switch p.In {
		case "path":
			missing = pathParams[p.Name] == ""
		case "query":
			_, ok := queryParams[p.Name]
			missing = !ok
		}
		if missing {
			return nil, nil, &MissingParamError{Op: def.ID, Key: opts.paramKey(p.Name)}
		}
	}
	return pathParams, queryParams, nil
}

func buildBody(def Def, args Args, opts Options) (string, error) {
	if args.RawBody.Set {
		if !def.HasBody {
			return "", &UnsupportedArgError{Op: def.ID, Arg: "body"}
		}
		raw, ok := args.RawBody.Value.(string)
		if !ok {
			return "", &InvalidArgError{Op: def.ID, Key: "body", Err: fmt.Errorf("expected a JSON string, got %T", args.RawBody.Value)}
		}
		return raw, nil
	}
	if !def.HasBody {
		return "", nil
	}

	bodyObj := map[string]any{}
	for _, bf := range def.BodyFields {
		key := opts.bodyFieldKey(bf.Path)
		arg := args.Values[key]
		if !arg.Set {
			continue
		}
		typed, err := coerceBodyField(arg.Value, bf.Type)
		if err != nil {
			return "", &InvalidArgError{Op: def.ID, Key: key, Err: err}
		}
		handlers.SetNested(bodyObj, bf.Path, typed)
	}
	if len(bodyObj) == 0 {
		return "", nil
	}
	b, err := json.Marshal(bodyObj)
	if err != nil {
		return "", &InvalidArgError{Op: def.ID, Key: "body", Err: err}
	}
	return string(b), nil
}

// formatParam renders v as a path or query string and checks it against the
// declared type.
func formatParam(v any, oaType string) (string, error) {
	var s string
	switch val := v.(type) {
	case string:
		s = val
	case json.Number:
		s = val.String()
	case bool:
		s = strconv.FormatBool(val)
	case float64:
		s = strconv.FormatFloat(val, 'f', -1, 64)
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		s = fmt.Sprintf("%d", val)
	default:
		return "", fmt.Errorf("unsupported value %#v", v)
	}

	switch oaType {
	case "integer":
		if _, err := strconv.ParseInt(s, 10, 64); err != nil {
			return "", fmt.Errorf("expected integer, got %q", s)
		}
	case "boolean":
		b, err := strconv.ParseBool(s)
		if err != nil {
			return "", fmt.Errorf("expected boolean, got %q", s)
		}
		s = strconv.FormatBool(b)
	}
	return s, nil
}

// coerceBodyField converts string-encoded values (e.g. "true", "3") to the
// field's declared JSON type, so clients that ignore the advertised schema
// still produce a correctly typed request body.
func coerceBodyField(v any, oaType string) (any, error) {
	s, isString := v.(string)
	if !isString {
		return v, nil
	}
	switch oaType {
	case "boolean":
		b, err := strconv.ParseBool(s)
		if err != nil {
			return nil, fmt.Errorf("expected boolean, got %q", s)
		}
		return b, nil
	case "integer":
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("expected integer, got %q", s)
		}
		return n, nil
	default:
		return v, nil
	}
}
