package tfprovider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-resty/resty/v2"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	datasourceschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	providerschema "github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/FabianSchurig/bitbucket-cli/internal/client"
)

func providerObjectType(attrs map[string]providerschema.Attribute) tftypes.Object {
	attrTypes := make(map[string]tftypes.Type, len(attrs))
	for name := range attrs {
		attrTypes[name] = tftypes.String
	}
	return tftypes.Object{AttributeTypes: attrTypes}
}

func datasourceObjectType(attrs map[string]datasourceschema.Attribute) tftypes.Object {
	attrTypes := make(map[string]tftypes.Type, len(attrs))
	for name, attr := range attrs {
		attrTypes[name] = datasourceAttrType(attr)
	}
	return tftypes.Object{AttributeTypes: attrTypes}
}

func datasourceAttrType(attr datasourceschema.Attribute) tftypes.Type {
	switch a := attr.(type) {
	case datasourceschema.StringAttribute:
		return tftypes.String
	case datasourceschema.ListAttribute:
		return tftypes.List{ElementType: tftypes.String}
	case datasourceschema.SingleNestedAttribute:
		return datasourceObjectType(a.Attributes)
	case datasourceschema.ListNestedAttribute:
		return tftypes.List{ElementType: datasourceObjectType(a.NestedObject.Attributes)}
	default:
		panic(fmt.Sprintf("unsupported datasource attribute type %T", attr))
	}
}

func objectValue(objectType tftypes.Object, values map[string]string) tftypes.Value {
	raw := make(map[string]tftypes.Value, len(objectType.AttributeTypes))
	for name, typ := range objectType.AttributeTypes {
		val, ok := values[name]
		if !ok {
			raw[name] = tftypes.NewValue(typ, nil)
			continue
		}
		raw[name] = tftypes.NewValue(typ, val)
	}
	return tftypes.NewValue(objectType, raw)
}

func TestProviderRuntime(t *testing.T) {
	p := &BitbucketProvider{version: "v1.2.3"}

	var metaResp provider.MetadataResponse
	p.Metadata(context.Background(), provider.MetadataRequest{}, &metaResp)
	if metaResp.TypeName != "bitbucket" || metaResp.Version != "v1.2.3" {
		t.Fatalf("unexpected metadata: %#v", metaResp)
	}

	var schemaResp provider.SchemaResponse
	p.Schema(context.Background(), provider.SchemaRequest{}, &schemaResp)
	if len(schemaResp.Schema.Attributes) != 5 {
		t.Fatalf("expected 5 provider attributes, got %d", len(schemaResp.Schema.Attributes))
	}

	t.Setenv("BITBUCKET_USERNAME", "env-user")
	t.Setenv("BITBUCKET_TOKEN", "env-token")
	t.Setenv("BITBUCKET_BASE_URL", "https://env.example")
	t.Setenv("BITBUCKET_CSRF_TOKEN", "env-csrf")
	t.Setenv("BITBUCKET_CLOUD_SESSION_TOKEN", "env-session")

	configType := providerObjectType(schemaResp.Schema.Attributes)
	req := provider.ConfigureRequest{
		Config: tfsdk.Config{
			Raw: objectValue(configType, map[string]string{
				"username":            "cfg-user",
				"token":               "cfg-token",
				"base_url":            "https://cfg.example",
				"csrf_token":          "cfg-csrf",
				"cloud_session_token": "cfg-session",
			}),
			Schema: schemaResp.Schema,
		},
	}
	var cfgResp provider.ConfigureResponse
	p.Configure(context.Background(), req, &cfgResp)
	if cfgResp.Diagnostics.HasError() {
		t.Fatalf("unexpected provider configure diagnostics: %#v", cfgResp.Diagnostics)
	}
	if _, ok := cfgResp.ResourceData.(*client.BBClient); !ok {
		t.Fatalf("expected ResourceData client, got %T", cfgResp.ResourceData)
	}
	if _, ok := cfgResp.DataSourceData.(*client.BBClient); !ok {
		t.Fatalf("expected DataSourceData client, got %T", cfgResp.DataSourceData)
	}

	t.Setenv("BITBUCKET_USERNAME", "")
	t.Setenv("BITBUCKET_TOKEN", "")
	t.Setenv("BITBUCKET_BASE_URL", "")
	t.Setenv("BITBUCKET_CSRF_TOKEN", "")
	t.Setenv("BITBUCKET_CLOUD_SESSION_TOKEN", "")
	var errResp provider.ConfigureResponse
	p.Configure(context.Background(), provider.ConfigureRequest{
		Config: tfsdk.Config{
			Raw:    objectValue(configType, nil),
			Schema: schemaResp.Schema,
		},
	}, &errResp)
	if !errResp.Diagnostics.HasError() {
		t.Fatal("expected provider configure error when token is missing")
	}

	if len(p.Resources(context.Background())) == 0 {
		t.Fatal("expected registered resources")
	}
	if len(p.DataSources(context.Background())) == 0 {
		t.Fatal("expected registered data sources")
	}
	if len(RegisteredGroups()) == 0 {
		t.Fatal("expected registered groups")
	}
}

