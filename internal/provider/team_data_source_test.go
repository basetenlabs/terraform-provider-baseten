package provider

import (
	"testing"

	"github.com/basetenlabs/baseten-go/client/managementapi"
	fwdatasource "github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestTeamDataSourceSchema(t *testing.T) {
	resp := &fwdatasource.SchemaResponse{}
	newTeamDataSource().Schema(t.Context(), fwdatasource.SchemaRequest{}, resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("schema returned diagnostics: %v", resp.Diagnostics)
	}
	if diags := resp.Schema.ValidateImplementation(t.Context()); diags.HasError() {
		t.Fatalf("schema is invalid: %v", diags)
	}
}

func TestTeamDataSourceRead(t *testing.T) {
	icon := "🧪"
	tests := []struct {
		name      string
		teams     []managementapi.Team
		wantError bool
	}{
		{
			name:  "Found",
			teams: []managementapi.Team{{Id: "team-1", Name: "ml", Icon: &icon, CreatedAt: teamTestCreatedAt}},
		},
		{name: "NotFound", wantError: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			d := newTeamDataSource().(*teamDataSource)
			fake, managementClient := newFakeAPI(t, map[string]any{
				"GET /v1/teams": managementapi.Teams{Teams: test.teams},
			})
			d.client = managementClient

			schemaResp := &fwdatasource.SchemaResponse{}
			d.Schema(t.Context(), fwdatasource.SchemaRequest{}, schemaResp)
			objectType, ok := schemaResp.Schema.Type().TerraformType(t.Context()).(tftypes.Object)
			if !ok {
				t.Fatalf("got schema type %T, want tftypes.Object", schemaResp.Schema.Type().TerraformType(t.Context()))
			}
			configRaw := tftypes.NewValue(objectType, map[string]tftypes.Value{
				"name":       tftypes.NewValue(tftypes.String, "ml"),
				"id":         tftypes.NewValue(tftypes.String, nil),
				"icon":       tftypes.NewValue(tftypes.String, nil),
				"default":    tftypes.NewValue(tftypes.Bool, nil),
				"created_at": tftypes.NewValue(tftypes.String, nil),
			})

			resp := &fwdatasource.ReadResponse{State: tfsdk.State{Schema: schemaResp.Schema, Raw: configRaw}}
			d.Read(t.Context(), fwdatasource.ReadRequest{
				Config: tfsdk.Config{Schema: schemaResp.Schema, Raw: configRaw},
			}, resp)

			lists := fake.requestsTo("GET", "/v1/teams")
			if len(lists) != 1 || lists[0].Query.Get("name") != "ml" {
				t.Fatalf("got team lists %v, want one filtered by name ml", lists)
			}
			if resp.Diagnostics.HasError() != test.wantError {
				t.Fatalf("got diagnostics %v, want error %v", resp.Diagnostics, test.wantError)
			}
			if test.wantError {
				return
			}

			var got teamDataSourceModel
			if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
				t.Fatalf("reading resulting state: %v", diags)
			}
			if got.ID.ValueString() != "team-1" {
				t.Errorf("got id %q, want %q", got.ID.ValueString(), "team-1")
			}
			if got.Icon.ValueString() != icon {
				t.Errorf("got icon %q, want %q", got.Icon.ValueString(), icon)
			}
		})
	}
}
