package provider

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/basetenlabs/baseten-go/client"
	"github.com/basetenlabs/baseten-go/client/managementapi"
	"github.com/hashicorp/terraform-plugin-framework-timetypes/timetypes"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
)

// volumeHeadTag is the reserved tag every push moves. It is not a tag a
// configuration can set.
const volumeHeadTag = "head"

// volumeReasonInvalidLifecycle is the volume service's refusal to commit a
// version that exists but is deleted. baseten-go has no constant for it.
const volumeReasonInvalidLifecycle client.VolumeErrorReason = "INVALID_LIFECYCLE"

// volumeResource manages a BDN volume by pushing a local directory to it.
type volumeResource struct {
	client *client.ManagementClient
	push   volumePushFunc
}

type volumeResourceModel struct {
	Namespace          types.String      `tfsdk:"namespace"`
	Name               types.String      `tfsdk:"name"`
	Hosting            types.String      `tfsdk:"hosting"`
	Push               types.Object      `tfsdk:"push"`
	Tags               types.Set         `tfsdk:"tags"`
	ExpiresAt          timetypes.RFC3339 `tfsdk:"expires_at"`
	DeletionProtection types.Bool        `tfsdk:"deletion_protection"`
	Ref                types.String      `tfsdk:"ref"`
	VersionRef         types.String      `tfsdk:"version_ref"`
	Digest             types.String      `tfsdk:"digest"`
	TagRefs            types.Map         `tfsdk:"tag_refs"`
}

type volumePushModel struct {
	Dir        types.String `tfsdk:"dir"`
	SourceHash types.String `tfsdk:"source_hash"`
	Triggers   types.Map    `tfsdk:"triggers"`
}

var (
	_ resource.Resource                   = &volumeResource{}
	_ resource.ResourceWithConfigure      = &volumeResource{}
	_ resource.ResourceWithValidateConfig = &volumeResource{}
	_ resource.ResourceWithModifyPlan     = &volumeResource{}
)

func newVolumeResource() resource.Resource {
	return &volumeResource{}
}

func (r *volumeResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_volume"
}

func volumePushSchemaAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"dir": schema.StringAttribute{
			MarkdownDescription: "Path to the local directory to push. Symlinks are pushed as links, not " +
				"followed. **Editing anything in it pushes a new version**, unless `source_hash` is set.",
			Required: true,
		},
		"source_hash": schema.StringAttribute{
			MarkdownDescription: "How the provider recognizes that the directory changed. Left unset it is " +
				"computed from every path, file, permission, and symlink target in `dir`. Hashing reads the " +
				"whole directory on every plan, so set this to skip that on a large one, supplying any value " +
				"that changes when the contents do, such as a commit SHA.\n\n" +
				"~> This overrides *how the source is identified*; it is not a way to force a push. Use " +
				"`triggers` to force a push.",
			Optional: true,
			Computed: true,
		},
		"triggers": schema.MapAttribute{
			MarkdownDescription: "Arbitrary values that push a new version when any of them changes, even " +
				"though the directory did not. Keys are yours to choose and record why.",
			Optional:    true,
			ElementType: types.StringType,
		},
	}
}

