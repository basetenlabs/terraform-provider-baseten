package provider

import (
	"context"
	"fmt"
	"time"

	"github.com/basetenlabs/baseten-go/client"
	"github.com/basetenlabs/baseten-go/client/managementapi"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ datasource.DataSource              = &teamDataSource{}
	_ datasource.DataSourceWithConfigure = &teamDataSource{}
)

// teamDataSource reads a team without managing it.
type teamDataSource struct {
	client *client.ManagementClient
}

type teamDataSourceModel struct {
	Name      types.String `tfsdk:"name"`
	ID        types.String `tfsdk:"id"`
	Icon      types.String `tfsdk:"icon"`
	Default   types.Bool   `tfsdk:"default"`
	CreatedAt types.String `tfsdk:"created_at"`
}

func newTeamDataSource() datasource.DataSource {
	return &teamDataSource{}
}

func (d *teamDataSource) Metadata(ctx context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_team"
}

func (d *teamDataSource) Schema(ctx context.Context, req datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Reads an existing team by name, so a configuration can refer to it without " +
			"managing it, for example to pass its ID to `team_id` or to import it as a `baseten_team`.",
		Attributes: map[string]schema.Attribute{
			"name": schema.StringAttribute{
				MarkdownDescription: "Name of the team.",
				Required:            true,
			},
			"id": schema.StringAttribute{
				MarkdownDescription: "Unique identifier of the team.",
				Computed:            true,
			},
			"icon": schema.StringAttribute{
				MarkdownDescription: "Emoji icon of the team, if any.",
				Computed:            true,
			},
			"default": schema.BoolAttribute{
				MarkdownDescription: "Whether this is the organization's default team.",
				Computed:            true,
			},
			"created_at": schema.StringAttribute{
				MarkdownDescription: "Time the team was created, in ISO 8601 format.",
				Computed:            true,
			},
		},
	}
}

func (d *teamDataSource) Configure(ctx context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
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

func (d *teamDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var config teamDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	name := config.Name.ValueString()
	teams, err := d.client.API().GetTeams(ctx, managementapi.GetV1TeamsParams{Name: &name})
	if err != nil {
		resp.Diagnostics.AddError("Unable to list Baseten teams", err.Error())
		return
	}
	// Team names are unique within an organization, so there is at most one.
	if len(teams.Teams) == 0 {
		resp.Diagnostics.AddAttributeError(path.Root("name"), "Team not found", fmt.Sprintf("No team is named %q.", name))
		return
	}
	team := teams.Teams[0]

	config.ID = types.StringValue(team.Id)
	config.Icon = types.StringPointerValue(team.Icon)
	config.Default = types.BoolValue(team.Default)
	config.CreatedAt = types.StringValue(team.CreatedAt.Format(time.RFC3339))
	resp.Diagnostics.Append(resp.State.Set(ctx, &config)...)
}
