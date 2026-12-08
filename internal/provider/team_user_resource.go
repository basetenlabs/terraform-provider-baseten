package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/basetenlabs/baseten-go/client"
	"github.com/basetenlabs/baseten-go/client/managementapi"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// teamRoleTemporaryNotice repeats the API's own caveat about team roles.
const teamRoleTemporaryNotice = "Temporary; may be removed once fine-grained access control is available."

// teamUserResource manages one user's team role on one team.
//
// It has no deletion_protection attribute: changing the user or team replaces
// the resource, which a guard would block, and a removed role can be given back.
type teamUserResource struct {
	client *client.ManagementClient
}

type teamUserResourceModel struct {
	TeamID    types.String `tfsdk:"team_id"`
	UserID    types.String `tfsdk:"user_id"`
	UserEmail types.String `tfsdk:"user_email"`
	TeamRole  types.String `tfsdk:"team_role"`
}

var (
	_ resource.Resource                   = &teamUserResource{}
	_ resource.ResourceWithConfigure      = &teamUserResource{}
	_ resource.ResourceWithValidateConfig = &teamUserResource{}
	_ resource.ResourceWithImportState    = &teamUserResource{}
)

func newTeamUserResource() resource.Resource {
	return &teamUserResource{}
}

func (r *teamUserResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_team_user"
}

func (r *teamUserResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: teamNotGANotice +
			"A user's team role on a team, which is what adds them to the team. Requires an organization " +
			"admin. " + teamRoleTemporaryNotice + " " + teamUnavailableNotice + "\n\n" +
			"Removing the team role removes the user from the team and reassigns their models, chains, and " +
			"training projects in the team to an organization admin. Giving the role back does not return " +
			"them. Access through a directory group or from being an organization admin remains.\n\n" +
			"Organization admins have access to every team and can't be given a team role. Adding a user " +
			"who already has a team role on the team fails; bring it under management with `terraform " +
			"import` instead.",
		Attributes: map[string]schema.Attribute{
			"team_id": schema.StringAttribute{
				MarkdownDescription: "ID of the team, from `baseten_team.example.id` or " +
					"`data.baseten_team.example.id`. Changing this removes the user from the old team and " +
					"adds them to the new one.",
				Required: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"user_id": schema.StringAttribute{
				MarkdownDescription: "ID of the user. Set this or `user_email`. Changing it replaces the " +
					"team role.",
				Optional: true,
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplaceIfConfigured(),
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"user_email": schema.StringAttribute{
				MarkdownDescription: "Email address of the user, resolved to an ID. Set this or `user_id`. " +
					"Changing it replaces the team role.",
				Optional: true,
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplaceIfConfigured(),
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"team_role": schema.StringAttribute{
				MarkdownDescription: "Team role of the user. One of `TEAM_ADMIN`, `TEAM_MEMBER`, or " +
					"`TEAM_VIEWER`. In an organization without teams enabled, `TEAM_ADMIN` on the default " +
					"team is rejected. " + teamRoleTemporaryNotice,
				Required: true,
			},
		},
	}
}

func (r *teamUserResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config teamUserResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// An unknown value may still resolve to null, so wait until both are known.
	if config.UserID.IsUnknown() || config.UserEmail.IsUnknown() {
		return
	}
	if config.UserID.IsNull() == config.UserEmail.IsNull() {
		resp.Diagnostics.AddError("Invalid user attributes", "Set exactly one of user_id or user_email.")
	}
}

func (r *teamUserResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *teamUserResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan teamUserResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	userID := plan.UserID.ValueString()
	if !modelIsSet(plan.UserID) {
		var diags diag.Diagnostics
		userID, diags = teamUserResolveEmail(ctx, r.client, plan.UserEmail.ValueString())
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	teamUser, err := r.client.API().PostTeamsUsers(ctx, plan.TeamID.ValueString(), managementapi.CreateTeamUserRequest{
		UserId:   userID,
		TeamRole: managementapi.TeamRole(plan.TeamRole.ValueString()),
	})
	if err != nil {
		resp.Diagnostics.AddError("Unable to add the user to the Baseten team", err.Error())
		return
	}

	plan.UserID = types.StringValue(teamUser.UserId)
	if !modelIsSet(plan.UserEmail) {
		plan.UserEmail = types.StringPointerValue(teamUser.UserEmail)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *teamUserResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state teamUserResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	teamUser, err := r.client.API().GetTeamsUsersUserId(ctx, state.TeamID.ValueString(), state.UserID.ValueString())
	if err != nil {
		if modelIsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Unable to read the user's Baseten team role", err.Error())
		return
	}
	// Access only through a directory group or from being an organization admin
	// leaves no team role for this resource to manage.
	if teamUser.DirectTeamRole == nil {
		resp.State.RemoveResource(ctx)
		return
	}

	state.TeamRole = types.StringValue(string(*teamUser.DirectTeamRole))
	state.UserEmail = types.StringPointerValue(teamUser.UserEmail)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *teamUserResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state teamUserResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Everything but the role replaces the resource.
	_, err := r.client.API().PatchTeamsUsers(ctx, state.TeamID.ValueString(), state.UserID.ValueString(),
		managementapi.UpdateTeamUserRequest{TeamRole: managementapi.TeamRole(plan.TeamRole.ValueString())})
	if err != nil {
		resp.Diagnostics.AddError("Unable to change the user's Baseten team role", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *teamUserResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state teamUserResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	_, err := r.client.API().DeleteTeamsUsers(ctx, state.TeamID.ValueString(), state.UserID.ValueString())
	if err != nil && !modelIsNotFound(err) {
		resp.Diagnostics.AddError("Unable to remove the user from the Baseten team", err.Error())
	}
}

func (r *teamUserResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	teamID, user, found := strings.Cut(req.ID, "/")
	if !found || teamID == "" || user == "" {
		resp.Diagnostics.AddError(
			"Invalid import ID",
			fmt.Sprintf("Expected <team_id>/<user_id> or <team_id>/<user_email>, got %q.", req.ID),
		)
		return
	}

	// User IDs never contain @, and every email does.
	userID := user
	if strings.Contains(user, "@") {
		var diags diag.Diagnostics
		userID, diags = teamUserResolveEmail(ctx, r.client, user)
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	// Read fills in the rest.
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("team_id"), teamID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("user_id"), userID)...)
}

// teamUserResolveEmail looks up the ID of the user with this email.
func teamUserResolveEmail(ctx context.Context, managementClient *client.ManagementClient, email string) (string, diag.Diagnostics) {
	var diags diag.Diagnostics
	users, err := managementClient.API().GetUsers(ctx, managementapi.GetV1UsersParams{Email: &email})
	if err != nil {
		diags.AddError("Unable to list Baseten users", err.Error())
		return "", diags
	}
	if len(users.Items) == 0 {
		diags.AddAttributeError(path.Root("user_email"), "User not found", fmt.Sprintf("No user has the email %q.", email))
		return "", diags
	}
	return users.Items[0].UserId, diags
}