func (r *volumeResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A BDN volume, a versioned directory tree models mount through `bdn.mounts`. " +
			"Terraform pushes a local directory to it, publishing a new version whenever the directory " +
			"changes. For a volume filled some other way, such as by a sync, use the `baseten_volume` data " +
			"source.\n\n" +
			"~> Each push moves head. `version_ref` is the version this resource last pushed, not the " +
			"current head: pushes made outside Terraform are not drift, and Terraform never moves head back.",
		Attributes: map[string]schema.Attribute{
			"namespace": schema.StringAttribute{
				MarkdownDescription: "Namespace the volume belongs to. Changing this creates a new volume and " +
					"deletes the old one.",
				Required: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Name of the volume. Changing this creates a new volume and deletes the " +
					"old one.",
				Required: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"hosting": schema.StringAttribute{
				MarkdownDescription: volumeHostingDescription + " Changing this creates a new volume and " +
					"deletes the old one.",
				Optional: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"push": schema.SingleNestedAttribute{
				MarkdownDescription: "The local directory to push. A push happens on create, when the " +
					"directory changes, and when `triggers` changes.",
				Required:   true,
				Attributes: volumePushSchemaAttributes(),
			},
			"tags": schema.SetAttribute{
				MarkdownDescription: "Tags pointing at the version this resource pushed. Each push moves them " +
					"to the new version along with it. Removing a name deletes that tag. Tags not listed here " +
					"are left alone. `head` is reserved and cannot be listed.",
				Optional:    true,
				ElementType: types.StringType,
			},
			"expires_at": schema.StringAttribute{
				MarkdownDescription: "Time the whole volume expires, in RFC 3339 format with a UTC offset. When " +
					"it does, every version is deleted and every tag removed, and the next plan pushes again. " +
					"Leave unset for a volume that never expires.",
				Optional:   true,
				CustomType: timetypes.RFC3339Type{},
			},
			"deletion_protection": schema.BoolAttribute{
				MarkdownDescription: "Whether Terraform is prevented from deleting this volume. Defaults to " +
					"true, because every model mounting it breaks. Set to false and apply before destroying. A " +
					"destroy deletes every version, each restorable until its recovery window closes.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(true),
			},
			"ref": schema.StringAttribute{
				MarkdownDescription: "Unpinned ref to the volume, `bdn:<namespace>/<name>`, which follows head. " +
					"Note head also moves on pushes made outside Terraform.",
				Computed: true,
			},
			"version_ref": schema.StringAttribute{
				MarkdownDescription: "Ref pinned to the version this resource last pushed, " +
					"`bdn:<namespace>/<name>@b3:<digest>`. Use it as a mount `source` with the `pinned` update " +
					"policy, so a new push redeploys the model. This is not necessarily the current head: a " +
					"push made outside Terraform does not change it.",
				Computed: true,
			},
			"digest": schema.StringAttribute{
				MarkdownDescription: "Content digest of the version this resource last pushed, `b3:<hex>`.",
				Computed:            true,
			},
			"tag_refs": schema.MapAttribute{
				MarkdownDescription: "Unpinned ref for each of `tags`, `bdn:<namespace>/<name>:<tag>`, keyed by " +
					"tag. Use one as a mount `source` with the `watch` update policy to follow pushes without " +
					"redeploying the model.",
				Computed:    true,
				ElementType: types.StringType,
			},
		},
	}
}

func (r *volumeResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config volumeResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !config.Hosting.IsUnknown() {
		if _, _, err := volumeHosting(config.Hosting); err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("hosting"), "Invalid hosting", err.Error())
		}
	}
	for _, element := range config.Tags.Elements() {
		if tag, ok := element.(types.String); ok && tag.ValueString() == volumeHeadTag && !tag.IsUnknown() {
			resp.Diagnostics.AddAttributeError(
				path.Root("tags"),
				"Reserved tag",
				"head is not a tag that can be set: every push already moves it to the new version.",
			)
		}
	}
}

func (r *volumeResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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
	r.push = volumeDefaultPush(managementClient)
}

// ModifyPlan settles the source hash so the plan shows whether a push happens.
// version_ref and digest carry that decision to the apply: they are unknown
// exactly when it pushes.
func (r *volumeResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var plan, config volumeResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Both refs depend only on configuration, so they are known at plan time and
	// a model following one does not wait on the push.
	plan.Ref, plan.TagRefs = volumePlannedRefs(plan)

	// A replacement pushes into a new volume, which the framework already plans
	// like a create.
	creating := req.State.Raw.IsNull() || len(resp.RequiresReplace) > 0
	var state volumeResourceModel
	if !req.State.Raw.IsNull() {
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	if plan.Push.IsUnknown() || config.Push.IsUnknown() {
		plan.VersionRef, plan.Digest = types.StringUnknown(), types.StringUnknown()
		resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
		return
	}
	var push, configPush volumePushModel
	resp.Diagnostics.Append(plan.Push.As(ctx, &push, basetypes.ObjectAsOptions{})...)
	resp.Diagnostics.Append(config.Push.As(ctx, &configPush, basetypes.ObjectAsOptions{})...)
	if resp.Diagnostics.HasError() {
		return
	}

	// A configured source_hash is taken verbatim, which is the point of setting
	// it: the directory is not read.
	switch {
	case !configPush.SourceHash.IsNull():
		push.SourceHash = configPush.SourceHash
	case push.Dir.IsUnknown():
		push.SourceHash = types.StringUnknown()
	default:
		hash, err := volumeDirHash(push.Dir.ValueString())
		if err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("push").AtName("dir"), "Unable to hash the volume directory", err.Error())
			return
		}
		push.SourceHash = types.StringValue(hash)
	}

	pushes := creating
	if !creating {
		var statePush volumePushModel
		resp.Diagnostics.Append(state.Push.As(ctx, &statePush, basetypes.ObjectAsOptions{})...)
		if resp.Diagnostics.HasError() {
			return
		}
		pushes = !push.SourceHash.Equal(statePush.SourceHash) || !push.Triggers.Equal(statePush.Triggers)
	}
	if pushes {
		plan.VersionRef, plan.Digest = types.StringUnknown(), types.StringUnknown()
	} else {
		plan.VersionRef, plan.Digest = state.VersionRef, state.Digest
	}

	pushObject, diags := types.ObjectValueFrom(ctx, attrTypesOf(volumePushSchemaAttributes()), push)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.Push = pushObject
	resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
}

