package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/basetenlabs/baseten-go/client"
	"github.com/basetenlabs/baseten-go/client/managementapi"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// environmentGroupResource manages the settings of an existing environment group.
type environmentGroupResource struct {
	client *client.ManagementClient
}

type environmentGroupResourceModel struct {
	Name         types.String                      `tfsdk:"name"`
	TeamID       types.String                      `tfsdk:"team_id"`
	TeamName     types.String                      `tfsdk:"team_name"`
	ManageAccess environmentGroupManageAccessModel `tfsdk:"manage_access"`
}

type environmentGroupManageAccessModel struct {
	IsRestricted types.Bool `tfsdk:"is_restricted"`
	UserIDs      []string   `tfsdk:"user_ids"`
}

var (
	_ resource.Resource                   = &environmentGroupResource{}
	_ resource.ResourceWithConfigure      = &environmentGroupResource{}
	_ resource.ResourceWithValidateConfig = &environmentGroupResource{}
)

func newEnvironmentGroupResource() resource.Resource {
	return &environmentGroupResource{}
}

func (r *environmentGroupResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_environment_group"
}

func (r *environmentGroupResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manage access settings of an environment group, which governs every environment of " +
			"the same name across the models and chains in a team.\n\n" +
			"The group must already exist: Baseten creates it when an environment of that name is first created " +
			"in the team. Use `depends_on` on the model that creates the environment.\n\n" +
			"The `manage_access` values are written on create and update but never read back, so changes made " +
			"outside Terraform are not detected. Destroying only removes the resource from state and leaves the " +
			"group's settings unchanged.",
		Attributes: map[string]schema.Attribute{
			"name": schema.StringAttribute{
				MarkdownDescription: "Name of the environment group, matching the environment name it governs.",
				Required:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"team_id": schema.StringAttribute{
				MarkdownDescription: "ID of the team owning the environment group. Conflicts with `team_name`. When " +
					"neither is set, the organization's default team is used.",
				Optional: true,
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplaceIfConfigured(),
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"team_name": schema.StringAttribute{
				MarkdownDescription: "Name of the team owning the environment group, resolved to an ID. Conflicts " +
					"with `team_id`. When neither is set, the organization's default team is used.",
				Optional: true,
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplaceIfConfigured(),
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"manage_access": schema.SingleNestedAttribute{
				MarkdownDescription: "Settings controlling who can manage the environment.",
				Required:            true,
				Attributes: map[string]schema.Attribute{
					"is_restricted": schema.BoolAttribute{
						MarkdownDescription: "Whether the environment is restricted to a specific set of users.",
						Required:            true,
					},
					"user_ids": schema.SetAttribute{
						MarkdownDescription: "IDs of users granted manage access while restricted. Organization and " +
							"team admins always have access.",
						ElementType: types.StringType,
						Required:    true,
					},
				},
			},
		},
	}
}

func (r *environmentGroupResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var teamID, teamName types.String
	// Read only the team attributes, because manage_access may still be unknown here.
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("team_id"), &teamID)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("team_name"), &teamName)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !teamID.IsNull() && !teamName.IsNull() {
		resp.Diagnostics.AddError(
			"Conflicting team attributes",
			"Set team_id or team_name, not both.",
		)
	}
}

func (r *environmentGroupResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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
	r.client = managementClient
}

func (r *environmentGroupResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan environmentGroupResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	teamID, diags := resolveTeamID(ctx, r.client, plan.TeamID, plan.TeamName)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	group, err := r.patchEnvironmentGroup(ctx, teamID, &plan)
	if err != nil {
		var respErr *managementapi.ResponseError
		if errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound {
			resp.Diagnostics.AddError(
				"Environment group not found",
				fmt.Sprintf("No environment group named %q exists in the team. Baseten creates it when an "+
					"environment of that name is first created, so create one first and add depends_on on "+
					"the model that creates it.", plan.Name.ValueString()),
			)
			return
		}
		resp.Diagnostics.AddError("Unable to update Baseten environment group", err.Error())
		return
	}

	applyEnvironmentGroupToModel(&plan, teamID, group)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Read refreshes only the team. manage_access is kept as is, because the API returns
// everyone with effective manage access (admins and directory group members
// included), not the configured user IDs.
func (r *environmentGroupResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state environmentGroupResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	teamID := state.TeamID.ValueString()
	var group *managementapi.EnvironmentGroup
	var err error
	if teamID == "" {
		group, err = r.client.API().GetEnvironmentGroupsEnvName(ctx, state.Name.ValueString())
	} else {
		group, err = r.client.API().GetTeamsEnvironmentGroupsEnvName(ctx, teamID, state.Name.ValueString())
	}
	if err != nil {
		var respErr *managementapi.ResponseError
		if errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Unable to read Baseten environment group", err.Error())
		return
	}

	state.TeamName = types.StringValue(group.TeamName)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *environmentGroupResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan environmentGroupResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// A name or team change forces replacement, so the team is already resolved in state.
	teamID := plan.TeamID.ValueString()

	group, err := r.patchEnvironmentGroup(ctx, teamID, &plan)
	if err != nil {
		resp.Diagnostics.AddError("Unable to update Baseten environment group", err.Error())
		return
	}

	applyEnvironmentGroupToModel(&plan, teamID, group)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete only removes the resource from state, because environment groups cannot be deleted.
func (r *environmentGroupResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
}

func (r *environmentGroupResource) patchEnvironmentGroup(
	ctx context.Context,
	teamID string,
	model *environmentGroupResourceModel,
) (*managementapi.EnvironmentGroup, error) {
	userIDs := model.ManageAccess.UserIDs
	if userIDs == nil {
		userIDs = []string{}
	}
	body := managementapi.UpdateEnvironmentGroupRequest{
		ManageAccess: &managementapi.UpdateEnvironmentGroupManageAccess{
			IsRestricted: model.ManageAccess.IsRestricted.ValueBool(),
			UserIds:      &userIDs,
		},
	}
	if teamID == "" {
		return r.client.API().PatchEnvironmentGroups(ctx, model.Name.ValueString(), body)
	}
	return r.client.API().PatchTeamsEnvironmentGroups(ctx, teamID, model.Name.ValueString(), body)
}

func applyEnvironmentGroupToModel(model *environmentGroupResourceModel, teamID string, group *managementapi.EnvironmentGroup) {
	// A known planned team name is kept, because the team may be renamed earlier in the same
	// apply and state must match the plan. Read refreshes it afterward.
	if model.TeamName.IsNull() || model.TeamName.IsUnknown() {
		model.TeamName = types.StringValue(group.TeamName)
	}
	if teamID == "" {
		model.TeamID = types.StringNull()
	} else {
		model.TeamID = types.StringValue(teamID)
	}
}
