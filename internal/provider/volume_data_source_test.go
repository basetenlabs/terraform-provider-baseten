package provider

import (
	"testing"

	"github.com/basetenlabs/baseten-go/client/managementapi"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestVolumeDataSourceSchema(t *testing.T) {
	resp := &datasource.SchemaResponse{}
	newVolumeDataSource().Schema(t.Context(), datasource.SchemaRequest{}, resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("schema returned diagnostics: %v", resp.Diagnostics)
	}
	if diags := resp.Schema.ValidateImplementation(t.Context()); diags.HasError() {
		t.Fatalf("schema is invalid: %v", diags)
	}
}

func TestVolumeDataSourceRead(t *testing.T) {
	tests := []struct {
		name   string
		volume managementapi.Volume
		// wantDigest is empty when the volume has no head.
		wantDigest string
	}{
		{
			name: "WithHead",
			volume: managementapi.Volume{
				Namespace: "models",
				Name:      "weights",
				Head:      &managementapi.VolumeVersionSummary{Digest: testVolumePushedDigest},
				Tags: []managementapi.VolumeTag{
					{Name: "stable", Digest: testVolumePriorDigest},
				},
			},
			wantDigest: testVolumePushedDigest,
		},
		{
			name:   "WithoutHead",
			volume: managementapi.Volume{Namespace: "models", Name: "weights"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			fake, managementClient := newFakeAPI(t, map[string]any{"GET " + testVolumePath: test.volume})
			d := newVolumeDataSource().(*volumeDataSource)
			d.client = managementClient

			schemaResp := &datasource.SchemaResponse{}
			d.Schema(ctx, datasource.SchemaRequest{}, schemaResp)
			dataSourceSchema := schemaResp.Schema
			objectType := dataSourceSchema.Type().TerraformType(ctx).(tftypes.Object)
			config := tfsdk.Config{Schema: dataSourceSchema, Raw: tftypes.NewValue(objectType, map[string]tftypes.Value{
				"namespace":   tftypes.NewValue(tftypes.String, "models"),
				"name":        tftypes.NewValue(tftypes.String, "weights"),
				"hosting":     tftypes.NewValue(tftypes.String, "single-tenant"),
				"ref":         tftypes.NewValue(tftypes.String, nil),
				"version_ref": tftypes.NewValue(tftypes.String, nil),
				"digest":      tftypes.NewValue(tftypes.String, nil),
				"tags":        tftypes.NewValue(objectType.AttributeTypes["tags"], nil),
			})}

			resp := &datasource.ReadResponse{State: tfsdk.State{Schema: dataSourceSchema}}
			d.Read(ctx, datasource.ReadRequest{Config: config}, resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("got diagnostics %s, want none", testDiagnosticsText(resp.Diagnostics))
			}
			if got := fake.requests[0].Query.Get("hosting"); got != "SINGLE_TENANT" {
				t.Errorf("got hosting query %q, want SINGLE_TENANT", got)
			}

			var got volumeDataSourceModel
			if diags := resp.State.Get(ctx, &got); diags.HasError() {
				t.Fatalf("reading state: %v", diags)
			}
			if got.Ref.ValueString() != "bdn:models/weights" {
				t.Errorf("got ref %q, want bdn:models/weights", got.Ref.ValueString())
			}
			if test.wantDigest == "" {
				if !got.VersionRef.IsNull() || !got.Digest.IsNull() {
					t.Errorf("got version_ref %s and digest %s, want both null", got.VersionRef, got.Digest)
				}
			} else {
				if got.Digest.ValueString() != test.wantDigest {
					t.Errorf("got digest %q, want %q", got.Digest.ValueString(), test.wantDigest)
				}
				if want := "bdn:models/weights@" + test.wantDigest; got.VersionRef.ValueString() != want {
					t.Errorf("got version_ref %q, want %q", got.VersionRef.ValueString(), want)
				}
			}

			if len(got.Tags.Elements()) != len(test.volume.Tags) {
				t.Fatalf("got %d tags, want %d", len(got.Tags.Elements()), len(test.volume.Tags))
			}
			for _, tag := range test.volume.Tags {
				attributes := got.Tags.Elements()[tag.Name].(types.Object).Attributes()
				want := map[string]string{
					"ref":         "bdn:models/weights:" + tag.Name,
					"version_ref": "bdn:models/weights@" + tag.Digest,
					"digest":      tag.Digest,
				}
				for name, value := range want {
					if gotValue := attributes[name].(types.String).ValueString(); gotValue != value {
						t.Errorf("got tags[%q].%s %q, want %q", tag.Name, name, gotValue, value)
					}
				}
			}
		})
	}
}
