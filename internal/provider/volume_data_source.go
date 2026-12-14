package provider

import (
	"context"
	"fmt"

	"github.com/basetenlabs/baseten-go/client"
	"github.com/basetenlabs/baseten-go/client/managementapi"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ datasource.DataSource                   = &volumeDataSource{}
	_ datasource.DataSourceWithConfigure      = &volumeDataSource{}
	_ datasource.DataSourceWithValidateConfig = &volumeDataSource{}
)

// volumeDataSource reads a BDN volume's head and tags, resolving each to a
// pinned ref, so a configuration can mount a volume it does not push.
type volumeDataSource struct {
	client *client.ManagementClient
}

type volumeDataSourceModel struct {
	Namespace  types.String `tfsdk:"namespace"`
	Name       types.String `tfsdk:"name"`
	Hosting    types.String `tfsdk:"hosting"`
	Ref        types.String `tfsdk:"ref"`
	VersionRef types.String `tfsdk:"version_ref"`
	Digest     types.String `tfsdk:"digest"`
	Tags       types.Map    `tfsdk:"tags"`
}

func newVolumeDataSource() datasource.DataSource {
	return &volumeDataSource{}
}

func (d *volumeDataSource) Metadata(ctx context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_volume"
}

func volumeDataSourceTagAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"ref": schema.StringAttribute{
			MarkdownDescription: "Unpinned ref to the tag, `bdn:<namespace>/<name>:<tag>`, which follows it.",
			Computed:            true,
		},
		"version_ref": schema.StringAttribute{
			MarkdownDescription: "Ref pinned to the version the tag points at, `bdn:<namespace>/<name>@b3:<digest>`.",
			Computed:            true,
		},
		"digest": schema.StringAttribute{
			MarkdownDescription: "Content digest of the version the tag points at, `b3:<hex>`.",
			Computed:            true,
		},
	}
}

func (d *volumeDataSource) Schema(ctx context.Context, req datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Reads an existing BDN volume, resolving its head and each tag to the version " +
			"it points at. Use this to mount a volume filled outside Terraform, such as by a sync or by " +
			"`baseten volume push`, pinned to its current version.",
		Attributes: map[string]schema.Attribute{
			"namespace": schema.StringAttribute{
				MarkdownDescription: "Namespace the volume belongs to.",
				Required:            true,
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Name of the volume.",
				Required:            true,
			},
			"hosting": schema.StringAttribute{
				MarkdownDescription: volumeHostingDescription,
				Optional:            true,
			},
			"ref": schema.StringAttribute{
				MarkdownDescription: "Unpinned ref to the volume, `bdn:<namespace>/<name>`, which follows head.",
				Computed:            true,
			},
			"version_ref": schema.StringAttribute{
				MarkdownDescription: "Ref pinned to the current head, `bdn:<namespace>/<name>@b3:<digest>`. Null " +
					"when the volume has no head.",
				Computed: true,
			},
			"digest": schema.StringAttribute{
				MarkdownDescription: "Content digest of the current head, `b3:<hex>`. Null when the volume has no " +
					"head.",
				Computed: true,
			},
			"tags": schema.MapNestedAttribute{
				MarkdownDescription: "Tags on the volume the API key can read, keyed by tag name.",
				Computed:            true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: volumeDataSourceTagAttributes(),
				},
			},
		},
	}
}

func (d *volumeDataSource) ValidateConfig(ctx context.Context, req datasource.ValidateConfigRequest, resp *datasource.ValidateConfigResponse) {
	var config volumeDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() || config.Hosting.IsUnknown() {
		return
	}
	if _, _, err := volumeHosting(config.Hosting); err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("hosting"), "Invalid hosting", err.Error())
	}
}

func (d *volumeDataSource) Configure(ctx context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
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

func (d *volumeDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var config volumeDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	_, apiHosting, err := volumeHosting(config.Hosting)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("hosting"), "Invalid hosting", err.Error())
		return
	}

	volume, err := d.client.API().GetVolumesVolumeName(ctx, config.Namespace.ValueString(), config.Name.ValueString(),
		managementapi.GetV1VolumesVolumeNamespaceVolumeNameParams{Hosting: apiHosting})
	if err != nil {
		resp.Diagnostics.AddError("Unable to read Baseten volume", err.Error())
		return
	}

	config.Ref = types.StringValue(volumeRef(volume.Namespace, volume.Name, ""))
	config.VersionRef, config.Digest = types.StringNull(), types.StringNull()
	if volume.Head != nil {
		config.VersionRef = types.StringValue(volumeVersionRef(volume.Namespace, volume.Name, volume.Head.Digest))
		config.Digest = types.StringValue(volume.Head.Digest)
	}

	tagType := types.ObjectType{AttrTypes: map[string]attr.Type{}}
	for name, attribute := range volumeDataSourceTagAttributes() {
		tagType.AttrTypes[name] = attribute.GetType()
	}
	tags := make(map[string]attr.Value, len(volume.Tags))
	for _, tag := range volume.Tags {
		tags[tag.Name] = types.ObjectValueMust(tagType.AttrTypes, map[string]attr.Value{
			"ref":         types.StringValue(volumeRef(volume.Namespace, volume.Name, tag.Name)),
			"version_ref": types.StringValue(volumeVersionRef(volume.Namespace, volume.Name, tag.Digest)),
			"digest":      types.StringValue(tag.Digest),
		})
	}
	tagMap, diags := types.MapValue(tagType, tags)
	resp.Diagnostics.Append(diags...)
	config.Tags = tagMap

	resp.Diagnostics.Append(resp.State.Set(ctx, &config)...)
}
