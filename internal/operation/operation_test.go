package operation_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
	"github.com/FabianSchurig/bitbucket-cli/internal/operation"
)

var (
	repoParams = []operation.Param{
		{Name: "workspace", In: "path", Type: "string", Required: true},
		{Name: "repo_slug", In: "path", Type: "string", Required: true},
	}

	listItems = operation.Def{
		ID:     "listItems",
		Method: "GET",
		Path:   "/repositories/{workspace}/{repo_slug}/items",
		Params: append(repoParams[:2:2],
			operation.Param{Name: "q", In: "query", Type: "string"},
			operation.Param{Name: "page", In: "query", Type: "integer"},
			operation.Param{Name: "include_archived", In: "query", Type: "boolean"},
		),
		Paginated: true,
	}

	getItem = operation.Def{
		ID:     "getItem",
		Method: "GET",
		Path:   "/repositories/{workspace}/{repo_slug}/items/{item_id}",
		Params: append(repoParams[:2:2],
			operation.Param{Name: "item_id", In: "path", Type: "integer", Required: true},
			operation.Param{Name: "format", In: "query", Type: "string", Required: true},
		),
	}

	createItem = operation.Def{
		ID:     "createItem",
		Method: "POST",
		Path:   "/repositories/{workspace}/{repo_slug}/items",
		Params: repoParams,
		BodyFields: []operation.BodyField{
			{Path: "title", Type: "string"},
			{Path: "content.raw", Type: "string"},
			{Path: "draft", Type: "boolean"},
			{Path: "priority", Type: "integer"},
		},
		HasBody: true,
	}

	updateEnvironment = operation.Def{
		ID:           "updateEnvironment",
		Method:       "POST",
		Path:         "/repositories/{workspace}/{repo_slug}/environments/{uuid}/changes",
		Params:       append(repoParams[:2:2], operation.Param{Name: "uuid", In: "path", Type: "string", Required: true}),
		BodyFields:   []operation.BodyField{{Path: "name", Type: "string"}},
		HasBody:      true,
		BodyEnvelope: "change",
	}

	commitFiles = operation.Def{
		ID:     "commitFiles",
		Method: "POST",
		Path:   "/repositories/{workspace}/{repo_slug}/src",
		Params: append(repoParams[:2:2],
			operation.Param{Name: "message", In: "query", Type: "string"},
			operation.Param{Name: "branch", In: "query", Type: "string"},
		),
		Multipart: true,
	}
)

func set(kv ...any) map[string]operation.Arg {
	m := map[string]operation.Arg{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i].(string)] = operation.Value(kv[i+1])
	}
	return m
}

func repo() map[string]operation.Arg { return set("workspace", "ws", "repo_slug", "repo") }

func with(base map[string]operation.Arg, kv ...any) map[string]operation.Arg {
	for k, v := range set(kv...) {
		base[k] = v
	}
	return base
}

var wsRepo = map[string]string{"workspace": "ws", "repo_slug": "repo"}

