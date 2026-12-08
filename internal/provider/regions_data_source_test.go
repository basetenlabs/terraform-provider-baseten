package provider

import (
	"strings"
	"testing"

	"github.com/basetenlabs/baseten-go/client/managementapi"
	fwdatasource "github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var testRegions = managementapi.Regions{Regions: []managementapi.Region{
	{Slug: "us-east", DisplayName: "US East"},
	{Slug: "eu-west", DisplayName: "EU West"},
}}

func TestRegionsDataSourceSchema(t *testing.T) {
	resp := &fwdatasource.SchemaResponse{}
	newRegionsDataSource().Schema(t.Context(), fwdatasource.SchemaRequest{}, resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("schema returned diagnostics: %v", resp.Diagnostics)
	}
	if diags := resp.Schema.ValidateImplementation(t.Context()); diags.HasError() {
		t.Fatalf("schema is invalid: %v", diags)
	}
}

func TestRegionsDataSourceValidateConfig(t *testing.T) {
	tests := []struct {
		name      string
		config    regionsDataSourceModel
		wantError bool
	}{
		{name: "Organization", config: regionsDataSourceModel{}},
		{name: "TeamID", config: regionsDataSourceModel{TeamID: types.StringValue("team-ml")}},
		{name: "TeamName", config: regionsDataSourceModel{TeamName: types.StringValue("ml")}},
		{
			name: "BothTeamAttributes",
			config: regionsDataSourceModel{
				TeamID:   types.StringValue("team-ml"),
				TeamName: types.StringValue("ml"),
			},
			wantError: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			d, _, dataSourceSchema := testRegionsDataSource(t, nil)

			resp := &fwdatasource.ValidateConfigResponse{}
			d.ValidateConfig(t.Context(), fwdatasource.ValidateConfigRequest{
				Config: testRegionsDataSourceConfig(t, dataSourceSchema, test.config),
			}, resp)

			if resp.Diagnostics.HasError() != test.wantError {
				t.Errorf("got error %t, want %t: %v", resp.Diagnostics.HasError(), test.wantError, resp.Diagnostics)
			}
		})
	}
}

func TestRegionsDataSourceReadOrganization(t *testing.T) {
	d, fake, dataSourceSchema := testRegionsDataSource(t, map[string]any{
		"GET /v1/regions": testRegions,
	})

	got := testRegionsDataSourceRead(t, d, dataSourceSchema, regionsDataSourceModel{})

	if requests := fake.requestsTo("GET", "/v1/regions"); len(requests) != 1 {
		t.Fatalf("got %d region lists, want 1: %v", len(requests), fake.requests)
	}
	if len(fake.requests) != 1 {
		t.Errorf("got requests %v, want only the organization's region list", fake.requests)
	}
	assertRegions(t, got.Regions, testRegions.Regions)
	// No team was configured, so there is no ID to report.
	if !got.TeamID.IsNull() {
		t.Errorf("got team_id %v, want null for the organization", got.TeamID)
	}
}

func TestRegionsDataSourceReadByTeamID(t *testing.T) {
	d, fake, dataSourceSchema := testRegionsDataSource(t, map[string]any{
		"GET /v1/teams/team-ml/regions": testRegions,
	})

	got := testRegionsDataSourceRead(t, d, dataSourceSchema, regionsDataSourceModel{
		TeamID: types.StringValue("team-ml"),
	})

	if requests := fake.requestsTo("GET", "/v1/teams/team-ml/regions"); len(requests) != 1 {
		t.Fatalf("got %d team region lists, want 1: %v", len(requests), fake.requests)
	}
	// A team ID needs no lookup.
	if requests := fake.requestsTo("GET", "/v1/teams"); len(requests) != 0 {
		t.Errorf("got %d team lookups, want none", len(requests))
	}
	assertRegions(t, got.Regions, testRegions.Regions)
	if got.TeamID.ValueString() != "team-ml" {
		t.Errorf("got team_id %v, want team-ml", got.TeamID)
	}
}

func TestRegionsDataSourceReadByTeamName(t *testing.T) {
	d, fake, dataSourceSchema := testRegionsDataSource(t, map[string]any{
		"GET /v1/teams":                 managementapi.Teams{Teams: []managementapi.Team{{Id: "team-ml", Name: "ml"}}},
		"GET /v1/teams/team-ml/regions": managementapi.Regions{Regions: testRegions.Regions[:1]},
	})

	got := testRegionsDataSourceRead(t, d, dataSourceSchema, regionsDataSourceModel{
		TeamName: types.StringValue("ml"),
	})

	if requests := fake.requestsTo("GET", "/v1/teams/team-ml/regions"); len(requests) != 1 {
		t.Fatalf("got %d team region lists, want 1: %v", len(requests), fake.requests)
	}
	if requests := fake.requestsTo("GET", "/v1/regions"); len(requests) != 0 {
		t.Errorf("got %d organization-wide lists, want none", len(requests))
	}
	assertRegions(t, got.Regions, testRegions.Regions[:1])
	if got.TeamID.ValueString() != "team-ml" {
		t.Errorf("got team_id %v, want the resolved team-ml", got.TeamID)
	}
	if got.TeamName.ValueString() != "ml" {
		t.Errorf("got team_name %v, want ml", got.TeamName)
	}
}