func (r *volumeResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan volumeResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	_, apiHosting, err := volumeHosting(plan.Hosting)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("hosting"), "Invalid hosting", err.Error())
		return
	}

	resp.Diagnostics.Append(r.pushVolume(ctx, &plan, "")...)
	if resp.Diagnostics.HasError() {
		return
	}

	// State is not saved when this fails: a create that errors after saving
	// state leaves the resource tainted, and replacing it is blocked by
	// deletion_protection. Without state, the next apply pushes again, which
	// publishes the same version, and retries this.
	if modelIsSet(plan.ExpiresAt) {
		resp.Diagnostics.Append(r.patchExpiresAt(ctx, plan, apiHosting)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *volumeResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state volumeResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	_, apiHosting, err := volumeHosting(state.Hosting)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("hosting"), "Invalid hosting", err.Error())
		return
	}
	namespace, name := state.Namespace.ValueString(), state.Name.ValueString()

	volume, err := r.client.API().GetVolumesVolumeName(ctx, namespace, name,
		managementapi.GetV1VolumesVolumeNamespaceVolumeNameParams{Hosting: apiHosting})
	if modelIsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to read Baseten volume", err.Error())
		return
	}

	// The version this resource pushed going away, by deletion or expiry, means
	// the next apply pushes again. Once purged it is simply gone.
	version, err := r.client.API().GetVolumesVersionsVolumeVersion(ctx, namespace, name,
		"@"+state.Digest.ValueString(),
		managementapi.GetV1VolumesVolumeNamespaceVolumeNameVersionsVolumeVersionParams{Hosting: apiHosting})
	if modelIsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to read Baseten volume version", err.Error())
		return
	}
	// Still restorable, so the digest is kept for the push to restore, since
	// republishing the same content is refused until the version is restored.
	// Clearing the hash is what makes the plan push.
	if version.Lifecycle != "ALIVE" {
		var push volumePushModel
		resp.Diagnostics.Append(state.Push.As(ctx, &push, basetypes.ObjectAsOptions{})...)
		push.SourceHash = types.StringNull()
		pushObject, diags := types.ObjectValueFrom(ctx, attrTypesOf(volumePushSchemaAttributes()), push)
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
		state.Push = pushObject
		version.Tags = nil
	}

	// A configured tag that no longer points at this version, because it was
	// deleted or moved elsewhere, drops out of state so the plan sets it again.
	// Tags not configured are not this resource's to report.
	onVersion := make(map[string]bool, len(version.Tags))
	for _, tag := range version.Tags {
		onVersion[tag] = true
	}
	var kept []attr.Value
	for _, element := range state.Tags.Elements() {
		if tag, ok := element.(types.String); ok && onVersion[tag.ValueString()] {
			kept = append(kept, tag)
		}
	}
	if !state.Tags.IsNull() {
		tags, diags := types.SetValue(types.StringType, kept)
		resp.Diagnostics.Append(diags...)
		state.Tags = tags
	}

	if volume.ExpiresAt == nil {
		state.ExpiresAt = timetypes.NewRFC3339Null()
	} else {
		// Kept as written when it is the same instant, so an offset spelled
		// differently than Baseten returns it is not drift.
		stateExpiresAt, diags := state.ExpiresAt.ValueRFC3339Time()
		if diags.HasError() || !stateExpiresAt.Equal(*volume.ExpiresAt) {
			state.ExpiresAt = timetypes.NewRFC3339TimeValue(*volume.ExpiresAt)
		}
	}

	state.Ref, state.TagRefs = volumePlannedRefs(state)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *volumeResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state volumeResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	_, apiHosting, err := volumeHosting(plan.Hosting)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("hosting"), "Invalid hosting", err.Error())
		return
	}
	planTags, diags := volumeTags(ctx, plan.Tags)
	resp.Diagnostics.Append(diags...)
	stateTags, diags := volumeTags(ctx, state.Tags)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// State is saved after each step, so a failure partway records what did
	// happen and the next plan retries the rest. Tags and expiry start as they
	// were; the push applies the planned tags, and the next Read drops any
	// that are not on the version recorded here.
	current := plan
	current.Tags, current.ExpiresAt = state.Tags, state.ExpiresAt

	// Removed tags go before any push: once state records a new version, Read
	// drops tags not on it, so a failed delete after the push would be forgotten.
	namespace, name := plan.Namespace.ValueString(), plan.Name.ValueString()
	for _, tag := range volumeTagsMissing(stateTags, planTags) {
		_, err := r.client.API().DeleteVolumesTags(ctx, namespace, name, tag,
			managementapi.DeleteVolumeTagRequest{Hosting: apiHosting})
		if err != nil && !modelIsNotFound(err) {
			resp.Diagnostics.AddAttributeError(path.Root("tags"), "Unable to delete volume tag",
				fmt.Sprintf("Deleting tag %q: %v", tag, err))
			return
		}
	}

	// The plan left version_ref unknown exactly when this pushes.
	toSet := planTags
	if plan.VersionRef.IsUnknown() {
		resp.Diagnostics.Append(r.pushVolume(ctx, &plan, state.Digest.ValueString())...)
		if resp.Diagnostics.HasError() {
			return
		}
		// The push applied every planned tag along with the new version.
		toSet = nil
		current.Push, current.VersionRef, current.Digest = plan.Push, plan.VersionRef, plan.Digest
		resp.Diagnostics.Append(resp.State.Set(ctx, &current)...)
	} else {
		toSet = volumeTagsMissing(planTags, stateTags)
	}

	for _, tag := range toSet {
		_, err := r.client.API().PostVolumesTags(ctx, namespace, name, managementapi.SetVolumeTagRequest{
			Tag:     tag,
			Version: "@" + plan.Digest.ValueString(),
			Hosting: apiHosting,
		})
		if err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("tags"), "Unable to set volume tag",
				fmt.Sprintf("Setting tag %q: %v", tag, err))
			return
		}
	}
	current.Tags = plan.Tags
	resp.Diagnostics.Append(resp.State.Set(ctx, &current)...)

	if !plan.ExpiresAt.Equal(state.ExpiresAt) {
		resp.Diagnostics.Append(r.patchExpiresAt(ctx, plan, apiHosting)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *volumeResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state volumeResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if state.DeletionProtection.ValueBool() {
		resp.Diagnostics.AddAttributeError(
			path.Root("deletion_protection"),
			"Volume is protected from deletion",
			"Set deletion_protection = false and apply that change before destroying this volume. Deleting "+
				"it deletes every version, and every model mounting it breaks.",
		)
		return
	}

	_, apiHosting, err := volumeHosting(state.Hosting)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("hosting"), "Invalid hosting", err.Error())
		return
	}
	_, err = r.client.API().DeleteVolumes(ctx, state.Namespace.ValueString(), state.Name.ValueString(),
		managementapi.DeleteVolumeRequest{Hosting: apiHosting})
	if err != nil && !modelIsNotFound(err) {
		resp.Diagnostics.AddError("Unable to delete Baseten volume", err.Error())
	}
}