func TestDataSourceHelpers(t *testing.T) {
	group := testResourceGroup()
	d := &GenericDataSource{group: group}

	var metaResp datasource.MetadataResponse
	d.Metadata(context.Background(), datasource.MetadataRequest{ProviderTypeName: "bitbucket"}, &metaResp)
	if metaResp.TypeName != "bitbucket_sample_group" {
		t.Fatalf("unexpected data source type name %q", metaResp.TypeName)
	}

	var schemaResp datasource.SchemaResponse
	d.Schema(context.Background(), datasource.SchemaRequest{}, &schemaResp)
	attrs := schemaResp.Schema.Attributes
	if !attrs["workspace"].(datasourceschema.StringAttribute).Required {
		t.Fatal("workspace should be required in datasource schema")
	}
	if !attrs["param_id"].(datasourceschema.StringAttribute).Optional {
		t.Fatal("param_id should be optional in datasource schema")
	}
	if !attrs["tags"].(datasourceschema.ListAttribute).Computed {
		t.Fatal("tags should be computed list attribute")
	}
	if !attrs["reviewers"].(datasourceschema.ListNestedAttribute).Computed {
		t.Fatal("reviewers should be computed nested list attribute")
	}

	d.Configure(context.Background(), datasource.ConfigureRequest{}, &datasource.ConfigureResponse{})
	var wrongResp datasource.ConfigureResponse
	d.Configure(context.Background(), datasource.ConfigureRequest{ProviderData: "wrong"}, &wrongResp)
	if !wrongResp.Diagnostics.HasError() {
		t.Fatal("expected wrong datasource configure type error")
	}

	if d.readOp().OperationID != group.Ops.Read.OperationID {
		t.Fatal("expected readOp to prefer read")
	}
	onlyList := &GenericDataSource{group: ResourceGroup{Ops: CRUDOps{List: group.Ops.List}}}
	if onlyList.readOp().OperationID != group.Ops.List.OperationID {
		t.Fatal("expected readOp fallback to list")
	}

	nested := buildDSNestedItemAttrs([]BodyFieldDef{{Path: "content.raw", Desc: "raw"}})
	if _, ok := nested["content_raw"].(datasourceschema.StringAttribute); !ok {
		t.Fatalf("expected nested datasource string attribute, got %T", nested["content_raw"])
	}

	if got := buildListID("listItems", map[string]string{"repo": "r", "workspace": "w"}); got != "listItems/r/w" {
		t.Fatalf("unexpected list ID %q", got)
	}
}

func TestDataSourceHelperBranches(t *testing.T) {
	group := testResourceGroup()
	d := &GenericDataSource{group: group}

	var schemaResp datasource.SchemaResponse
	d.Schema(context.Background(), datasource.SchemaRequest{}, &schemaResp)
	if len(dataSourceBaseAttrs()) != 2 {
		t.Fatal("expected base datasource attrs")
	}
	if required := listRequiredPathParams(nil); len(required) != 0 {
		t.Fatalf("expected nil list op to produce no required params, got %#v", required)
	}
	if !isDataSourceParamRequired(ParamDef{Name: "workspace", In: "path", Required: true}, map[string]bool{}) {
		t.Fatal("expected required path param when no list path params are defined")
	}
	if isDataSourceParamRequired(ParamDef{Name: "state", In: "query", Required: true}, map[string]bool{}) {
		t.Fatal("expected query param to stay optional")
	}

	attrs := map[string]datasourceschema.Attribute{}
	addDataSourceListParams(attrs, nil, map[string]bool{})
	if len(attrs) != 0 {
		t.Fatalf("expected nil list op to add no attrs, got %#v", attrs)
	}
	if _, ok := dataSourceResponseAttr(BodyFieldDef{Path: "reviewers", IsArray: true, ItemFields: []BodyFieldDef{{Path: "name"}}}).(datasourceschema.ListNestedAttribute); !ok {
		t.Fatal("expected nested response attribute")
	}

	readOnly := &GenericDataSource{group: ResourceGroup{Ops: CRUDOps{Read: group.Ops.Read}}}
	req := datasource.ReadRequest{
		Config: tfsdk.Config{
			Raw:    objectValue(datasourceObjectType(schemaResp.Schema.Attributes), map[string]string{"workspace": "ws", "param_id": "5"}),
			Schema: schemaResp.Schema,
		},
	}
	if op := readOnly.selectReadOp(context.Background(), req); op == nil || op.OperationID != group.Ops.Read.OperationID {
		t.Fatalf("expected selectReadOp to keep read op, got %#v", op)
	}
}

