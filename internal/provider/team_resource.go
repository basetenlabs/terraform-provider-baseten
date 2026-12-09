package provider

import (
	"context"
	"fmt"
	"time"

	"github.com/basetenlabs/baseten-go/client"
	"github.com/basetenlabs/baseten-go/client/managementapi"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// teamNotGANotice opens the description of every resource built on the team
// management API, which Baseten marks unstable.
const teamNotGANotice = "⚠️ The Baseten team management API is not GA yet, so this resource may change " +
	"between releases.\n\n"

// teamUnavailableNotice explains the not found an organization without team
// management gets from every team management endpoint.
const teamUnavailableNotice = "Organizations without team management get not found."

// teamResource manages a team.
type teamResource struct {
	client *client.ManagementClient
}

type teamResourceModel struct {
	Name               types.String `tfsdk:"name"`
	Icon               types.String `tfsdk:"icon"`
	DeletionProtection types.Bool   `tfsdk:"deletion_protection"`
	ID                 types.String `tfsdk:"id"`
	Default            types.Bool   `tfsdk:"default"`
	CreatedAt          types.String `tfsdk:"created_at"`
}

var (
	_ resource.Resource                = &teamResource{}
	_ resource.ResourceWithConfigure   = &teamResource{}
	_ resource.ResourceWithImportState = &teamResource{}
)

func newTeamResource() resource.Resource {
	return &teamResource{}
}

func (r *teamResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_team"
}

func (r *teamResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: teamNotGANotice +
			"A team, which owns models, secrets, and API keys. Requires an organization admin. " +
			teamUnavailableNotice + "\n\n" +
			"Creating a team isn't idempotent. If an apply fails after Baseten created the team, the next " +
			"one fails because the name is taken; bring the team under management with `terraform import` " +
			"instead.",
		Attributes: map[string]schema.Attribute{
			"name": schema.StringAttribute{
				MarkdownDescription: "Name of the team, unique among the organization's teams. Renaming a team " +
					"keeps its ID.",
				Required: true,
			},
			"icon": schema.StringAttribute{
				MarkdownDescription: "Emoji icon of the team, up to 10 characters. Removing it clears the icon.",
				Optional:            true,
			},
			"deletion_protection": schema.BoolAttribute{
				MarkdownDescription: "Whether Terraform is prevented from deleting this team. Defaults to true, " +
					"because deleting a team also deletes its inactive models, chains, and training projects, " +
					"its secrets and service accounts, and revokes its team API keys, none of which can be " +
					"undone. Set to false and apply before destroying.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(true),
			},
			"id": schema.StringAttribute{
				MarkdownDescription: "Unique identifier of the team.",
				Computed:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"default": schema.BoolAttribute{
				MarkdownDescription: "Whether this is the organization's default team, which can't be deleted.",
				Computed:            true,
				PlanModifiers: []planmodifier.Bool{
					boolplanmodifier.UseStateForUnknown(),
				},
			},
			"created_at": schema.StringAttribute{
				MarkdownDescription: "Time the team was created, in ISO 8601 format.",
				Computed:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
		},
	}
}

func (r *teamResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *teamResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan teamResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	body := managementapi.CreateTeamRequest{Name: plan.Name.ValueString()}
	if modelIsSet(plan.Icon) {
		icon := plan.Icon.ValueString()
		body.Icon = &icon
	}
	team, err := r.client.API().PostTeams(ctx, body)
	if err != nil {
		resp.Diagnostics.AddError("Unable to create Baseten team", err.Error())
		return
	}

	applyTeamToModel(&plan, team)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *teamResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state teamResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	team, err := r.client.API().GetTeamsTeamId(ctx, state.ID.ValueString())
	if err != nil {
		if modelIsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Unable to read Baseten team", err.Error())
		return
	}

	state.Name = types.StringValue(team.Name)
	state.Icon = types.StringPointerValue(team.Icon)
	// Import seeds only the ID, so the protection default has to be filled in.
	if state.DeletionProtection.IsNull() {
		state.DeletionProtection = types.BoolValue(true)
	}
	applyTeamToModel(&state, team)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *teamResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state teamResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Only changed fields are sent, and deletion_protection alone needs no call.
	var body managementapi.UpdateTeamRequest
	changed := false
	if !plan.Name.Equal(state.Name) {
		name := plan.Name.ValueString()
		body.Name = &name
		changed = true
	}
	if !plan.Icon.Equal(state.Icon) {
		body.Icon = managementapi.NewOptional(plan.Icon.ValueStringPointer())
		changed = true
	}
	if changed {
		team, err := r.client.API().PatchTeams(ctx, state.ID.ValueString(), body)
		if err != nil {
			resp.Diagnostics.AddError("Unable to update Baseten team", err.Error())
			return
		}
		applyTeamToModel(&plan, team)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *teamResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state teamResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if state.DeletionProtection.ValueBool() {
		resp.Diagnostics.AddAttributeError(
			path.Root("deletion_protection"),
			"Team is protected from deletion",
			"Set deletion_protection = false and apply that change before destroying this team. Deleting a "+
				"team also deletes its inactive models, chains, and training projects, its secrets and "+
				"service accounts, and revokes its team API keys, and none of it can be recovered.",
		)
		return
	}

	if _, err := r.client.API().DeleteTeams(ctx, state.ID.ValueString()); err != nil && !modelIsNotFound(err) {
		resp.Diagnostics.AddError("Unable to delete Baseten team", err.Error())
	}
}

func (r *teamResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// applyTeamToModel records the attributes Baseten assigns.
func applyTeamToModel(model *teamResourceModel, team *managementapi.Team) {
	model.ID = types.StringValue(team.Id)
	model.Default = types.BoolValue(team.Default)
	model.CreatedAt = types.StringValue(team.CreatedAt.Format(time.RFC3339))
}