// pushVolume pushes the model's directory with its tags and records the
// version it published, settling the source hash if the plan could not.
// restoreDigest is the version last pushed, restored if the push is refused
// for republishing it while deleted.
func (r *volumeResource) pushVolume(ctx context.Context, model *volumeResourceModel, restoreDigest string) diag.Diagnostics {
	var diags diag.Diagnostics
	transferHosting, apiHosting, err := volumeHosting(model.Hosting)
	if err != nil {
		diags.AddAttributeError(path.Root("hosting"), "Invalid hosting", err.Error())
		return diags
	}
	var push volumePushModel
	diags.Append(model.Push.As(ctx, &push, basetypes.ObjectAsOptions{})...)
	tags, tagDiags := volumeTags(ctx, model.Tags)
	diags.Append(tagDiags...)
	if diags.HasError() {
		return diags
	}

	if push.SourceHash.IsUnknown() {
		hash, err := volumeDirHash(push.Dir.ValueString())
		if err != nil {
			diags.AddAttributeError(path.Root("push").AtName("dir"), "Unable to hash the volume directory", err.Error())
			return diags
		}
		push.SourceHash = types.StringValue(hash)
		pushObject, objectDiags := types.ObjectValueFrom(ctx, attrTypesOf(volumePushSchemaAttributes()), push)
		diags.Append(objectDiags...)
		if diags.HasError() {
			return diags
		}
		model.Push = pushObject
	}

	namespace, name := model.Namespace.ValueString(), model.Name.ValueString()
	options := client.PushVolumeOptions{
		Ref:       client.VolumeRef{Namespace: namespace, Volume: name},
		Hosting:   transferHosting,
		SourceDir: push.Dir.ValueString(),
		Tags:      tags,
	}
	result, err := r.push(ctx, options)
	// Republishing content whose version is deleted but still restorable is
	// refused until it is restored. The digest recorded in state is that
	// version when the push is re-publishing what Terraform last pushed.
	var volumeErr *client.VolumeError
	if errors.As(err, &volumeErr) && volumeErr.Reason == volumeReasonInvalidLifecycle {
		if restoreDigest == "" {
			diags.AddError("Unable to push the Baseten volume",
				fmt.Sprintf("%v\n\nA deleted version of this volume has the same contents and must be restored "+
					"first. Find it with 'baseten volume versions %s --include-tombstoned' and restore it with "+
					"'baseten volume restore'.", err, volumeRef(namespace, name, "")))
			return diags
		}
		_, restoreErr := r.client.API().PostVolumesVersionsRestore(ctx, namespace, name, "@"+restoreDigest,
			managementapi.RestoreVolumeVersionRequest{Hosting: apiHosting})
		if restoreErr != nil {
			diags.AddError("Unable to restore the deleted Baseten volume version",
				fmt.Sprintf("The push was refused because a deleted version has the same contents (%v), and "+
					"restoring %s failed: %v", err, restoreDigest, restoreErr))
			return diags
		}
		result, err = r.push(ctx, options)
	}
	if err != nil {
		diags.AddError("Unable to push the Baseten volume", err.Error())
		return diags
	}
	if result.HeadMoveDenied {
		diags.AddWarning(
			"Volume head did not move",
			"The API key cannot move the volume's head, so the version was published but refs without a tag "+
				"still resolve to the previous one. version_ref and the tags point at the new version.",
		)
	}
	model.VersionRef = types.StringValue(result.VersionRef.String())
	model.Digest = types.StringValue(result.VersionRef.Digest)
	return diags
}