func TestDataSourceResultAndValueHelpers(t *testing.T) {
	group := testResourceGroup()
	resp := datasource.ReadResponse{State: tfsdk.State{}}
	ctx := context.Background()

	setDataSourceResult(ctx, &resp, group.Ops.Read, map[string]string{"workspace": "ws"}, nil)
	if resp.Diagnostics.HasError() {
		t.Fatalf("expected nil result to be ignored, got %#v", resp.Diagnostics)
	}

	resp = datasource.ReadResponse{State: tfsdk.State{}}
	setDataSourceResult(ctx, &resp, group.Ops.Read, map[string]string{"workspace": "ws"}, map[string]any{"bad": make(chan int)})
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected marshal failure diagnostics")
	}

	if got := stringifyResponseValue(map[string]any{"mode": "full"}); got != `{"mode":"full"}` {
		t.Fatalf("unexpected stringified response value %q", got)
	}
	if val := dataSourceResponseValue("bad", BodyFieldDef{Path: "tags", IsArray: true}); val != nil {
		t.Fatalf("expected invalid list response value to be nil, got %#v", val)
	}
	if val := dataSourceResponseValue("bad", BodyFieldDef{Path: "reviewers", IsArray: true, ItemFields: []BodyFieldDef{{Path: "name"}}}); val != nil {
		t.Fatalf("expected invalid nested list response value to be nil, got %#v", val)
	}
}

func TestDataSourceSchemaAndParamHelperBranches(t *testing.T) {
	d := &GenericDataSource{group: ResourceGroup{Description: "empty"}}
	var schemaResp datasource.SchemaResponse
	d.Schema(context.Background(), datasource.SchemaRequest{}, &schemaResp)
	if schemaResp.Schema.Description != "empty" {
		t.Fatalf("expected empty datasource schema description, got %q", schemaResp.Schema.Description)
	}

	attrs := map[string]datasourceschema.Attribute{}
	addDataSourceParams(attrs, []ParamDef{{Name: "workspace", In: "path", Required: true}}, map[string]bool{"other": true}, map[string]bool{})
	if !attrs["workspace"].(datasourceschema.StringAttribute).Optional {
		t.Fatalf("expected unmatched read-only path param to become optional, got %#v", attrs["workspace"])
	}

	responseAttrs := map[string]datasourceschema.Attribute{}
	addDataSourceResponseFields(responseAttrs, []BodyFieldDef{{Path: "id"}, {Path: "title"}})
	if _, ok := responseAttrs["id"]; ok || responseAttrs["title"] == nil {
		t.Fatalf("expected reserved id skipped and title added, got %#v", responseAttrs)
	}
}

func TestDataSourceResponseFieldHelpers(t *testing.T) {
	resp := datasource.ReadResponse{State: tfsdk.State{}}
	ctx := context.Background()
	targetMap := map[string]any{"id": 1}
	setDataSourceResponseField(ctx, &resp, BodyFieldDef{Path: "id"}, targetMap)
	if resp.Diagnostics.HasError() {
		t.Fatalf("expected reserved response field to be ignored, got %#v", resp.Diagnostics)
	}
}

