package provider

import (
	"context"
	"fmt"

	"github.com/basetenlabs/baseten-go/client"
	"github.com/basetenlabs/baseten-go/client/managementapi"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ datasource.DataSource                   = &regionsDataSource{}
	_ datasource.DataSourceWithConfigure      = &regionsDataSource{}
	_ datasource.DataSourceWithValidateConfig = &regionsDataSource{}
)

// regionsDataSource lists the regions models can be deployed in, either across
// the organization or for a single team.
type regionsDataSource struct {
	client *client.ManagementClient
}

type regionsDataSourceModel struct {
	TeamID   types.String  `tfsdk:"team_id"`
	TeamName types.String  `tfsdk:"team_name"`
	Regions  []regionModel `tfsdk:"regions"`
}

type regionModel struct {
	Slug        types.String `tfsdk:"slug"`
	DisplayName types.String `tfsdk:"display_name"`
}

func newRegionsDataSource() datasource.DataSource {
	return &regionsDataSource{}
}

func (d *regionsDataSource) Metadata(ctx context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_regions"
}

func (d *regionsDataSource) Schema(ctx context.Context, req datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Lists the regions models can be deployed in, either across the organization or " +
			"for a single team. A region's `slug` is what selects it when deploying a model, the same value " +
			"`baseten model push --region` takes.\n\n" +
			"The available regions depend on the organization and can change, so read them here rather " +
			"than hardcoding a slug.",
		Attributes: map[string]schema.Attribute{
			"team_id": schema.StringAttribute{
				MarkdownDescription: "ID of the team to list regions for. Conflicts with `team_name`. When neither " +
					"is set, the regions available to the organization are listed.",
				Optional: true,
				Computed: true,
			},
			"team_name": schema.StringAttribute{
				MarkdownDescription: "Name of the team to list regions for, resolved to an ID. Conflicts with " +
					"`team_id`.",
				Optional: true,
			},
			"regions": schema.ListNestedAttribute{
				MarkdownDescription: "Regions available, in the order the API returns them.",
				Computed:            true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"slug": schema.StringAttribute{
							MarkdownDescription: "Stable identifier of the region, used to select it when deploying.",
							Computed:            true,
						},
						"display_name": schema.StringAttribute{
							MarkdownDescription: "Human-readable name of the region.",
							Computed:            true,
						},
					},
				},
			},
		},
	}
}

func (d *regionsDataSource) ValidateConfig(ctx context.Context, req datasource.ValidateConfigRequest, resp *datasource.ValidateConfigResponse) {
	var config regionsDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !config.TeamID.IsNull() && !config.TeamName.IsNull() {
		resp.Diagnostics.AddError(
			"Conflicting team attributes",
			"Set team_id or team_name, not both.",
		)
	}
}

func (d *regionsDataSource) Configure(ctx context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	managementClient, ok := req.ProviderData.(*client.ManagementClient)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected provider data",
			fmt.Sprintf("Expected *client.ManagementClient, got %T.", req.ProviderData),
		)
		return
	}
	d.client = managementClient
}

func (d *regionsDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var config regionsDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	teamID, diags := resolveTeamID(ctx, d.client, config.TeamID, config.TeamName)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	var regions *managementapi.Regions
	var err error
	if teamID == "" {
		regions, err = d.client.API().GetRegions(ctx)
	} else {
		regions, err = d.client.API().GetTeamsRegions(ctx, teamID)
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to list Baseten regions", err.Error())
		return
	}

	// An empty list rather than null, so a configuration can index or count it
	// without a null check.
	config.Regions = make([]regionModel, 0, len(regions.Regions))
	for _, region := range regions.Regions {
		config.Regions = append(config.Regions, regionModel{
			Slug:        types.StringValue(region.Slug),
			DisplayName: types.StringValue(region.DisplayName),
		})
	}
	// Organization-wide regions belong to no team, so there is no ID to report.
	if teamID == "" {
		config.TeamID = types.StringNull()
	} else {
		config.TeamID = types.StringValue(teamID)
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &config)...)
}