// patchExpiresAt sets the volume's expiry to the model's, clearing it when null.
func (r *volumeResource) patchExpiresAt(
	ctx context.Context,
	model volumeResourceModel,
	apiHosting *managementapi.VolumeHosting,
) diag.Diagnostics {
	var diags diag.Diagnostics
	// The request always carries expires_at, since a body setting no field is
	// rejected. Null clears it.
	expiresAt := managementapi.NewOptional[time.Time](nil)
	if modelIsSet(model.ExpiresAt) {
		value, valueDiags := model.ExpiresAt.ValueRFC3339Time()
		diags.Append(valueDiags...)
		if diags.HasError() {
			return diags
		}
		expiresAt = managementapi.NewOptional(&value)
	}
	_, err := r.client.API().PatchVolumes(ctx, model.Namespace.ValueString(), model.Name.ValueString(),
		managementapi.PatchVolumeRequest{ExpiresAt: expiresAt, Hosting: apiHosting})
	if err != nil {
		diags.AddAttributeError(path.Root("expires_at"), "Unable to set the volume expiration time", err.Error())
	}
	return diags
}

// volumePlannedRefs derives ref and tag_refs, which depend only on namespace,
// name, and tags, leaving them unknown while those are.
func volumePlannedRefs(model volumeResourceModel) (types.String, types.Map) {
	if model.Namespace.IsUnknown() || model.Name.IsUnknown() {
		return types.StringUnknown(), types.MapUnknown(types.StringType)
	}
	namespace, name := model.Namespace.ValueString(), model.Name.ValueString()
	ref := types.StringValue(volumeRef(namespace, name, ""))
	if model.Tags.IsUnknown() {
		return ref, types.MapUnknown(types.StringType)
	}
	tagRefs := make(map[string]attr.Value, len(model.Tags.Elements()))
	for _, element := range model.Tags.Elements() {
		tag, ok := element.(types.String)
		if !ok || tag.IsUnknown() {
			return ref, types.MapUnknown(types.StringType)
		}
		tagRefs[tag.ValueString()] = types.StringValue(volumeRef(namespace, name, tag.ValueString()))
	}
	return ref, types.MapValueMust(types.StringType, tagRefs)
}

// volumeTags unpacks a tags set in a stable order.
func volumeTags(ctx context.Context, set types.Set) ([]string, diag.Diagnostics) {
	var tags []string
	diags := set.ElementsAs(ctx, &tags, false)
	sort.Strings(tags)
	return tags, diags
}

// volumeTagsMissing returns the tags in want that have is missing.
func volumeTagsMissing(want, have []string) []string {
	present := make(map[string]bool, len(have))
	for _, tag := range have {
		present[tag] = true
	}
	var missing []string
	for _, tag := range want {
		if !present[tag] {
			missing = append(missing, tag)
		}
	}
	return missing
}