func paths(kv ...string) map[string]string {
	m := map[string]string{"workspace": "ws", "repo_slug": "repo"}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

func TestBuild(t *testing.T) {
	mcpKeys := operation.Options{BodyFieldKey: func(p string) string { return "body_" + strings.ReplaceAll(p, ".", "_") }}
	inferFromEnv := operation.Options{InferRepo: handlers.InferRepoContext}

	tests := []struct {
		name    string
		def     operation.Def
		args    operation.Args
		opts    operation.Options
		env     map[string]string
		want    handlers.Request
		wantErr any // pointer to the expected error type
		errHas  string
	}{
		{
			name: "path and query placement; unset query params are omitted",
			def:  listItems,
			args: operation.Args{Values: with(repo(), "q", "state=\"OPEN\"")},
			want: handlers.Request{
				Method: "GET", URLTemplate: listItems.Path, ExplicitQuery: true, Paginated: true,
				PathParams: wsRepo, QueryParams: map[string]string{"q": `state="OPEN"`},
			},
		},
		{
			name: "explicit false, 0 and empty query values are sent",
			def:  listItems,
			args: operation.Args{Values: with(repo(), "q", "", "page", json.Number("0"), "include_archived", false)},
			want: handlers.Request{
				Method: "GET", URLTemplate: listItems.Path, ExplicitQuery: true, Paginated: true,
				PathParams:  wsRepo,
				QueryParams: map[string]string{"q": "", "page": "0", "include_archived": "false"},
			},
		},
		{
			name: "values are rendered by the operation's declared type",
			def:  getItem,
			args: operation.Args{Values: with(repo(), "item_id", float64(12), "format", true)},
			want: handlers.Request{
				Method: "GET", URLTemplate: getItem.Path, ExplicitQuery: true,
				PathParams: paths("item_id", "12"), QueryParams: map[string]string{"format": "true"},
			},
		},
		{
			name: "integers above 2^53 stay exact",
			def:  getItem,
			args: operation.Args{Values: with(repo(), "item_id", json.Number("9007199254740993"), "format", "raw")},
			want: handlers.Request{
				Method: "GET", URLTemplate: getItem.Path, ExplicitQuery: true,
				PathParams: paths("item_id", "9007199254740993"), QueryParams: map[string]string{"format": "raw"},
			},
		},
		{
			name:    "non-integer for an integer parameter",
			def:     getItem,
			args:    operation.Args{Values: with(repo(), "item_id", "twelve", "format", "raw")},
			wantErr: new(*operation.InvalidArgError),
			errHas:  "invalid item_id (for operation getItem): expected integer",
		},
		{
			name:    "missing required path parameter",
			def:     getItem,
			args:    operation.Args{Values: with(repo(), "format", "raw")},
			wantErr: new(*operation.MissingParamError),
			errHas:  "missing required parameter: item_id (for operation getItem)",
		},
		{
			name:    "missing required query parameter",
			def:     getItem,
			args:    operation.Args{Values: with(repo(), "item_id", 1)},
			wantErr: new(*operation.MissingParamError),
			errHas:  "missing required parameter: format",
		},
		{
			name: "body fields are nested and typed; explicit false and 0 are sent",
			def:  createItem,
			args: operation.Args{Values: with(repo(), "title", "T", "content.raw", "hi", "draft", false, "priority", json.Number("0"))},
			want: handlers.Request{
				Method: "POST", URLTemplate: createItem.Path, ExplicitQuery: true,
				PathParams: wsRepo, QueryParams: map[string]string{},
				Body: `{"content":{"raw":"hi"},"draft":false,"priority":0,"title":"T"}`,
			},
		},
		{
			name: "string-encoded booleans and integers are coerced",
			def:  createItem,
			args: operation.Args{Values: with(repo(), "draft", "true", "priority", "3")},
			want: handlers.Request{
				Method: "POST", URLTemplate: createItem.Path, ExplicitQuery: true,
				PathParams: wsRepo, QueryParams: map[string]string{},
				Body: `{"draft":true,"priority":3}`,
			},
		},
		{
			name:    "invalid typed body field",
			def:     createItem,
			args:    operation.Args{Values: with(repo(), "draft", "maybe")},
			wantErr: new(*operation.InvalidArgError),
			errHas:  "invalid draft (for operation createItem): expected boolean",
		},
		{
			name: "no body fields set sends no body",
			def:  createItem,
			args: operation.Args{Values: repo()},
			want: handlers.Request{
				Method: "POST", URLTemplate: createItem.Path, ExplicitQuery: true,
				PathParams: wsRepo, QueryParams: map[string]string{},
			},
		},
		{
			name: "raw body wins over body fields",
			def:  createItem,
			args: operation.Args{Values: with(repo(), "title", "ignored"), RawBody: operation.Value(`{"custom":"field"}`)},
			want: handlers.Request{
				Method: "POST", URLTemplate: createItem.Path, ExplicitQuery: true,
				PathParams: wsRepo, QueryParams: map[string]string{},
				Body: `{"custom":"field"}`,
			},
		},
		{
			name:    "raw body for an operation without a body",
			def:     listItems,
			args:    operation.Args{Values: repo(), RawBody: operation.Value(`{"custom":"field"}`)},
			wantErr: new(*operation.UnsupportedArgError),
			errHas:  "operation listItems does not accept body",
		},
		{
			name:    "raw body that is not a string",
			def:     createItem,
			args:    operation.Args{Values: repo(), RawBody: operation.Value(map[string]any{"title": "T"})},
			wantErr: new(*operation.InvalidArgError),
			errHas:  "invalid body",
		},
		{
			name: "body fields are wrapped in the envelope",
			def:  updateEnvironment,
			args: operation.Args{Values: with(repo(), "uuid", "{u}", "name", "prod")},
			want: handlers.Request{
				Method: "POST", URLTemplate: updateEnvironment.Path, ExplicitQuery: true,
				PathParams: paths("uuid", "{u}"), QueryParams: map[string]string{},
				Body: `{"change":{"name":"prod"}}`,
			},
		},
		{
			name: "an already enveloped raw body is sent unchanged",
			def:  updateEnvironment,
			args: operation.Args{Values: with(repo(), "uuid", "{u}"), RawBody: operation.Value(`{"change":{"name":"prod"}}`)},
			want: handlers.Request{
				Method: "POST", URLTemplate: updateEnvironment.Path, ExplicitQuery: true,
				PathParams: paths("uuid", "{u}"), QueryParams: map[string]string{},
				Body: `{"change":{"name":"prod"}}`,
			},
		},
		{
			name: "aliases: body fields are read under the caller's keys",
			def:  createItem,
			args: operation.Args{Values: with(repo(), "body_content_raw", "hi", "title", "not a body key")},
			opts: mcpKeys,
			want: handlers.Request{
				Method: "POST", URLTemplate: createItem.Path, ExplicitQuery: true,
				PathParams: wsRepo, QueryParams: map[string]string{},
				Body: `{"content":{"raw":"hi"}}`,
			},
		},
		{
			name: "aliases: parameters are read under the caller's keys",
			def:  getItem,
			args: operation.Args{Values: set("workspace", "ws", "repo_slug", "repo", "param_item_id", 5, "param_format", "raw")},
			opts: operation.Options{ParamKey: func(n string) string {
				if n == "workspace" || n == "repo_slug" {
					return n
				}
				return "param_" + n
			}},
			want: handlers.Request{
				Method: "GET", URLTemplate: getItem.Path, ExplicitQuery: true,
				PathParams: paths("item_id", "5"), QueryParams: map[string]string{"format": "raw"},
			},
		},
		{
			name:    "aliases: errors name the caller's key",
			def:     createItem,
			args:    operation.Args{Values: with(repo(), "body_draft", "maybe")},
			opts:    mcpKeys,
			wantErr: new(*operation.InvalidArgError),
			errHas:  "invalid body_draft",
		},
		{
			name: "git inference fills workspace and repo_slug",
			def:  listItems,
			env:  map[string]string{"BITBUCKET_WORKSPACE": "envws", "BITBUCKET_REPO_SLUG": "envrepo"},
			opts: inferFromEnv,
			want: handlers.Request{
				Method: "GET", URLTemplate: listItems.Path, ExplicitQuery: true, Paginated: true,
				PathParams:  map[string]string{"workspace": "envws", "repo_slug": "envrepo"},
				QueryParams: map[string]string{},
			},
		},
		{
			name: "explicit path parameters win over inference",
			def:  listItems,
			args: operation.Args{Values: set("workspace", "ws")},
			env:  map[string]string{"BITBUCKET_WORKSPACE": "envws", "BITBUCKET_REPO_SLUG": "envrepo"},
			opts: inferFromEnv,
			want: handlers.Request{
				Method: "GET", URLTemplate: listItems.Path, ExplicitQuery: true, Paginated: true,
				PathParams:  map[string]string{"workspace": "ws", "repo_slug": "envrepo"},
				QueryParams: map[string]string{},
			},
		},
		{
			name:    "without inference, required path parameters must be set",
			def:     listItems,
			env:     map[string]string{"BITBUCKET_WORKSPACE": "envws", "BITBUCKET_REPO_SLUG": "envrepo"},
			wantErr: new(*operation.MissingParamError),
			errHas:  "missing required parameter: workspace",
		},
		{
			name: "multipart: query parameters and inline files",
			def:  commitFiles,
			args: operation.Args{
				Values: with(repo(), "message", "Add docs", "branch", "main"),
				Files:  []handlers.UploadFile{{RepoPath: "docs/a.md", Content: []byte("# A\n")}},
			},
			want: handlers.Request{
				Method: "POST", URLTemplate: commitFiles.Path, ExplicitQuery: true, Multipart: true,
				PathParams:  wsRepo,
				QueryParams: map[string]string{"message": "Add docs", "branch": "main"},
				Files:       []handlers.UploadFile{{RepoPath: "docs/a.md", Content: []byte("# A\n")}},
			},
		},
		{
			name:    "files for an operation that is not multipart",
			def:     createItem,
			args:    operation.Args{Values: repo(), Files: []handlers.UploadFile{{RepoPath: "a.md"}}},
			wantErr: new(*operation.UnsupportedArgError),
			errHas:  "operation createItem does not accept files",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("BITBUCKET_WORKSPACE", tt.env["BITBUCKET_WORKSPACE"])
			t.Setenv("BITBUCKET_REPO_SLUG", tt.env["BITBUCKET_REPO_SLUG"])

			got, err := operation.Build(tt.def, tt.args, tt.opts)
			if tt.wantErr != nil {
				if err == nil || !errors.As(err, tt.wantErr) {
					t.Fatalf("error = %v, want %T", err, tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.errHas) {
					t.Fatalf("error = %q, want it to contain %q", err, tt.errHas)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("request mismatch\n got: %#v\nwant: %#v", got, tt.want)
			}
		})
	}
}