// An organization with no regions reads as an empty list rather than null, so
// a configuration can count it without a null check.
func TestRegionsDataSourceReadEmpty(t *testing.T) {
	d, _, dataSourceSchema := testRegionsDataSource(t, map[string]any{
		"GET /v1/regions": managementapi.Regions{},
	})

	got := testRegionsDataSourceRead(t, d, dataSourceSchema, regionsDataSourceModel{})

	if got.Regions == nil || len(got.Regions) != 0 {
		t.Errorf("got regions %v, want an empty list", got.Regions)
	}
}

func TestRegionsDataSourceReadUnknownTeamFails(t *testing.T) {
	d, fake, dataSourceSchema := testRegionsDataSource(t, map[string]any{
		"GET /v1/teams": managementapi.Teams{},
	})

	resp := &fwdatasource.ReadResponse{State: tfsdk.State{Schema: dataSourceSchema}}
	d.Read(t.Context(), fwdatasource.ReadRequest{
		Config: testRegionsDataSourceConfig(t, dataSourceSchema, regionsDataSourceModel{
			TeamName: types.StringValue("gone"),
		}),
	}, resp)

	if !resp.Diagnostics.HasError() {
		t.Fatalf("got no error, want one for a team that does not exist")
	}
	if detail := resp.Diagnostics.Errors()[0].Detail(); !strings.Contains(detail, `"gone"`) {
		t.Errorf("got detail %q, want it to name the team", detail)
	}
	if len(fake.requestsTo("GET", "/v1/regions")) != 0 {
		t.Errorf("listed regions despite the team lookup failing")
	}
}

func assertRegions(t *testing.T, got []regionModel, want []managementapi.Region) {
	t.Helper()

	if len(got) != len(want) {
		t.Fatalf("got %d regions, want %d: %v", len(got), len(want), got)
	}
	// Order is the API's, so it is compared position by position.
	for i := range want {
		if got[i].Slug.ValueString() != want[i].Slug {
			t.Errorf("got regions[%d].slug %q, want %q", i, got[i].Slug.ValueString(), want[i].Slug)
		}
		if got[i].DisplayName.ValueString() != want[i].DisplayName {
			t.Errorf("got regions[%d].display_name %q, want %q", i, got[i].DisplayName.ValueString(), want[i].DisplayName)
		}
	}
}

func testRegionsDataSource(t *testing.T, responses map[string]any) (*regionsDataSource, *fakeAPI, schema.Schema) {
	t.Helper()

	d := newRegionsDataSource()
	schemaResp := &fwdatasource.SchemaResponse{}
	d.Schema(t.Context(), fwdatasource.SchemaRequest{}, schemaResp)
	if schemaResp.Diagnostics.HasError() {
		t.Fatalf("schema returned diagnostics: %v", schemaResp.Diagnostics)
	}

	fake, managementClient := newFakeAPI(t, responses)
	dataSource := d.(*regionsDataSource)
	dataSource.client = managementClient
	return dataSource, fake, schemaResp.Schema
}

// testRegionsDataSourceConfig renders the configuration Terraform supplies, with
// every attribute the test leaves alone null.
func testRegionsDataSourceConfig(t *testing.T, dataSourceSchema schema.Schema, config regionsDataSourceModel) tfsdk.Config {
	t.Helper()

	// tfsdk.Config has no Set, so the raw value is built through a state.
	state := tfsdk.State{Schema: dataSourceSchema}
	if diags := state.Set(t.Context(), &config); diags.HasError() {
		t.Fatalf("building data source config: %v", diags)
	}
	return tfsdk.Config{Schema: dataSourceSchema, Raw: state.Raw}
}

func testRegionsDataSourceRead(t *testing.T, d *regionsDataSource, dataSourceSchema schema.Schema, config regionsDataSourceModel) regionsDataSourceModel {
	t.Helper()

	resp := &fwdatasource.ReadResponse{State: tfsdk.State{Schema: dataSourceSchema}}
	d.Read(t.Context(), fwdatasource.ReadRequest{
		Config: testRegionsDataSourceConfig(t, dataSourceSchema, config),
	}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("read returned diagnostics: %v", resp.Diagnostics)
	}

	var got regionsDataSourceModel
	if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
		t.Fatalf("reading resulting state: %v", diags)
	}
	return got
}