func TestDataSourceRead(t *testing.T) {
	group := testResourceGroup()
	d := &GenericDataSource{group: group}
	var schemaResp datasource.SchemaResponse
	d.Schema(context.Background(), datasource.SchemaRequest{}, &schemaResp)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/items/ws/5":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    5,
				"title": "one",
				"tags":  []any{"a", "b"},
				"reviewers": []any{
					map[string]any{"name": "alice"},
				},
			})
		case "/items/ws":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"values": []any{
					map[string]any{"id": 1},
					map[string]any{"id": 2},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	d.client = &client.BBClient{Client: resty.New().SetBaseURL(srv.URL).SetBasicAuth("u", "p")}

	dsType := datasourceObjectType(schemaResp.Schema.Attributes)
	makeConfig := func(values map[string]string) tfsdk.Config {
		return tfsdk.Config{
			Raw:    objectValue(dsType, values),
			Schema: schemaResp.Schema,
		}
	}
	makeState := func() tfsdk.State {
		return tfsdk.State{
			Raw:    tftypes.NewValue(dsType, nil),
			Schema: schemaResp.Schema,
		}
	}

	readReq := datasource.ReadRequest{Config: makeConfig(map[string]string{
		"workspace": "ws",
		"param_id":  "5",
	})}
	readResp := datasource.ReadResponse{State: makeState()}
	d.Read(context.Background(), readReq, &readResp)
	if readResp.Diagnostics.HasError() {
		t.Fatalf("unexpected datasource read diagnostics: %#v", readResp.Diagnostics)
	}

	var id types.String
	readResp.State.GetAttribute(context.Background(), attrPath("id"), &id)
	if id.ValueString() != "5" {
		t.Fatalf("expected datasource read id 5, got %q", id.ValueString())
	}

	var title types.String
	readResp.State.GetAttribute(context.Background(), attrPath("title"), &title)
	if title.ValueString() != "one" {
		t.Fatalf("expected datasource read title, got %q", title.ValueString())
	}

	var reviewers types.List
	readResp.State.GetAttribute(context.Background(), attrPath("reviewers"), &reviewers)
	if len(reviewers.Elements()) != 1 {
		t.Fatalf("expected nested reviewer list, got %#v", reviewers)
	}

	listReq := datasource.ReadRequest{Config: makeConfig(map[string]string{
		"workspace": "ws",
	})}
	listResp := datasource.ReadResponse{State: makeState()}
	d.Read(context.Background(), listReq, &listResp)
	if listResp.Diagnostics.HasError() {
		t.Fatalf("unexpected datasource list diagnostics: %#v", listResp.Diagnostics)
	}
	listResp.State.GetAttribute(context.Background(), attrPath("id"), &id)
	if id.ValueString() != "listSamples/ws" {
		t.Fatalf("expected list fallback id, got %q", id.ValueString())
	}
}

func TestDataSourceReadErrors(t *testing.T) {
	d := &GenericDataSource{group: ResourceGroup{TypeName: "empty"}}
	resp := datasource.ReadResponse{}
	d.Read(context.Background(), datasource.ReadRequest{}, &resp)
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected read not supported error")
	}
}

func TestProviderConfigUsesEnvironmentFallback(t *testing.T) {
	p := &BitbucketProvider{version: "test"}
	var schemaResp provider.SchemaResponse
	p.Schema(context.Background(), provider.SchemaRequest{}, &schemaResp)

	t.Setenv("BITBUCKET_USERNAME", "env-user")
	t.Setenv("BITBUCKET_TOKEN", "env-token")
	t.Setenv("BITBUCKET_BASE_URL", "https://env.example")

	configType := providerObjectType(schemaResp.Schema.Attributes)
	req := provider.ConfigureRequest{
		Config: tfsdk.Config{
			Raw:    objectValue(configType, nil),
			Schema: schemaResp.Schema,
		},
	}
	var resp provider.ConfigureResponse
	p.Configure(context.Background(), req, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("expected env-based provider configure to succeed: %#v", resp.Diagnostics)
	}
}

// Terraform state must hold complete lists: data sources follow every page
// and never send a pagelen budget.
func TestDataSourceListRetrievesEveryPage(t *testing.T) {
	group := testResourceGroup()
	d := &GenericDataSource{group: group}
	var schemaResp datasource.SchemaResponse
	d.Schema(context.Background(), datasource.SchemaRequest{}, &schemaResp)

	const pages = 4
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.RawQuery)
		page := len(requests)
		body := map[string]any{"values": []any{map[string]any{"id": page}}, "size": pages}
		if page < pages {
			body["next"] = fmt.Sprintf("http://%s/items/ws?page=%d", r.Host, page+1)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer srv.Close()
	d.client = &client.BBClient{Client: resty.New().SetBaseURL(srv.URL)}

	dsType := datasourceObjectType(schemaResp.Schema.Attributes)
	resp := datasource.ReadResponse{State: tfsdk.State{Raw: tftypes.NewValue(dsType, nil), Schema: schemaResp.Schema}}
	d.Read(context.Background(), datasource.ReadRequest{Config: tfsdk.Config{
		Raw:    objectValue(dsType, map[string]string{"workspace": "ws"}),
		Schema: schemaResp.Schema,
	}}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %#v", resp.Diagnostics)
	}

	var apiResponse types.String
	resp.State.GetAttribute(context.Background(), attrPath("api_response"), &apiResponse)
	var items []any
	if err := json.Unmarshal([]byte(apiResponse.ValueString()), &items); err != nil || len(items) != pages {
		t.Fatalf("api_response = %s (%v), want all %d items", apiResponse.ValueString(), err, pages)
	}
	if len(requests) != pages || requests[0] != "" {
		t.Errorf("requests = %q, want %d pages and no pagelen on the first", requests, pages)
	}
}
